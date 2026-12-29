package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestRouterNewWiresExaYouAndDuck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search": // Exa
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"title": "exa hit", "url": "https://exa.example/a"}},
			})
		case "/v1/search": // You.com
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": map[string]any{
					"web": []map[string]any{{"title": "you hit", "url": "https://you.example/a"}},
				},
			})
		case "/": // DuckDuckGo HTML endpoint
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<div class="result"><a class="result__a" href="https://duck.example/a">duck hit</a><a class="result__snippet">duck snippet</a></div>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Providers.Exa.BaseURL = srv.URL
	cfg.Providers.Exa.APIKeys = []string{"exa-key-123456"}
	cfg.Providers.Exa.KeyStrategy = "ordered"
	cfg.Providers.You.BaseURL = srv.URL
	cfg.Providers.You.APIKeys = []string{"you-key-123456"}
	cfg.Providers.You.KeyStrategy = "ordered"
	cfg.Providers.Duck.BaseURL = srv.URL

	r := New(cfg)
	defer func() { _ = r.Close() }()

	for name, wantTitle := range map[string]string{
		"exa":  "exa hit",
		"you":  "you hit",
		"duck": "duck hit",
	} {
		resp, err := r.Search(context.Background(), provider.SearchRequest{
			Query:    "q",
			Provider: name,
			Count:    3,
		})
		if err != nil {
			t.Fatalf("%s Search failed: %v", name, err)
		}
		if resp.Provider != name || len(resp.Results) != 1 || resp.Results[0].Title != wantTitle {
			t.Fatalf("unexpected %s response: %+v", name, resp)
		}
	}

	chain, err := r.resolveSearchChain("")
	if err != nil {
		t.Fatalf("resolve default chain: %v", err)
	}
	got := make(map[string]bool, len(chain))
	for _, p := range chain {
		got[p.Name()] = true
	}
	for _, name := range []string{"exa", "you", "duck"} {
		if !got[name] {
			t.Errorf("default search chain is missing %s: %v", name, got)
		}
	}
}
