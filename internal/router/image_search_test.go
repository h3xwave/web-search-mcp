package router

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

type stubImageProvider struct {
	stubProvider
	fallback bool
	imageFn  func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error)
}

func (s *stubImageProvider) SearchImages(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
	if s.imageFn != nil {
		return s.imageFn(ctx, req)
	}
	return &provider.ImageSearchResponse{
		Provider: s.name,
		Query:    req.Query,
		Results:  []provider.ImageResult{{Title: s.name, ImageURL: "https://img.example/" + s.name + ".png"}},
	}, nil
}

func (s *stubImageProvider) IsFallback() bool { return s.fallback }

func TestImageSearchOrderAndStatsIsolation(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"tavily", "firecrawl", "duck"}
	cfg.Routing.ImageSearchOrder = []string{"firecrawl", "tavily", "duck"}
	cfg.Routing.SearchCacheTTL = 0

	var fcCalls, tvCalls atomic.Int32
	fc := &stubImageProvider{
		stubProvider: stubProvider{name: "firecrawl", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			fcCalls.Add(1)
			return &provider.ImageSearchResponse{
				Provider: "firecrawl",
				Query:    req.Query,
				Results:  []provider.ImageResult{{Title: "FC", ImageURL: "https://img.example/fc.png"}},
			}, nil
		},
	}
	tv := &stubImageProvider{
		stubProvider: stubProvider{name: "tavily", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			tvCalls.Add(1)
			return &provider.ImageSearchResponse{Provider: "tavily", Query: req.Query}, nil
		},
	}
	duck := &stubImageProvider{stubProvider: stubProvider{name: "duck", configured: true}, fallback: true}

	r := NewWithProviders(cfg, []provider.Searcher{tv, fc, duck}, nil)
	resp, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "golang gopher", Explain: true})
	if err != nil {
		t.Fatalf("ImageSearch failed: %v", err)
	}
	if resp.Provider != "firecrawl" || fcCalls.Load() != 1 || tvCalls.Load() != 0 {
		t.Fatalf("expected firecrawl first per image_search_order, got resp=%+v fc=%d tv=%d", resp, fcCalls.Load(), tvCalls.Load())
	}
	if resp.Trace == nil || !slices.Equal(resp.Trace.CandidateOrder, []string{"firecrawl", "tavily", "duck"}) {
		t.Fatalf("unexpected trace: %+v", resp.Trace)
	}

	st := r.Status()
	if !slices.Equal(st.ImageSearchOrder, []string{"firecrawl", "tavily", "duck"}) {
		t.Fatalf("unexpected status.ImageSearchOrder: %+v", st.ImageSearchOrder)
	}
	if st.ImageStats24h["firecrawl"].Successes != 1 {
		t.Fatalf("expected image stats recorded for firecrawl: %+v", st.ImageStats24h)
	}
	if st.SearchStats24h["firecrawl"].Successes != 0 {
		t.Fatalf("image search must not pollute web_search stats: %+v", st.SearchStats24h)
	}
}

func TestImageSearchCacheNoCacheAndExplain(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.ImageSearchOrder = []string{"firecrawl"}
	cfg.Routing.SearchCacheTTL = 2 * time.Minute

	var calls atomic.Int32
	fc := &stubImageProvider{
		stubProvider: stubProvider{name: "firecrawl", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			calls.Add(1)
			return &provider.ImageSearchResponse{
				Provider: "firecrawl",
				Query:    req.Query,
				Results:  []provider.ImageResult{{Title: "Cached", ImageURL: "https://img.example/1.png"}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{fc}, nil)

	resp1, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "aurora", Count: 3})
	if err != nil || resp1.Cached || calls.Load() != 1 {
		t.Fatalf("call 1 unexpected: resp=%+v err=%v calls=%d", resp1, err, calls.Load())
	}

	resp2, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "aurora", Count: 3, Explain: true})
	if err != nil || !resp2.Cached || resp2.Trace == nil || !resp2.Trace.Cached || calls.Load() != 1 {
		t.Fatalf("call 2 expected cache hit: resp=%+v err=%v calls=%d", resp2, err, calls.Load())
	}
	if st := r.Status(); st.ImageCacheHit != 1 || st.ImageCache != 1 {
		t.Fatalf("unexpected image cache status: hits=%d entries=%d", st.ImageCacheHit, st.ImageCache)
	}

	resp3, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "aurora", Count: 3, NoCache: true})
	if err != nil || resp3.Cached || calls.Load() != 2 {
		t.Fatalf("call 3 expected live bypass: resp=%+v err=%v calls=%d", resp3, err, calls.Load())
	}
}

func TestImageSearchSingleflightCoalescingAndCancelForget(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.ImageSearchOrder = []string{"firecrawl"}
	cfg.Routing.SearchCacheTTL = 0

	// 1. Concurrent callers coalesce into 1 upstream call.
	gate := make(chan struct{})
	started := make(chan struct{})
	var startOnce sync.Once
	var calls atomic.Int32
	fc := &stubImageProvider{
		stubProvider: stubProvider{name: "firecrawl", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			calls.Add(1)
			startOnce.Do(func() { close(started) })
			<-gate
			return &provider.ImageSearchResponse{
				Provider: "firecrawl",
				Query:    req.Query,
				Results:  []provider.ImageResult{{Title: "Shared", ImageURL: "https://img.example/shared.png"}},
			}, nil
		},
	}
	r := NewWithProviders(cfg, []provider.Searcher{fc}, nil)

	var wg sync.WaitGroup
	resps := make([]*provider.ImageSearchResponse, 2)
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resps[0], errs[0] = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "coalesce", Explain: true})
	}()
	<-started
	go func() {
		defer wg.Done()
		resps[1], errs[1] = r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "coalesce", Explain: true})
	}()
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil || calls.Load() != 1 {
		t.Fatalf("coalesce failed: errs=%v calls=%d", errs, calls.Load())
	}
	if r.Status().CoalescedHits < 1 {
		t.Fatalf("expected coalesced hit counter >= 1, got %d", r.Status().CoalescedHits)
	}

	// 2. When Caller 1 cancels and its callback takes time to unwind, Caller 2 must NOT receive context.Canceled.
	firstStarted := make(chan struct{})
	firstUnwind := make(chan struct{})
	var calls2 atomic.Int32
	fc2 := &stubImageProvider{
		stubProvider: stubProvider{name: "firecrawl", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			n := calls2.Add(1)
			if n == 1 {
				close(firstStarted)
				<-ctx.Done()
				<-firstUnwind // simulate slow unwind after cancel
				return nil, ctx.Err()
			}
			return &provider.ImageSearchResponse{
				Provider: "firecrawl",
				Query:    req.Query,
				Results:  []provider.ImageResult{{Title: "Fresh", ImageURL: "https://img.example/fresh.png"}},
			}, nil
		},
	}
	r2 := NewWithProviders(cfg, []provider.Searcher{fc2}, nil)

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := r2.ImageSearch(ctx1, provider.ImageSearchRequest{Query: "forget-check"})
		err1Ch <- err
	}()
	<-firstStarted
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller 1 canceled, got %v", err)
	}

	// First callback is STILL unwinding (firstUnwind not closed), yet Caller 2 must start a fresh flight and succeed!
	resp2, err2 := r2.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "forget-check"})
	close(firstUnwind)
	if err2 != nil || resp2 == nil || len(resp2.Results) != 1 || resp2.Results[0].Title != "Fresh" {
		t.Fatalf("caller 2 failed during caller 1 unwind (Forget missing?): resp=%+v err=%v", resp2, err2)
	}
}

func TestImageSearchSkipsDoubaoOver100RunesAndFailsOver(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.ImageSearchOrder = []string{"doubao", "firecrawl"}
	cfg.Routing.SearchCacheTTL = 0

	var dbCalls, fcCalls atomic.Int32
	db := &stubImageProvider{
		stubProvider: stubProvider{name: "doubao", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			dbCalls.Add(1)
			if len([]rune(req.Query)) > 100 {
				return nil, provider.NewRequestError("doubao", "query too long")
			}
			return &provider.ImageSearchResponse{Provider: "doubao", Query: req.Query, Results: []provider.ImageResult{{ImageURL: "https://img.example/db.png"}}}, nil
		},
	}
	fc := &stubImageProvider{
		stubProvider: stubProvider{name: "firecrawl", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			fcCalls.Add(1)
			return &provider.ImageSearchResponse{Provider: "firecrawl", Query: req.Query, Results: []provider.ImageResult{{ImageURL: "https://img.example/fc.png"}}}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{db, fc}, nil)
	longQ := strings.Repeat("图", 101)

	resp, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: longQ})
	if err != nil || resp.Provider != "firecrawl" || dbCalls.Load() != 0 || fcCalls.Load() != 1 {
		t.Fatalf("expected auto routing to skip doubao for >100 runes, got resp=%+v err=%v db=%d fc=%d", resp, err, dbCalls.Load(), fcCalls.Load())
	}

	// Explicit provider="doubao" is not filtered out and returns the explicit error.
	if _, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: longQ, Provider: "doubao"}); err == nil {
		t.Fatal("expected explicit doubao request with >100 runes to fail")
	}
}

func TestImageSearchAdaptiveFallbackOrderingAndNoCacheOnDegradedEmpty(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.ImageSearchOrder = []string{"tavily", "duck"}
	cfg.Routing.SearchCacheTTL = 2 * time.Minute

	var tvFail atomic.Bool
	tvFail.Store(true)
	var tvCalls, duckCalls atomic.Int32
	tv := &stubImageProvider{
		stubProvider: stubProvider{name: "tavily", configured: true},
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			tvCalls.Add(1)
			if tvFail.Load() {
				return nil, provider.NewAPIError("tavily", 502, 0, "upstream down")
			}
			return &provider.ImageSearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.ImageResult{{ImageURL: "https://img.example/tv.png"}}}, nil
		},
	}
	duck := &stubImageProvider{
		stubProvider: stubProvider{name: "duck", configured: true},
		fallback:     true,
		imageFn: func(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
			duckCalls.Add(1)
			return &provider.ImageSearchResponse{Provider: "duck", Query: req.Query, Results: []provider.ImageResult{}}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{tv, duck}, nil)
	resp1, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "degraded"})
	if err != nil || resp1.Provider != "duck" || len(resp1.Results) != 0 {
		t.Fatalf("expected degraded empty duck fallback, got resp=%+v err=%v", resp1, err)
	}
	// Degraded empty response must NOT be cached, so once tavily recovers the next call gets real results.
	tvFail.Store(false)
	resp2, err := r.ImageSearch(context.Background(), provider.ImageSearchRequest{Query: "degraded"})
	if err != nil || resp2.Provider != "tavily" || len(resp2.Results) != 1 {
		t.Fatalf("expected recovered tavily on next call, got resp=%+v err=%v", resp2, err)
	}
}


func TestImageFlightRefsKeepSharedContextForDelayedDoChan(t *testing.T) {
	cfg := config.Default()
	r := NewWithProviders(cfg, nil, nil)

	key := "image-delayed-dochan-flight"
	_, flight, releaseLeader := r.acquireImageFlight(context.Background(), key)
	defer releaseLeader()
	workWaiter, _, releaseWaiter := r.acquireImageFlight(context.Background(), key)
	defer releaseWaiter()

	started := make(chan struct{})
	allowReturn := make(chan struct{})
	first := r.imageSF.DoChan(key, func() (any, error) {
		close(started)
		r.finishImageFlight(key, flight)
		<-allowReturn
		return "done", nil
	})
	<-started
	close(allowReturn)

	if got := (<-first).Val; got != "done" {
		t.Fatalf("first result = %v, want done", got)
	}

	second := r.imageSF.DoChan(key, func() (any, error) {
		if err := workWaiter.Err(); err != nil {
			return nil, err
		}
		return "fresh", nil
	})
	result := <-second
	if result.Err != nil {
		t.Fatalf("delayed image DoChan used canceled flight context: %v", result.Err)
	}
	if result.Val != "fresh" {
		t.Fatalf("second result = %v, want fresh", result.Val)
	}
}
