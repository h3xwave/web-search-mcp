package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
		Arguments: map[string]any{"url": "https://example.com/zh", "focus": "数据库回放 WAL", "max_chars": 120},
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
	defer resp200.Body.Close()
	if resp200.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d", resp200.StatusCode)
	}
}
