package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/router"
)

type mockBackend struct {
	name    string
	content string
}

func (m *mockBackend) Name() string     { return m.name }
func (m *mockBackend) Configured() bool { return true }
func (m *mockBackend) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: m.name, Enabled: true, Configured: true, Supports: []string{"search", "fetch", "image_search"}}
}
func (m *mockBackend) Search(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	return &provider.SearchResponse{
		Provider: m.name,
		KeyHint:  "keen…1234",
		Query:    req.Query,
		Results: []provider.SearchResult{
			{Title: "MCP Go SDK", URL: "https://github.com/modelcontextprotocol/go-sdk", Snippet: "Official Go SDK for MCP (" + m.name + ")."},
		},
	}, nil
}
func (m *mockBackend) SearchImages(_ context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
	return &provider.ImageSearchResponse{
		Provider: m.name,
		Query:    req.Query,
		Results: []provider.ImageResult{
			{Title: "Gopher (" + m.name + ")", ImageURL: "https://img.example/" + m.name + ".png"},
		},
	}, nil
}
func (m *mockBackend) Fetch(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return &provider.FetchResponse{
		Provider: m.name,
		KeyHint:  "keen…1234",
		URL:      req.URL,
		Title:    "Long Chinese Doc",
		Content:  m.content,
	}, nil
}

func TestInMemoryMCPToolsEndToEnd(t *testing.T) {
	cfg := config.Default()
	cfg.Fetch.DefaultMaxChars = 50

	docBody := "# 第一章\n\n" + strings.Repeat("中文测试正文内容。", 20) + "\n\n## 第二章 数据库回放\n\n这里是关于数据库回放和 WAL 的核心说明。"
	m1 := &mockBackend{name: "keenable", content: docBody}
	m2 := &mockBackend{name: "tavily", content: docBody}
	r := router.NewWithProviders(cfg, []provider.Searcher{m1, m2}, []provider.Fetcher{m1, m2})
	srv := New(cfg, r)

	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = srv.MCPServer().Run(ctx, st) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer session.Close()

	// 1. tools/list exposes all 5 tools.
	listResp, err := session.ListTools(ctx, nil)
	if err != nil || len(listResp.Tools) != 5 {
		t.Fatalf("ListTools expected 5 tools, got %d err=%v", len(listResp.Tools), err)
	}

	// 2. web_search with fused strategy + explain trace.
	sRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "web_search",
		Arguments: map[string]any{"query": "site:github.com go mcp sdk", "strategy": "fused", "explain": true},
	})
	if err != nil || sRes.IsError {
		t.Fatalf("web_search fused failed: err=%v isError=%v", err, sRes.IsError)
	}
	sText := sRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(sText, "MCP Go SDK") || !strings.Contains(sText, "[keenable+tavily]") || !strings.Contains(sText, "Routing-Trace:") {
		t.Errorf("unexpected fused web_search output:\n%s", sText)
	}

	// 3. web_fetch rune-safe pagination.
	fRes1, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "web_fetch",
		Arguments: map[string]any{"url": "https://example.com/zh", "max_chars": 40, "offset": 0},
	})
	if err != nil || fRes1.IsError {
		t.Fatalf("web_fetch page 1 failed: err=%v", err)
	}
	if !strings.Contains(fRes1.Content[0].(*mcp.TextContent).Text, "offset=40") {
		t.Errorf("expected continuation hint offset=40")
	}

	fRes2, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "web_fetch",
		Arguments: map[string]any{"url": "https://example.com/zh", "max_chars": 500, "offset": 40},
	})
	if err != nil || fRes2.IsError {
		t.Fatalf("web_fetch page 2 failed: err=%v", err)
	}
	fText2 := fRes2.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(fText2, "cached") || !strings.Contains(fText2, "数据库回放") {
		t.Errorf("expected cached tail chunk, got:\n%s", fText2)
	}

	// 4. web_read BM25 focus.
	rRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "web_read",
		Arguments: map[string]any{"url": "https://example.com/zh", "focus": "数据库回放 WAL", "max_chars": 400},
	})
	if err != nil || rRes.IsError {
		t.Fatalf("web_read failed: err=%v", err)
	}
	rText := rRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(rText, "## Outline") || !strings.Contains(rText, "第二章 数据库回放") {
		t.Errorf("unexpected web_read output:\n%s", rText)
	}

	// 5. providers_status with refresh_quota flag.
	pRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "providers_status",
		Arguments: map[string]any{"refresh_quota": true},
	})
	if err != nil || pRes.IsError {
		t.Fatalf("providers_status failed: err=%v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(pRes.Content[0].(*mcp.TextContent).Text), &parsed); err != nil {
		t.Fatalf("providers_status returned invalid JSON: %v", err)
	}
	if _, ok := parsed["search_stats_24h"]; !ok {
		t.Errorf("expected search_stats_24h in providers_status")
	}

	// 6. image_search routes through active web_search providers and supports provider override.
	iRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "image_search",
		Arguments: map[string]any{"query": "go gopher", "count": 3, "provider": "tavily"},
	})
	if err != nil || iRes.IsError {
		t.Fatalf("image_search failed: err=%v isError=%v", err, iRes.IsError)
	}
	var imgResp provider.ImageSearchResponse
	if err := json.Unmarshal([]byte(iRes.Content[0].(*mcp.TextContent).Text), &imgResp); err != nil {
		t.Fatalf("image_search returned invalid JSON: %v", err)
	}
	if imgResp.Provider != "tavily" || len(imgResp.Results) != 1 || imgResp.Results[0].ImageURL != "https://img.example/tavily.png" {
		t.Fatalf("unexpected image_search output: %+v", imgResp)
	}
}

func TestStreamableHTTPAndBearerAuth(t *testing.T) {
	cfg := config.Default()
	cfg.Server.Transport = "http"
	cfg.Server.Path = "/mcp"
	cfg.Server.BearerToken = "super-secret-token"

	mock := &mockBackend{name: "keenable", content: "# HTTP Test\n\nBody"}
	r := router.NewWithProviders(cfg, []provider.Searcher{mock}, []provider.Fetcher{mock})
	srv := New(cfg, r)

	ts := httptest.NewServer(srv.NewHTTPHandler())
	defer ts.Close()

	hResp, err := http.Get(ts.URL + "/healthz")
	if err != nil || hResp.StatusCode != http.StatusOK {
		t.Fatalf("healthz failed: err=%v status=%v", err, hResp)
	}
	_ = hResp.Body.Close()

	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	reqNoAuth, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(reqBody))
	reqNoAuth.Header.Set("Content-Type", "application/json")
	reqNoAuth.Header.Set("Accept", "application/json, text/event-stream")
	resp401, err := http.DefaultClient.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", resp401.StatusCode)
	}

	reqAuth, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(reqBody))
	reqAuth.Header.Set("Content-Type", "application/json")
	reqAuth.Header.Set("Accept", "application/json, text/event-stream")
	reqAuth.Header.Set("Authorization", "Bearer super-secret-token")
	resp200, err := http.DefaultClient.Do(reqAuth)
	if err != nil {
		t.Fatal(err)
	}
	if resp200.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d", resp200.StatusCode)
	}
	_ = resp200.Body.Close()
	reqLower, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(reqBody))
	reqLower.Header.Set("Content-Type", "application/json")
	reqLower.Header.Set("Accept", "application/json, text/event-stream")
	reqLower.Header.Set("Authorization", "bearer super-secret-token")
	respLower, err := http.DefaultClient.Do(reqLower)
	if err != nil {
		t.Fatal(err)
	}
	defer respLower.Body.Close()
	if respLower.StatusCode != http.StatusOK {
		t.Fatalf("expected case-insensitive Bearer scheme, got %d", respLower.StatusCode)
	}
}

type mapFetchBackend struct {
	name  string
	pages map[string]string
	errs  map[string]error
	calls atomic.Int64
}

func (m *mapFetchBackend) Name() string     { return m.name }
func (m *mapFetchBackend) Configured() bool { return true }
func (m *mapFetchBackend) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: m.name, Enabled: true, Configured: true, Supports: []string{"fetch"}}
}
func (m *mapFetchBackend) Fetch(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	m.calls.Add(1)
	if err, ok := m.errs[req.URL]; ok {
		return nil, err
	}
	content, ok := m.pages[req.URL]
	if !ok {
		return nil, errors.New("not found")
	}
	return &provider.FetchResponse{
		Provider: m.name,
		KeyHint:  "keen…1234",
		URL:      req.URL,
		Title:    "Title " + req.URL,
		Content:  content,
	}, nil
}

func TestAllocateBatchBudgetsWaterFilling(t *testing.T) {
	// Short page (20) keeps full content; remaining 100 splits 50/50 across two long pages.
	got := allocateBatchBudgets([]int{20, 200, 0, 200}, 120)
	want := []int{20, 50, 0, 50}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("water-filling mismatch: got %v want %v", got, want)
		}
	}

	// Remainder smaller than active count distributes cleanly without panic.
	gotSmall := allocateBatchBudgets([]int{10, 10, 10}, 2)
	if gotSmall[0]+gotSmall[1]+gotSmall[2] != 2 {
		t.Fatalf("expected sum 2, got %v", gotSmall)
	}

	// Zero budget produces zero allocations.
	gotZero := allocateBatchBudgets([]int{10, 20}, 0)
	if gotZero[0] != 0 || gotZero[1] != 0 {
		t.Fatalf("expected all zeros, got %v", gotZero)
	}
}

func TestWebFetchBatchEndToEnd(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.FetchOrder = []string{"keenable"}

	shortText := "短页面完整正文。"                  // 8 runes
	longText1 := strings.Repeat("甲乙丙丁戊", 30) // 150 runes
	longText2 := strings.Repeat("子丑寅卯辰", 30) // 150 runes

	backend := &mapFetchBackend{
		name: "keenable",
		pages: map[string]string{
			"https://example.com/short": shortText,
			"https://example.com/long1": longText1,
			"https://example.com/long2": longText2,
		},
		errs: map[string]error{
			"https://example.com/fail": errors.New("HTTP 403 blocked"),
		},
	}

	r := router.NewWithProviders(cfg, nil, []provider.Fetcher{backend})
	srv := New(cfg, r)

	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.MCPServer().Run(ctx, st) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer session.Close()

	// 1. Partial success + dedupe + water-filling budget (8 + 56 + 56 = 120).
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "web_fetch",
		Arguments: map[string]any{
			"urls": []string{
				"https://example.com/short",
				"https://example.com/long1",
				"https://example.com/short", // duplicate collapsed
				"https://example.com/fail",
				"https://example.com/long2",
			},
			"provider":      "keenable",
			"prompt":        "focus",
			"extract_depth": "advanced",
			"max_age_hours": 1.0,
			"max_chars":     120,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("batch web_fetch failed: err=%v isError=%v", err, res.IsError)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{
		"Batch Fetch: 3/4 succeeded | Budget: 120 chars",
		"Returned: 8/8 chars",
		shortText,
		"Returned: 56/150 chars",
		"### [3/4] https://example.com/fail (FAILED)",
		"403 blocked",
		"offset=56",
		"prompt=\"focus\"",
		"extract_depth=\"advanced\"",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("batch output missing %q:\n%s", want, txt)
		}
	}

	// 2. Follow-up single-URL pagination hits fetchCache without calling backend again.
	callsBefore := backend.calls.Load()
	followUp, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "web_fetch",
		Arguments: map[string]any{
			"url":           "https://example.com/long1",
			"provider":      "keenable",
			"prompt":        "focus",
			"extract_depth": "advanced",
			"max_age_hours": 1.0,
			"offset":        56,
			"max_chars":     200,
		},
	})
	if err != nil || followUp.IsError {
		t.Fatalf("cached follow-up web_fetch failed: err=%v isError=%v", err, followUp.IsError)
	}
	fTxt := followUp.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(fTxt, "cached") || backend.calls.Load() != callsBefore {
		t.Fatalf("expected cache hit with 0 backend calls, got calls delta=%d text:\n%s", backend.calls.Load()-callsBefore, fTxt)
	}

	// 3. Validation errors: empty input, >5 URLs, offset in batch, all-failed batch.
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "missing_url_and_urls",
			args: map[string]any{},
			want: "url or urls is required",
		},
		{
			name: "url_and_urls_conflict",
			args: map[string]any{"url": "https://example.com/a", "urls": []string{"https://example.com/b"}},
			want: "provide either url or urls, not both",
		},
		{
			name: "too_many_urls",
			args: map[string]any{"urls": []string{
				"https://example.com/1", "https://example.com/2", "https://example.com/3",
				"https://example.com/4", "https://example.com/5", "https://example.com/6",
			}},
			want: "at most 5 unique URLs",
		},
		{
			name: "offset_in_batch",
			args: map[string]any{
				"urls":   []string{"https://example.com/short", "https://example.com/long1"},
				"offset": 10,
			},
			want: "offset is only supported for single-URL",
		},
		{
			name: "all_failed",
			args: map[string]any{
				"urls": []string{"https://example.com/fail", "https://example.com/missing"},
			},
			want: "all 2 URLs failed",
		},
	} {
		errRes, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: "web_fetch", Arguments: tc.args})
		if callErr != nil {
			t.Fatalf("%s: unexpected transport error: %v", tc.name, callErr)
		}
		if !errRes.IsError {
			t.Fatalf("%s: expected IsError=true, got text:\n%s", tc.name, errRes.Content[0].(*mcp.TextContent).Text)
		}
		gotErr := errRes.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(gotErr, tc.want) {
			t.Errorf("%s: expected error containing %q, got:\n%s", tc.name, tc.want, gotErr)
		}
	}
}
