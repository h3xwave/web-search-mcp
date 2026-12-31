package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestSearchHedgedSingleProviderEntryShortcut(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchStrategy = "hedged"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable"}
	cfg.Routing.HedgeDelay = time.Millisecond

	providerFn := func(name string, fn func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error)) *stubProvider {
		return &stubProvider{name: name, configured: true, searchFn: fn}
	}

	t.Run("empty_chain", func(t *testing.T) {
		r := NewWithProviders(cfg, nil, nil)
		trace := &provider.RoutingTrace{}
		resp, err := r.searchHedged(context.Background(), provider.SearchRequest{Query: "single"}, nil, trace)
		if err == nil || resp != nil {
			t.Fatalf("empty chain should fail without panic: resp=%+v err=%v", resp, err)
		}
		if trace.HedgeDelayMs != 0 {
			t.Fatalf("single-provider shortcut polluted trace HedgeDelayMs: %d", trace.HedgeDelayMs)
		}
	})

	t.Run("zero_hits", func(t *testing.T) {
		stub := providerFn("keenable", func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{Provider: "keenable", Query: req.Query}, nil
		})
		r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
		trace := &provider.RoutingTrace{}
		resp, err := r.searchHedged(context.Background(), provider.SearchRequest{Query: "single"}, []provider.Searcher{stub}, trace)
		if err != nil || resp == nil || len(resp.Results) != 0 {
			t.Fatalf("zero-hit single provider search = %+v, err=%v", resp, err)
		}
		if trace.HedgeDelayMs != 0 {
			t.Fatalf("single-provider shortcut polluted trace HedgeDelayMs: %d", trace.HedgeDelayMs)
		}
	})

	t.Run("error", func(t *testing.T) {
		stub := providerFn("keenable", func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
			return nil, errors.New("provider unavailable")
		})
		r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
		resp, err := r.searchHedged(context.Background(), provider.SearchRequest{Query: "single"}, []provider.Searcher{stub}, &provider.RoutingTrace{})
		if err == nil || resp != nil {
			t.Fatalf("expected provider error, got resp=%+v err=%v", resp, err)
		}
	})

	t.Run("slow_single_provider", func(t *testing.T) {
		stub := providerFn("keenable", func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			select {
			case <-time.After(20 * time.Millisecond):
				return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "slow", URL: "https://example.com/slow"}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
		trace := &provider.RoutingTrace{}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		resp, err := r.searchHedged(ctx, provider.SearchRequest{Query: "single"}, []provider.Searcher{stub}, trace)
		if err != nil || resp == nil || len(resp.Results) != 1 || resp.Results[0].Title != "slow" {
			t.Fatalf("slow single provider search = %+v, err=%v", resp, err)
		}
		if trace.HedgeDelayMs != 0 {
			t.Fatalf("single-provider shortcut polluted trace HedgeDelayMs: %d", trace.HedgeDelayMs)
		}
	})
}
