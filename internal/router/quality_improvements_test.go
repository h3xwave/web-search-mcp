package router

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestSearchZeroHitsFailsOverToNextProvider(t *testing.T) {
	for _, strategy := range []string{"single", "hedged"} {
		t.Run(strategy, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.StateFile = ""
			cfg.Routing.Policy = "ordered"
			cfg.Routing.SearchStrategy = strategy
			cfg.Routing.SearchCacheTTL = 0
			cfg.Routing.HedgeDelay = 20 * time.Millisecond
			cfg.Routing.SearchOrder = []string{"zhihu_global", "tavily"}

			var p1Calls, p2Calls atomic.Int32
			p1 := &stubProvider{
				name:       "zhihu_global",
				configured: true,
				searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
					p1Calls.Add(1)
					return &provider.SearchResponse{Provider: "zhihu_global", Query: req.Query, Results: nil}, nil
				},
			}
			p2 := &stubProvider{
				name:       "tavily",
				configured: true,
				searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
					p2Calls.Add(1)
					return &provider.SearchResponse{
						Provider: "tavily",
						Query:    req.Query,
						Results:  []provider.SearchResult{{Title: "Repo", URL: "https://github.com/foo/bar"}},
					}, nil
				},
			}

			r := NewWithProviders(cfg, []provider.Searcher{p1, p2}, nil)
			resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "向量数据库", AllowedDomains: []string{"github.com"}})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.Provider != "tavily" || len(resp.Results) != 1 {
				t.Fatalf("expected failover to tavily, got provider=%q results=%d", resp.Provider, len(resp.Results))
			}
			if p1Calls.Load() != 1 || p2Calls.Load() != 1 {
				t.Fatalf("expected both providers called once, got p1=%d p2=%d", p1Calls.Load(), p2Calls.Load())
			}
			// Zero-hit response must not be counted as a provider failure.
			if sum := r.searchStats.Summary("zhihu_global"); sum.Failures != 0 || sum.Successes != 1 {
				t.Fatalf("zero-hit provider stats = %+v, want 1 success / 0 failures", sum)
			}
		})
	}
}

func TestSearchAllZeroHitsReturnsEmptyWithoutError(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"zhihu_global", "tavily"}

	p1 := &stubProvider{name: "zhihu_global", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "zhihu_global", Query: req.Query}, nil
	}}
	p2 := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{p1, p2}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "nothing-exists-xyz"})
	if err != nil || resp == nil || len(resp.Results) != 0 {
		t.Fatalf("all-empty search = %+v, err=%v", resp, err)
	}
}

func TestChineseQueryWithGlobalAllowedDomainSkipsZhihuBoost(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"zhihu_global", "tavily"}

	zh := &stubProvider{name: "zhihu_global", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "zhihu_global", Query: req.Query, Results: []provider.SearchResult{{Title: "zh", URL: "https://zh.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "gh", URL: "https://github.com/org/repo"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{zh, tv}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{
		Query:          "开源向量数据库源码",
		AllowedDomains: []string{"github.com"},
		Explain:        true,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.Provider != "tavily" {
		t.Fatalf("expected tavily ahead of zhihu_global for github.com domain lock, got %q (trace=%+v)", resp.Provider, resp.Trace)
	}

	// Locking to zhihu.com should still prefer zhihu_global for Chinese queries.
	respCN, err := r.Search(context.Background(), provider.SearchRequest{
		Query:          "开源向量数据库评价",
		AllowedDomains: []string{"zhihu.com"},
	})
	if err != nil {
		t.Fatalf("Search(zhihu.com) error = %v", err)
	}
	if respCN.Provider != "zhihu_global" {
		t.Fatalf("expected zhihu_global for zhihu.com domain lock, got %q", respCN.Provider)
	}
}

func TestSearchDefaultSnippetTruncationAndUTMCleaning(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.QueryHints = false
	cfg.Routing.SearchOrder = []string{"stub"}

	stub := &stubProvider{
		name:       "stub",
		configured: true,
		searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{
				Provider: "stub",
				Query:    req.Query,
				Results: []provider.SearchResult{{
					Title:   "Article",
					URL:     "https://zhuanlan.zhihu.com/p/123?id=42&utm_source=search&utm_medium=cpc&tab=top",
					Snippet: strings.Repeat("汉", 2200),
				}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "test"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if got := len([]rune(resp.Results[0].Snippet)); got != 1501 {
		t.Fatalf("default snippet rune length = %d, want 1501 (1500 + ellipsis)", got)
	}
	gotURL := resp.Results[0].URL
	if strings.Contains(gotURL, "utm_") || !strings.Contains(gotURL, "id=42") || !strings.Contains(gotURL, "tab=top") {
		t.Fatalf("unexpected cleaned URL: %q", gotURL)
	}
}

func TestFetchBlockPageTriggersFailoverWithoutCachingOrSuccessStat(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.FetchOrder = []string{"keenable", "jina"}

	p1 := &stubProvider{
		name:       "keenable",
		configured: true,
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			if strings.Contains(req.URL, "login-redirect") {
				return &provider.FetchResponse{
					Provider: "keenable",
					URL:      "https://www.zhihu.com/signin?next=%2Fp%2F1",
					Title:    "知乎 - 有问题就会有答案",
					Content:  "请先登录账号以继续访问",
				}, nil
			}
			if strings.Contains(req.URL, "safety-check") {
				return &provider.FetchResponse{
					Provider: "keenable",
					URL:      req.URL,
					Title:    "安全验证 - 知乎",
					Content:  "系统监测到您的网络环境存在异常，请完成安全验证后继续。",
				}, nil
			}
			// Legitimate short page must NOT be rejected.
			return &provider.FetchResponse{
				Provider: "keenable",
				URL:      req.URL,
				Title:    "Example Domain",
				Content:  "This domain is for use in illustrative examples in documents.",
			}, nil
		},
	}
	p2 := &stubProvider{
		name:       "jina",
		configured: true,
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return &provider.FetchResponse{
				Provider: "jina",
				KeyHint:  "jina_…1234",
				URL:      req.URL,
				Title:    "Real Article",
				Content:  "# Real Article\n\nFull markdown body fetched cleanly.",
			}, nil
		},
	}

	r := NewWithProviders(cfg, nil, []provider.Fetcher{p1, p2})

	for _, u := range []string{"https://zhuanlan.zhihu.com/p/login-redirect", "https://zhuanlan.zhihu.com/p/safety-check"} {
		resp, err := r.Fetch(context.Background(), provider.FetchRequest{URL: u, Explain: true})
		if err != nil {
			t.Fatalf("Fetch(%s) error = %v", u, err)
		}
		if resp.Provider != "jina" || resp.Title != "Real Article" {
			t.Fatalf("Fetch(%s) should fail over to jina, got %+v", u, resp)
		}
		if resp.Trace == nil || len(resp.Trace.Attempts) != 2 || resp.Trace.Attempts[0].Error == "" || resp.Trace.Attempts[1].Provider != "jina" {
			t.Fatalf("Fetch(%s) trace = %+v", u, resp.Trace)
		}
	}

	// Blocked keenable responses must NOT count as fetch successes.
	if sum := r.fetchStats.Summary("keenable"); sum.Successes != 0 {
		t.Fatalf("blocked responses counted as keenable success: %+v", sum)
	}

	// Legitimate short page succeeds on keenable directly without failover.
	shortResp, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/short"})
	if err != nil || shortResp.Provider != "keenable" {
		t.Fatalf("legitimate short page should succeed on keenable, got %+v err=%v", shortResp, err)
	}
}

type stubHalfOpenProvider struct {
	name string
}

func (s *stubHalfOpenProvider) Name() string     { return s.name }
func (s *stubHalfOpenProvider) Configured() bool { return true }
func (s *stubHalfOpenProvider) Search(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
	return &provider.SearchResponse{Provider: s.name}, nil
}
func (s *stubHalfOpenProvider) Status() provider.ProviderStatus {
	return provider.ProviderStatus{
		Name:        s.name,
		Enabled:     true,
		Configured:  true,
		Supports:    []string{"search"},
		HealthyKeys: 3, // simulates Pool.Headroom() returning usable count including half_open
		TotalKeys:   3,
		Keys: []keypool.KeyStatus{
			{Index: 0, Masked: "k0", State: "half_open"},
			{Index: 1, Masked: "k1", State: "healthy"},
			{Index: 2, Masked: "k2", State: "half_open"},
		},
	}
}

func TestStatusHidesStatePathLoopbackPortAndExcludesHalfOpenFromHealthyKeys(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Server.StateFile = filepath.Join(dir, "state.json")
	cfg.Routing.DecisionRouter.Enabled = true
	cfg.Routing.DecisionRouter.BaseURL = "http://127.0.0.1:3000"
	cfg.Routing.DecisionRouter.Model = "drex-latest"
	cfg.Routing.DecisionRouter.Fallback.Protocol = "gemini"
	cfg.Routing.DecisionRouter.Fallback.BaseURL = "http://localhost:3000/v1"
	cfg.Routing.DecisionRouter.Fallback.Model = "gemini-decision-1"

	r := NewWithProviders(cfg, []provider.Searcher{&stubHalfOpenProvider{name: "keenable"}}, nil)
	st := r.Status()

	if !st.StateEnabled {
		t.Fatalf("expected StateEnabled=true when state file is configured")
	}
	if st.DecisionRouter == nil || st.DecisionRouter.BaseURL != "http://loopback" || st.DecisionRouter.FallbackBaseURL != "http://loopback" {
		t.Fatalf("expected loopback decision URLs redacted without port, got %+v", st.DecisionRouter)
	}
	if len(st.Providers) != 1 || st.Providers[0].HealthyKeys != 1 || st.Providers[0].TotalKeys != 3 {
		t.Fatalf("expected strict HealthyKeys=1 (excluding half_open), got %+v", st.Providers)
	}
}
