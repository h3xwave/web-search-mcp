package router

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

type stubProvider struct {
	name       string
	configured bool
	searchFn   func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error)
	fetchFn    func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error)
}

func (s *stubProvider) Name() string     { return s.name }
func (s *stubProvider) Configured() bool { return s.configured }
func (s *stubProvider) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: s.configured}
}
func (s *stubProvider) Search(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	return s.searchFn(ctx, req)
}
func (s *stubProvider) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return s.fetchFn(ctx, req)
}

func TestRouterFailoverCacheAndSingleflight(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	var searchCalls atomic.Int32
	var fetchCalls atomic.Int32

	k := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return nil, errors.New("keenable down")
		},
		fetchFn: func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return nil, errors.New("keenable fetch failed")
		},
	}
	tv := &stubProvider{
		name:       "tavily",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			searchCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return &provider.SearchResponse{
				Provider: "tavily",
				Query:    req.Query,
				Results:  []provider.SearchResult{{Title: "Fallback Hit", URL: "https://example.com"}},
			}, nil
		},
		fetchFn: func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			fetchCalls.Add(1)
			return &provider.FetchResponse{
				Provider: "tavily",
				URL:      req.URL,
				Title:    "Cached Title",
				Content:  "Full cached markdown content.",
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, []provider.Fetcher{k, tv})

	// Launch 4 concurrent identical searches -> singleflight coalesces them into 1 upstream call!
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sr, err := r.Search(context.Background(), provider.SearchRequest{Query: "go mcp"})
			if err != nil {
				t.Errorf("concurrent search failed: %v", err)
				return
			}
			if sr.Provider != "tavily" {
				t.Errorf("expected tavily failover, got %s", sr.Provider)
			}
		}()
	}
	wg.Wait()
	if searchCalls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 4 concurrent searches into 1 call, got %d", searchCalls.Load())
	}

	// Next search hits short-TTL search cache.
	srCached, err := r.Search(context.Background(), provider.SearchRequest{Query: "go mcp"})
	if err != nil || !srCached.Cached {
		t.Fatalf("expected search cache hit, got cached=%v err=%v", srCached.Cached, err)
	}

	// Fetch fails over and caches.
	fr1, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/doc"})
	if err != nil || fr1.Cached || fr1.Provider != "tavily" {
		t.Fatalf("unexpected first fetch: %+v err=%v", fr1, err)
	}
	fr2, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/doc"})
	if err != nil || !fr2.Cached || fetchCalls.Load() != 1 {
		t.Fatalf("expected fetch cache hit, calls=%d cached=%v", fetchCalls.Load(), fr2.Cached)
	}

	// SSRF blocked pre-flight.
	if _, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "http://127.0.0.1:3425/secret"}); err == nil {
		t.Fatalf("expected SSRF URL rejected")
	}
}

func TestRouterFusedRRFWithGraceWindow(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.SearchStrategy = "fused"
	cfg.Routing.FusionGrace = 500 * time.Millisecond

	k := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{
				Provider: "keenable",
				Results: []provider.SearchResult{
					{Title: "Keenable Unique", URL: "https://k.example.com/1", Snippet: "K1"},
					{Title: "Consensus Doc", URL: "https://www.common.example.com/doc/?utm_source=abc", Snippet: "Short"},
				},
			}, nil
		},
	}
	tv := &stubProvider{
		name:       "tavily",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			time.Sleep(25 * time.Millisecond)
			return &provider.SearchResponse{
				Provider: "tavily",
				Results: []provider.SearchResult{
					{Title: "Consensus Doc", URL: "https://common.example.com/doc", Snippet: "Longer consensus snippet from Tavily"},
					{Title: "Tavily Unique", URL: "https://t.example.com/2", Snippet: "T2"},
				},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "fusion test", Count: 5})
	if err != nil {
		t.Fatalf("fused search failed: %v", err)
	}
	if len(resp.FusedProviders) != 2 {
		t.Fatalf("expected 2 fused providers, got %+v", resp.FusedProviders)
	}
	if len(resp.Results) != 3 || resp.Results[0].Title != "Consensus Doc" {
		t.Fatalf("expected deduplicated consensus result at rank #1, got %+v", resp.Results)
	}
}

func TestRouterAdaptivePrefersHealthierFasterProviderAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0 // disable search cache so every call routes live
	cfg.Server.StateFile = filepath.Join(dir, "state.json")

	var kCalls, tvCalls atomic.Int32
	k := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			kCalls.Add(1)
			return nil, errors.New("timeout")
		},
	}
	tv := &stubProvider{
		name:       "tavily",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			tvCalls.Add(1)
			return &provider.SearchResponse{
				Provider: "tavily",
				Results:  []provider.SearchResult{{Title: "Healthy Tavily", URL: "https://tavily.com"}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	// Call 1: keenable fails -> fails over to tavily.
	// Calls 2-3: adaptive routing immediately promotes healthy tavily to #1 without wasting extra failures on keenable!
	for i := 0; i < 3; i++ {
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "q"})
		if err != nil || resp.Provider != "tavily" {
			t.Fatalf("call %d expected tavily, got %+v err=%v", i, resp, err)
		}
	}
	if kCalls.Load() != 1 {
		t.Fatalf("expected adaptive router to demote keenable after 1 failure (only 1 call), got %d", kCalls.Load())
	}

	// Flush state, create a brand-new Router from disk -> adaptive routing MUST remember
	// keenable's degraded score and route directly to tavily without hitting keenable!
	if err := r.Close(); err != nil {
		t.Fatalf("Close/FlushState failed: %v", err)
	}
	kCalls.Store(0)
	r2 := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	defer func() { _ = r2.Close() }()

	resp, err := r2.Search(context.Background(), provider.SearchRequest{Query: "q2"})
	if err != nil || resp.Provider != "tavily" {
		t.Fatalf("reloaded adaptive router expected tavily, got %+v err=%v", resp, err)
	}
	if kCalls.Load() != 0 {
		t.Errorf("expected adaptive router after reload to route directly to tavily, got %d keenable calls", kCalls.Load())
	}
}

func TestRouterHedgedSearchCancelsSlowPrimary(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchStrategy = "hedged"
	cfg.Routing.AdaptiveHedge = false
	cfg.Routing.HedgeDelay = 30 * time.Millisecond

	slowPrimary := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			select {
			case <-time.After(2 * time.Second):
				return &provider.SearchResponse{Provider: "keenable"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	fastBackup := &stubProvider{
		name:       "tavily",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{
				Provider: "tavily",
				Results:  []provider.SearchResult{{Title: "Fast Hedge", URL: "https://example.com"}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{slowPrimary, fastBackup}, nil)
	start := time.Now()
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "hedge test"})
	if err != nil {
		t.Fatalf("hedged search failed: %v", err)
	}
	if resp.Provider != "tavily" {
		t.Errorf("expected fast backup tavily to win hedge, got %s", resp.Provider)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("hedged search took too long: %s", time.Since(start))
	}
}

func TestRouterPage404DoesNotTripCircuitAndSingleflightCountsSaved(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchCacheTTL = 0

	var searchCalls atomic.Int32
	p := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			searchCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return &provider.SearchResponse{
				Provider: "keenable",
				Results:  []provider.SearchResult{{Title: "Hit", URL: "https://example.com"}},
			}, nil
		},
		fetchFn: func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return nil, &provider.APIError{Provider: "keenable", StatusCode: 404, Message: "not found"}
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{p}, []provider.Fetcher{p})

	// 5 consecutive 404 target pages MUST NOT trip keenable's circuit breaker or record provider failures!
	for i := 0; i < 5; i++ {
		_, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/missing"})
		if err == nil {
			t.Fatalf("expected 404 error")
		}
	}
	st := r.Status()
	fs := st.FetchStats24h["keenable"]
	if fs.Failures != 0 || fs.CircuitState != "closed" {
		t.Fatalf("404 target URLs should not penalize provider or open circuit, got %+v", fs)
	}

	// 5 concurrent identical searches -> exactly 4 saved (coalesced), NOT 5!
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.Search(context.Background(), provider.SearchRequest{Query: "exact sf"})
			if err != nil {
				t.Errorf("search failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if searchCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", searchCalls.Load())
	}
	if got := r.Status().CoalescedHits; got != 4 {
		t.Fatalf("expected exactly 4 coalesced follower hits (5-1), got %d", got)
	}
}

func TestRouterSharedCacheByteBudgetEvictsOldest(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.CacheMaxBytes = 700
	cfg.Routing.SearchCacheTTL = time.Minute
	cfg.Fetch.CacheTTL = time.Minute
	p := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{
				Provider: "keenable",
				Query:    req.Query,
				Results: []provider.SearchResult{{
					Title:   "Budget result",
					URL:     "https://example.com/" + req.Query,
					Snippet: strings.Repeat("x", 250),
				}},
			}, nil
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{p}, []provider.Fetcher{p})
	for _, query := range []string{"one", "two", "three"} {
		if _, err := r.Search(context.Background(), provider.SearchRequest{Query: query}); err != nil {
			t.Fatalf("search %q failed: %v", query, err)
		}
	}
	status := r.Status()
	if status.CacheBytes > cfg.Routing.CacheMaxBytes {
		t.Fatalf("cache exceeded shared byte budget: %d > %d", status.CacheBytes, cfg.Routing.CacheMaxBytes)
	}
	if status.SearchCache == 0 {
		t.Fatalf("expected at least one cache entry after eviction")
	}
	if _, err := r.Search(context.Background(), provider.SearchRequest{Query: "three"}); err != nil {
		t.Fatalf("cached search failed: %v", err)
	}
	status = r.Status()
	if status.CacheBytes > cfg.Routing.CacheMaxBytes {
		t.Fatalf("cache exceeded budget after hit: %d > %d", status.CacheBytes, cfg.Routing.CacheMaxBytes)
	}
}

func TestSearchContextSizeTruncatesLocalSnippetBudget(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.QueryHints = false
	cfg.Routing.SearchOrder = []string{"stub"}
	stub := &stubProvider{
		name:       "stub",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{Provider: "stub", Query: req.Query, Results: []provider.SearchResult{{Title: "long", URL: "https://example.test", Snippet: strings.Repeat("x", 2000)}}}, nil
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "q", ContextSize: "low"})
	if err != nil {
		t.Fatal(err)
	}
	if got := len([]rune(resp.Results[0].Snippet)); got != 601 {
		t.Fatalf("snippet rune length = %d, want 601 including ellipsis", got)
	}
	if !strings.HasSuffix(resp.Results[0].Snippet, "…") {
		t.Fatalf("snippet was not truncated: %q", resp.Results[0].Snippet)
	}
}

func TestBypassCacheDoesNotPolluteSharedCaches(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable"}
	cfg.Routing.FetchOrder = []string{"keenable"}
	var searchCalls, fetchCalls atomic.Int32
	stub := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			searchCalls.Add(1)
			return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "live", URL: "https://example.com/live"}}}, nil
		},
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			fetchCalls.Add(1)
			return &provider.FetchResponse{Provider: "keenable", URL: req.URL, Content: "live content"}, nil
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{stub}, []provider.Fetcher{stub})
	live, err := r.Search(context.Background(), provider.SearchRequest{Query: "live", NoCache: true})
	if err != nil || live.Cached {
		t.Fatalf("no_cache search should be live: %+v err=%v", live, err)
	}
	normal, err := r.Search(context.Background(), provider.SearchRequest{Query: "live"})
	if err != nil || normal.Cached || searchCalls.Load() != 2 {
		t.Fatalf("normal search must not hit no_cache result: %+v err=%v calls=%d", normal, err, searchCalls.Load())
	}
	zero := 0.0
	fetchLive, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/live", MaxAgeHours: &zero})
	if err != nil || fetchLive.Cached {
		t.Fatalf("max_age_hours=0 fetch should be live: %+v err=%v", fetchLive, err)
	}
	fetchNormal, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/live"})
	if err != nil || fetchNormal.Cached || fetchCalls.Load() != 2 {
		t.Fatalf("normal fetch must not hit live result: %+v err=%v calls=%d", fetchNormal, err, fetchCalls.Load())
	}
}

func TestFetchCacheIgnoresPresentationBudgetAndPreservesFreshness(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.FetchOrder = []string{"keenable"}
	cfg.Fetch.CacheTTL = time.Hour
	var calls atomic.Int32
	stub := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
			return nil, errors.New("unused")
		},
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			calls.Add(1)
			return &provider.FetchResponse{Provider: "keenable", URL: req.URL, Content: fmt.Sprintf("fetch-%d", calls.Load())}, nil
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{stub}, []provider.Fetcher{stub})
	url := "https://example.com/cache-key"
	first, err := r.Fetch(context.Background(), provider.FetchRequest{URL: url, MaxChars: 100})
	if err != nil || first.Cached {
		t.Fatalf("first fetch = %+v, err=%v", first, err)
	}
	second, err := r.Fetch(context.Background(), provider.FetchRequest{URL: url, MaxChars: 200})
	if err != nil || !second.Cached || calls.Load() != 1 {
		t.Fatalf("different presentation budgets should reuse the full cache: %+v err=%v calls=%d", second, err, calls.Load())
	}
	third, err := r.Fetch(context.Background(), provider.FetchRequest{URL: url, MaxChars: 200})
	if err != nil || !third.Cached || calls.Load() != 1 {
		t.Fatalf("same presentation budget should hit cache: %+v err=%v calls=%d", third, err, calls.Load())
	}
	zero := 0.0
	live, err := r.Fetch(context.Background(), provider.FetchRequest{URL: url, MaxChars: 200, MaxAgeHours: &zero})
	if err != nil || live.Cached || calls.Load() != 2 {
		t.Fatalf("max_age_hours=0 must bypass cache: %+v err=%v calls=%d", live, err, calls.Load())
	}
	negative := -1.0
	indexOnly, err := r.Fetch(context.Background(), provider.FetchRequest{URL: url, MaxChars: 200, MaxAgeHours: &negative})
	if err != nil || indexOnly.Cached || calls.Load() != 3 {
		t.Fatalf("max_age_hours=-1 must bypass local content cache: %+v err=%v calls=%d", indexOnly, err, calls.Load())
	}
}

func TestFetchFailureRedactsURLAndProviderError(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.FetchOrder = []string{"keenable"}
	stub := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
			return nil, errors.New("unused")
		},
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return nil, fmt.Errorf("upstream GET %s failed", req.URL)
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{stub}, []provider.Fetcher{stub})
	_, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/private?token=secret-value"})
	if err == nil || strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "?token=") {
		t.Fatalf("fetch failure leaked URL: %v", err)
	}
}
