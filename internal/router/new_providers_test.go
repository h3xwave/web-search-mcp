package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/state"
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

func TestRouterKeepsFallbackBehindHealthyKeyedProviders(t *testing.T) {
	newRouter := func(policy string, usedQuota, limitQuota int64, searchOrder []string) *Router {
		cfg := config.Default()
		cfg.Server.StateFile = ""
		cfg.Routing.Policy = policy
		cfg.Routing.SearchCacheTTL = 0
		if len(searchOrder) > 0 {
			cfg.Routing.SearchOrder = searchOrder
		}
		cfg.Providers.Tavily.APIKeys = []string{"tvly-key-1234567890"}
		cfg.Providers.Duck.Enabled = true

		tv := provider.NewTavily(cfg.Providers.Tavily, http.DefaultClient)
		tv.ImportKeyState(map[string]state.KeySnapshot{
			keypool.HashKey("tavily", "tvly-key-1234567890"): {
				Masked:     config.MaskKey("tvly-key-1234567890"),
				QuotaUsed:  usedQuota,
				QuotaLimit: limitQuota,
				QuotaKnown: true,
			},
		})
		duck := provider.NewDuck(cfg.Providers.Duck, http.DefaultClient)
		return NewWithProviders(cfg, []provider.Searcher{tv, duck}, nil)
	}

	for _, policy := range []string{"adaptive", "cheapest", "fastest", "round_robin"} {
		r := newRouter(policy, 717, 1000, nil)
		for attempt := 0; attempt < 3; attempt++ {
			chain, err := r.resolveSearchChain("")
			if err != nil {
				t.Fatalf("policy=%s resolveSearchChain: %v", policy, err)
			}
			if len(chain) != 2 || chain[0].Name() != "tavily" || chain[1].Name() != "duck" {
				t.Fatalf("policy=%s attempt=%d got order [%s, %s], want [tavily, duck]", policy, attempt, chain[0].Name(), chain[1].Name())
			}
		}
	}

	rExhausted := newRouter("adaptive", 1000, 1000, nil)
	chain, err := rExhausted.resolveSearchChain("")
	if err != nil {
		t.Fatalf("exhausted resolveSearchChain: %v", err)
	}
	if len(chain) != 2 || chain[0].Name() != "duck" || chain[1].Name() != "tavily" {
		t.Fatalf("exhausted primary should promote duck, got [%s, %s]", chain[0].Name(), chain[1].Name())
	}

	rOpen := newRouter("adaptive", 100, 1000, nil)
	for i := 0; i < 3; i++ {
		rOpen.searchStats.RecordFailure("tavily")
	}
	chain, err = rOpen.resolveSearchChain("")
	if err != nil {
		t.Fatalf("circuit-open resolveSearchChain: %v", err)
	}
	if len(chain) != 2 || chain[0].Name() != "duck" || chain[1].Name() != "tavily" {
		t.Fatalf("circuit-open primary should promote duck, got [%s, %s]", chain[0].Name(), chain[1].Name())
	}

	rExplicit := newRouter("adaptive", 100, 1000, []string{"duck", "tavily"})
	chain, err = rExplicit.resolveSearchChain("")
	if err != nil {
		t.Fatalf("explicit duck-first resolveSearchChain: %v", err)
	}
	if len(chain) != 2 || chain[0].Name() != "duck" {
		t.Fatalf("explicit duck-first order must be respected, got [%s, %s]", chain[0].Name(), chain[1].Name())
	}
}

func TestRouterImageSearchFollowsWebSearchRoutingAndFailsOver(t *testing.T) {
	var tavilyMode atomic.Int32 // 0 = ok, 1 = empty, 2 = 500 error

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search": // Tavily
			switch tavilyMode.Load() {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"query": "q", "images": []any{}})
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"detail":"upstream boom"}`))
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"query":  "q",
					"images": []any{map[string]any{"url": "https://tavily.example/pic.png", "description": "Tavily Pic"}},
				})
			}
		case "/": // Duck vqd bootstrap
			_, _ = w.Write([]byte(`<html><script>"vqd":"4-5555"</script></html>`))
		case "/i.js": // Duck image API
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"title": "Duck Pic", "image": "https://duck.example/pic.jpg"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "tavily", "duck"}
	cfg.Providers.Tavily.BaseURL = srv.URL
	cfg.Providers.Tavily.APIKeys = []string{"tvly-img-123456"}
	cfg.Providers.Duck.BaseURL = srv.URL

	tv := provider.NewTavily(cfg.Providers.Tavily, srv.Client())
	duck := provider.NewDuck(cfg.Providers.Duck, srv.Client())
	r := NewWithProviders(cfg, []provider.Searcher{tv, duck}, nil)
	defer func() { _ = r.Close() }()

	// 1. Default routing follows web_search order: Tavily ahead of Duck fallback.
	resp, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "cats", Count: 3})
	if err != nil {
		t.Fatalf("default ImageSearch failed: %v", err)
	}
	if resp.Provider != "tavily" || len(resp.Results) != 1 || resp.Results[0].ImageURL != "https://tavily.example/pic.png" {
		t.Fatalf("expected tavily primary image response, got %+v", resp)
	}

	// 2. Empty Tavily response fails over to Duck.
	tavilyMode.Store(1)
	resp, err = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "cats", Count: 3})
	if err != nil {
		t.Fatalf("empty-failover ImageSearch failed: %v", err)
	}
	if resp.Provider != "duck" || len(resp.Results) != 1 || resp.Results[0].ImageURL != "https://duck.example/pic.jpg" {
		t.Fatalf("expected duck failover on empty tavily images, got %+v", resp)
	}

	// 3. Upstream error fails over to Duck.
	tavilyMode.Store(2)
	resp, err = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "cats", Count: 3})
	if err != nil {
		t.Fatalf("error-failover ImageSearch failed: %v", err)
	}
	if resp.Provider != "duck" || len(resp.Results) != 1 {
		t.Fatalf("expected duck failover on tavily error, got %+v", resp)
	}

	// 4. Explicit provider override routes directly.
	tavilyMode.Store(0)
	resp, err = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "cats", Provider: "duck"})
	if err != nil {
		t.Fatalf("explicit duck ImageSearch failed: %v", err)
	}
	if resp.Provider != "duck" {
		t.Fatalf("expected explicit duck provider, got %q", resp.Provider)
	}

	// 5. Unsupported provider returns clear error listing available image providers.
	_, err = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "cats", Provider: "keenable"})
	if err == nil || !strings.Contains(err.Error(), "tavily") || !strings.Contains(err.Error(), "duck") {
		t.Fatalf("expected unknown provider error listing tavily/duck, got %v", err)
	}
}
