package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestSearchHedgedSingleProviderZeroHitOrErrorDoesNotPanic(t *testing.T) {
	tests := []struct {
		name    string
		search  func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error)
	}{
		{
			name: "zero_hits",
			search: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				return &provider.SearchResponse{Provider: "keenable", Query: req.Query}, nil
			},
		},
		{
			name: "error",
			search: func(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
				return nil, errors.New("provider unavailable")
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.StateFile = ""
			cfg.Routing.Policy = "ordered"
			cfg.Routing.SearchStrategy = "hedged"
			cfg.Routing.SearchCacheTTL = 0
			cfg.Routing.SearchOrder = []string{"keenable"}
			cfg.Routing.HedgeDelay = time.Millisecond

			stub := &stubProvider{
				name:       "keenable",
				configured: true,
				searchFn:   test.search,
			}
			r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			resp, err := r.Search(ctx, provider.SearchRequest{
				Query:    "single",
				Strategy: "hedged",
			})
			if test.name == "zero_hits" {
				if err != nil || resp == nil || len(resp.Results) != 0 {
					t.Fatalf("zero-hit search = %+v, err=%v", resp, err)
				}
			} else if err == nil {
				t.Fatalf("expected provider error, got response %+v", resp)
			}
		})
	}
}
