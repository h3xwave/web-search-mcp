package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestRouterNewWiresZhihuSiteAndGlobalProviders(t *testing.T) {
	var siteCalls, globalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer zhihu-secret-123456" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var title string
		switch r.URL.Path {
		case "/api/v1/content/zhihu_search":
			siteCalls.Add(1)
			title = "site-result"
		case "/api/v1/content/global_search":
			globalCalls.Add(1)
			title = "global-result"
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code": 0,
			"Data": map[string]any{
				"Items": []map[string]any{{
					"Title":       title,
					"ContentText": title + " snippet",
					"Url":         "https://www.zhihu.com/question/1",
					"CreateTime":  int64(1710000000),
				}},
			},
		})
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Providers.Zhihu.BaseURL = srv.URL
	cfg.Providers.Zhihu.AccessSecrets = []string{"zhihu-secret-123456"}
	cfg.Providers.Zhihu.KeyStrategy = "ordered"

	r := New(cfg)
	defer func() { _ = r.Close() }()

	// With only a Zhihu secret configured, the default chain uses the cheaper web-wide API.
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "global query", Count: 3})
	if err != nil {
		t.Fatalf("default Search through zhihu_global failed: %v", err)
	}
	if resp.Provider != "zhihu_global" || globalCalls.Load() != 1 || siteCalls.Load() != 0 {
		t.Fatalf("unexpected default routing: provider=%q global=%d site=%d", resp.Provider, globalCalls.Load(), siteCalls.Load())
	}
	if len(resp.Results) != 1 || resp.Results[0].Title != "global-result" {
		t.Fatalf("unexpected global results: %+v", resp.Results)
	}

	// The site-search provider stays available via explicit provider override.
	resp, err = r.Search(context.Background(), provider.SearchRequest{Query: "site query", Provider: "zhihu", Count: 3})
	if err != nil {
		t.Fatalf("explicit zhihu site Search failed: %v", err)
	}
	if resp.Provider != "zhihu" || siteCalls.Load() != 1 {
		t.Fatalf("unexpected site routing: provider=%q site=%d", resp.Provider, siteCalls.Load())
	}
	if len(resp.Results) != 1 || resp.Results[0].Title != "site-result" {
		t.Fatalf("unexpected site results: %+v", resp.Results)
	}
}
