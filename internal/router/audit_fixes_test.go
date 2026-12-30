package router

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestSingleflightLeaderCancelDoesNotFailWaiter(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.SearchOrder = []string{"keenable"}
	cfg.Routing.FetchOrder = []string{"keenable"}
	cfg.Server.RequestTimeout = 5 * time.Second
	cfg.Server.ProviderTimeout = 5 * time.Second

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	p := &stubProvider{
		name:       "keenable",
		configured: true,
		searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return &provider.SearchResponse{
					Provider: "keenable",
					Query:    req.Query,
					Results:  []provider.SearchResult{{Title: "ok", URL: "https://example.com"}},
				}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{p}, nil)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := r.Search(leaderCtx, provider.SearchRequest{Query: "shared query"})
		leaderErrCh <- err
	}()

	<-started

	waiterResCh := make(chan *provider.SearchResponse, 1)
	waiterErrCh := make(chan error, 1)
	go func() {
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "shared query"})
		if err != nil {
			waiterErrCh <- err
			return
		}
		waiterResCh <- resp
	}()

	// Give waiter time to attach to the in-flight singleflight group.
	time.Sleep(30 * time.Millisecond)

	// Cancel leader: leader must unblock immediately, while waiter still succeeds once upstream finishes.
	cancelLeader()
	select {
	case err := <-leaderErrCh:
		if err == nil {
			t.Fatalf("expected leader cancel error")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatalf("leader did not unblock promptly on cancel")
	}

	close(release)
	select {
	case err := <-waiterErrCh:
		t.Fatalf("waiter should not fail when leader cancels: %v", err)
	case resp := <-waiterResCh:
		if resp == nil || len(resp.Results) != 1 {
			t.Fatalf("unexpected waiter response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for waiter result")
	}
}

func TestSingleflightWaiterTimeoutUnblocksImmediately(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.FetchOrder = []string{"keenable"}

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	f := &stubProvider{
		name:       "keenable",
		configured: true,
		fetchFn: func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return &provider.FetchResponse{Provider: "keenable", URL: req.URL, Content: "hello"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	r := NewWithProviders(cfg, nil, []provider.Fetcher{f})
	go func() {
		_, _ = r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/slow"})
	}()
	<-started

	waiterCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := r.Fetch(waiterCtx, provider.FetchRequest{URL: "https://example.com/slow"}); err == nil {
		t.Fatalf("expected waiter timeout error")
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatalf("waiter blocked past its deadline: %v", time.Since(start))
	}
}

func TestSingleflightAllCallersCancelStopsProviderWork(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.SearchOrder = []string{"keenable"}
	cfg.Server.RequestTimeout = 5 * time.Second
	cfg.Server.ProviderTimeout = 5 * time.Second
	started := make(chan struct{})
	canceled := make(chan struct{})
	var once, cancelOnce sync.Once
	p := &stubProvider{name: "keenable", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		cancelOnce.Do(func() { close(canceled) })
		return nil, ctx.Err()
	}}
	r := NewWithProviders(cfg, []provider.Searcher{p}, nil)
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh := make(chan error, 2)
	go func() { _, err := r.Search(ctx1, provider.SearchRequest{Query: "shared"}); errCh <- err }()
	<-started
	go func() { _, err := r.Search(ctx2, provider.SearchRequest{Query: "shared"}); errCh <- err }()
	time.Sleep(40 * time.Millisecond)
	cancel1()
	cancel2()
	select {
	case <-canceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("provider work continued after all callers canceled")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-errCh:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("search caller did not unblock after cancellation")
		}
	}
}

func TestRouterSkipsIncompatibleAutoSearchers(t *testing.T) {
	jina := &stubProvider{name: "jina", configured: true}
	doubao := &stubProvider{name: "doubao", configured: true}
	chain := []provider.Searcher{jina, doubao}
	r := NewWithProviders(config.Default(), chain, nil)

	filtered := r.filterSearchersForRequest(chain, provider.SearchRequest{Query: "go", AllowedDomains: []string{"go.dev"}}, "")
	if len(filtered) != 1 || filtered[0].Name() != "doubao" {
		t.Fatalf("Jina should be skipped for domain filters: %+v", filtered)
	}
	filtered = r.filterSearchersForRequest(chain, provider.SearchRequest{Query: strings.Repeat("x", 101)}, "")
	if len(filtered) != 1 || filtered[0].Name() != "jina" {
		t.Fatalf("Doubao should be skipped for queries over 100 runes: %+v", filtered)
	}
	explicit := r.filterSearchersForRequest(chain, provider.SearchRequest{Query: "go", AllowedDomains: []string{"go.dev"}}, "jina")
	if len(explicit) != 2 {
		t.Fatalf("explicit provider selection must not be filtered: %+v", explicit)
	}
}

func TestStatusRedactsProxyAndDecisionURLCredentials(t *testing.T) {
	cfg := config.Default()
	cfg.Network.Proxy = "http://alice:topsecret@127.0.0.1:7897"
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:  true,
		Protocol: "systemone",
		BaseURL:  "https://user:pass@router.example.com/v1/systemone?token=raw-secret",
		Model:    "drex-latest",
	}

	provWithCreds := provider.NewExa(config.ExaConfig{
		Enabled: true,
		APIKeys: []string{"exa-secret"},
		BaseURL: "https://exauser:exapass@api.exa.ai?api_key=query-secret",
	}, nil, time.Minute)
	r := NewWithProviders(cfg, []provider.Searcher{provWithCreds}, nil)
	st := r.Status()
	if strings.Contains(st.ProxyMode, "alice") || strings.Contains(st.ProxyMode, "topsecret") {
		t.Fatalf("proxy_mode leaked credentials: %q", st.ProxyMode)
	}
	if st.ProxyMode != "http://127.0.0.1:7897" {
		t.Fatalf("unexpected redacted proxy_mode: %q", st.ProxyMode)
	}
	if st.DecisionRouter == nil || strings.Contains(st.DecisionRouter.BaseURL, "pass") || strings.Contains(st.DecisionRouter.BaseURL, "raw-secret") {
		t.Fatalf("decision base_url leaked credentials/query: %+v", st.DecisionRouter)
	}
	if st.DecisionRouter.BaseURL != "https://router.example.com/v1/systemone" {
		t.Fatalf("unexpected redacted decision base_url: %q", st.DecisionRouter.BaseURL)
	}
	if len(st.Providers) != 1 || st.Providers[0].BaseURL != "https://api.exa.ai" {
		t.Fatalf("provider base_url not redacted: %+v", st.Providers)
	}
}
