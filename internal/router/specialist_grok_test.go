package router

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

type stubSpecialistFetcher struct {
	supports func(string) bool
	fetchFn  func(context.Context, provider.FetchRequest) (*provider.FetchResponse, error)
	calls    atomic.Int32
}

func (s *stubSpecialistFetcher) Name() string     { return "specialist" }
func (s *stubSpecialistFetcher) Configured() bool { return true }
func (s *stubSpecialistFetcher) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: "specialist", Enabled: true, Configured: true, Supports: []string{"fetch"}}
}
func (s *stubSpecialistFetcher) SupportsURL(u string) bool { return s.supports(u) }
func (s *stubSpecialistFetcher) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	s.calls.Add(1)
	return s.fetchFn(ctx, req)
}

type stubCountingFetcher struct {
	name    string
	fetchFn func(context.Context, provider.FetchRequest) (*provider.FetchResponse, error)
	calls   atomic.Int32
}

func (s *stubCountingFetcher) Name() string     { return s.name }
func (s *stubCountingFetcher) Configured() bool { return true }
func (s *stubCountingFetcher) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: true, Supports: []string{"fetch"}}
}
func (s *stubCountingFetcher) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	s.calls.Add(1)
	return s.fetchFn(ctx, req)
}

func TestRouterPrependsSpecialistAndFallsBackCleanly(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.FetchOrder = []string{"firecrawl"}
	cfg.Fetch.AllowPrivateURLs = true

	spec := &stubSpecialistFetcher{
		supports: func(u string) bool { return strings.Contains(u, "github.com/") },
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			if strings.Contains(req.URL, "/issues/404") {
				return nil, provider.NewAPIErrorWithPolicy("specialist", provider.ErrorScopeTarget, false, http.StatusNotFound, 0, "private repo", nil)
			}
			return &provider.FetchResponse{
				Provider:   "specialist",
				SourceType: "github_issue",
				URL:        req.URL,
				Title:      "Issue #1",
				Content:    "# Issue #1\n\nStructured body",
			}, nil
		},
	}
	paid := &stubCountingFetcher{
		name: "firecrawl",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return &provider.FetchResponse{Provider: "firecrawl", URL: req.URL, Title: "Fallback", Content: "Paid body"}, nil
		},
	}

	r := NewWithProviders(cfg, nil, []provider.Fetcher{spec, paid})

	// 1. Matching URL hits specialist without touching paid fetcher.
	resp, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://github.com/org/repo/issues/1"})
	if err != nil {
		t.Fatalf("Fetch matching specialist URL failed: %v", err)
	}
	if resp.Provider != "specialist" || resp.SourceType != "github_issue" || paid.calls.Load() != 0 {
		t.Fatalf("expected specialist hit with 0 paid calls, got provider=%s paidCalls=%d", resp.Provider, paid.calls.Load())
	}

	// 2. Specialist failure (private repo 404) falls through to paid fetcher and leaves trace.
	resp2, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://github.com/org/private/issues/404"})
	if err != nil {
		t.Fatalf("Fetch fallback after specialist 404 failed: %v", err)
	}
	if resp2.Provider != "firecrawl" || paid.calls.Load() != 1 || resp2.Trace == nil || len(resp2.Trace.Attempts) != 2 {
		t.Fatalf("expected failover to firecrawl with 2 trace attempts, got resp=%+v", resp2)
	}

	// 3. Explicit provider override or extraction prompt skips specialist.
	specCallsBefore := spec.calls.Load()
	resp3, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://github.com/org/repo/issues/2", Prompt: "extract metrics"})
	if err != nil || resp3.Provider != "firecrawl" || spec.calls.Load() != specCallsBefore {
		t.Fatalf("prompt extraction should bypass specialist, got resp=%+v err=%v", resp3, err)
	}
}

func TestDetectFetchBlockPageCatchesReaderTargetErrorWarning(t *testing.T) {
	reason := detectFetchBlockPage("https://example.com/gone", &provider.FetchResponse{
		Provider: "jina",
		URL:      "https://example.com/gone",
		Content:  "Warning: Target URL returned error 410: Gone\n\nContent removed.",
	})
	if reason == "" {
		t.Fatal("expected detectFetchBlockPage to flag Jina Target URL returned error 410 warning")
	}
}

type stubXSearcher struct {
	name string
	fn   func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error)
}

func (s *stubXSearcher) Name() string     { return s.name }
func (s *stubXSearcher) Configured() bool { return true }
func (s *stubXSearcher) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: true, Supports: []string{"search"}}
}
func (s *stubXSearcher) Search(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	return s.fn(ctx, req)
}

func TestRouterOptInGrokRoutingOnExplicitXQueries(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable"}
	cfg.Providers.Grok.Enabled = true

	var grokCalls, keenCalls atomic.Int32
	var failGrok atomic.Bool
	keen := &stubXSearcher{
		name: "keenable",
		fn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			keenCalls.Add(1)
			return &provider.SearchResponse{
				Provider: "keenable",
				Query:    req.Query,
				Results:  []provider.SearchResult{{Title: "Keen Result", URL: "https://example.com/k", Snippet: "keen"}},
			}, nil
		},
	}
	grok := &stubXSearcher{
		name: "grok",
		fn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			grokCalls.Add(1)
			if failGrok.Load() {
				return nil, provider.NewAPIError("grok", http.StatusBadGateway, 0, "grok down")
			}
			return &provider.SearchResponse{
				Provider: "grok",
				Query:    req.Query,
				Results:  []provider.SearchResult{{Title: "X Post", URL: "https://x.com/user/status/1", Snippet: "tweet"}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{keen, grok}, nil)

	// 1. Ordinary queries (including ambiguous "X" terms) must NEVER touch Grok.
	for _, q := range []string{
		"Go memory model",
		"macOS X install guide",
		"x86 assembly tutorial",
		"x.computer language reference",
		"notwitter.com migration guide",
	} {
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: q, NoCache: true})
		if err != nil {
			t.Fatalf("Search(%q) failed: %v", q, err)
		}
		if resp.Provider != "keenable" {
			t.Fatalf("ordinary query %q routed to %q, want keenable", q, resp.Provider)
		}
	}
	if grokCalls.Load() != 0 {
		t.Fatalf("grok should not be called on ordinary queries, got %d calls", grokCalls.Load())
	}

	// 2. Explicit X/Twitter query routes to Grok automatically.
	respX, err := r.Search(context.Background(), provider.SearchRequest{Query: "推特 最新 AI 开源动态", NoCache: true})
	if err != nil {
		t.Fatalf("explicit X query failed: %v", err)
	}
	if respX.Provider != "grok" || grokCalls.Load() != 1 {
		t.Fatalf("expected grok on explicit X query, got provider=%q calls=%d", respX.Provider, grokCalls.Load())
	}

	// 3. When Grok fails on an X/Twitter query, router falls back cleanly to the normal chain.
	failGrok.Store(true)
	respFallback, err := r.Search(context.Background(), provider.SearchRequest{Query: "site:x.com golang release", NoCache: true})
	if err != nil || respFallback.Provider != "keenable" {
		t.Fatalf("expected failover to keenable when grok fails, got resp=%+v err=%v", respFallback, err)
	}
	failGrok.Store(false)

	// 4. Explicit provider="grok" works for any query.
	respExplicit, err := r.Search(context.Background(), provider.SearchRequest{Query: "any topic", Provider: "grok", NoCache: true})
	if err != nil || respExplicit.Provider != "grok" {
		t.Fatalf("explicit provider=grok failed: resp=%+v err=%v", respExplicit, err)
	}
}
