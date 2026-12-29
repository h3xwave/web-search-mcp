package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestKeenableMultiKeyRotationFetchAndBillingSync(t *testing.T) {
	var searchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Keenable-Title") != "web-search-mcp" {
			t.Errorf("missing X-Keenable-Title header")
		}
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/billing":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "billing",
				"account": map[string]any{
					"balance": map[string]any{
						"available": map[string]any{"amount": 12.34, "currency": "usd"},
					},
				},
			})
		case "/v1/search":
			searchCalls.Add(1)
			if auth == "Bearer keen_bad_key_1111" {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limit"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"query": body["query"],
				"mode":  "pro",
				"results": []map[string]any{
					{
						"title":        "Keenable Docs",
						"url":          "https://docs.keenable.ai/",
						"snippet":      "Web search and fetch API.",
						"published_at": "2026-12-01T00:00:00Z",
					},
				},
			})
		case "/v1/fetch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"results": []map[string]any{
					{
						"url":     "https://docs.keenable.ai/",
						"title":   "Keenable Docs",
						"content": "# Keenable\n\nClean markdown body.",
						"status":  "ok",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	k := NewKeenable(config.KeenableConfig{
		Enabled:     true,
		APIKeys:     []string{"keen_bad_key_1111", "keen_good_key_2222"},
		KeyStrategy: "round_robin",
		BaseURL:     srv.URL,
		AppTitle:    "web-search-mcp",
		SearchMode:  "pro",
	}, srv.Client())

	if err := k.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Keenable.SyncQuota failed: %v", err)
	}
	if st := k.Status(); !st.Keys[0].BalanceKnown || st.Keys[0].BalanceUSD != 12.34 {
		t.Fatalf("expected synced balance $12.34, got %+v", st.Keys[0])
	}

	sResp, err := k.Search(context.Background(), SearchRequest{
		Query:          "keenable api",
		Count:          3,
		AllowedDomains: []string{"docs.keenable.ai"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("Keenable.Search failed: %v", err)
	}
	if searchCalls.Load() != 2 {
		t.Errorf("expected 2 calls (failover to 2nd key), got %d", searchCalls.Load())
	}
	if len(sResp.Results) != 1 || sResp.Results[0].Title != "Keenable Docs" {
		t.Fatalf("unexpected search response: %+v", sResp)
	}

	fResp, err := k.Fetch(context.Background(), FetchRequest{URL: "https://docs.keenable.ai/"})
	if err != nil {
		t.Fatalf("Keenable.Fetch failed: %v", err)
	}
	if !strings.Contains(fResp.Content, "Clean markdown body") {
		t.Errorf("unexpected fetch content: %q", fResp.Content)
	}
}

func TestTavilyMultiKeyFailoverQuotaSyncAndExtract(t *testing.T) {
	var extractCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/usage":
			if auth == "Bearer tvly-exhausted-1111" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"key":     map[string]any{"usage": 680, "limit": nil},
					"account": map[string]any{"current_plan": "Researcher", "plan_usage": 680, "plan_limit": 1000},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     map[string]any{"usage": 41, "limit": nil},
				"account": map[string]any{"current_plan": "Researcher", "plan_usage": 41, "plan_limit": 1000},
			})
		case "/search":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["auto_parameters"] != true {
				t.Errorf("expected auto_parameters=true when depth=auto, got %v", body["auto_parameters"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"query": body["query"],
				"results": []map[string]any{
					{"title": "Tavily Result", "url": "https://docs.tavily.com/", "content": "Tavily snippet"},
				},
			})
		case "/extract":
			extractCalls.Add(1)
			if auth == "Bearer tvly-exhausted-1111" {
				w.WriteHeader(432)
				_, _ = w.Write([]byte(`{"detail":{"error":"plan limit exceeded"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"url":         "https://example.com/post",
						"raw_content": "# Hello World\n\nExtracted by Tavily.",
					},
				},
				"failed_results": []any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tv := NewTavily(config.TavilyConfig{
		Enabled:      true,
		APIKeys:      []string{"tvly-exhausted-1111", "tvly-healthy-2222"},
		KeyStrategy:  "smart",
		BaseURL:      srv.URL,
		SearchDepth:  "auto",
		ExtractDepth: "basic",
	}, srv.Client())

	// Sync live usage -> key #2 (41/1000) beats key #1 (680/1000) immediately under smart strategy!
	if err := tv.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Tavily.SyncQuota failed: %v", err)
	}
	st := tv.Status()
	if st.Keys[0].QuotaUsed != 680 || st.Keys[1].QuotaUsed != 41 || st.Keys[1].QuotaRemaining != 959 {
		t.Fatalf("unexpected synced tavily quotas: %+v", st.Keys)
	}

	// Smart strategy picks key #2 on the very first call (zero 432 wasted!).
	fResp, err := tv.Fetch(context.Background(), FetchRequest{URL: "https://example.com/post"})
	if err != nil {
		t.Fatalf("Tavily.Fetch failed: %v", err)
	}
	if extractCalls.Load() != 1 {
		t.Errorf("expected smart strategy to pick freshest key #2 directly in 1 call, got %d", extractCalls.Load())
	}
	if fResp.Title != "Hello World" {
		t.Errorf("expected extracted markdown title 'Hello World', got %q", fResp.Title)
	}

	sResp, err := tv.Search(context.Background(), SearchRequest{Query: "test", Count: 5})
	if err != nil {
		t.Fatalf("Tavily.Search failed: %v", err)
	}
	if len(sResp.Results) != 1 || sResp.Results[0].Title != "Tavily Result" {
		t.Fatalf("unexpected tavily search response: %+v", sResp)
	}
}

func TestLocalFetcherHTMLAndPlainText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Sample Page</title></head><body><nav>Menu</nav><article><h1>Main Heading</h1><p>This is a detailed article paragraph with plenty of readable text for Readability extraction to recognize properly as the main body content of the page.</p><p>Second paragraph confirms clean Markdown output.</p></article></body></html>`))
		case "/raw.md":
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Raw README\n\nDirect markdown content."))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, srv.Client())

	htmlResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/article"})
	if err != nil {
		t.Fatalf("local HTML fetch failed: %v", err)
	}
	if !strings.Contains(htmlResp.Content, "Second paragraph confirms clean Markdown output") {
		t.Errorf("unexpected extracted HTML markdown: %q", htmlResp.Content)
	}

	rawResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/raw.md"})
	if err != nil {
		t.Fatalf("local markdown fetch failed: %v", err)
	}
	if rawResp.Title != "Raw README" || !strings.Contains(rawResp.Content, "Direct markdown content") {
		t.Errorf("unexpected raw markdown response: %+v", rawResp)
	}
}

func TestAPIErrorCarriesScopeAndRetryMetadata(t *testing.T) {
	rateLimited := NewAPIError("keenable", http.StatusTooManyRequests, 20*time.Second, "rate limited")
	if rateLimited.EffectiveScope() != ErrorScopeProvider || !rateLimited.IsRetryable() {
		t.Fatalf("expected retryable provider error, got %+v", rateLimited)
	}
	if rateLimited.StatusCode != http.StatusTooManyRequests || rateLimited.RetryAfter != 20*time.Second {
		t.Fatalf("expected status/retry-after metadata, got %+v", rateLimited)
	}

	requestErr := NewRequestError("local", "invalid URL")
	if requestErr.EffectiveScope() != ErrorScopeRequest || requestErr.IsRetryable() {
		t.Fatalf("expected non-retryable request error, got %+v", requestErr)
	}

	transportCause := errors.New("connection reset")
	transportErr := NewTransportError("tavily", transportCause)
	if transportErr.EffectiveScope() != ErrorScopeTransport || !transportErr.IsRetryable() {
		t.Fatalf("expected retryable transport error, got %+v", transportErr)
	}
	if !errors.Is(transportErr, transportCause) {
		t.Fatalf("expected transport cause to be unwrap-able")
	}
}
