package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

type batchStubFetcher struct {
	name    string
	fetchFn func(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error)
}

func (f *batchStubFetcher) Name() string     { return f.name }
func (f *batchStubFetcher) Configured() bool { return true }
func (f *batchStubFetcher) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: f.name, Enabled: true, Configured: true, Supports: []string{"fetch"}}
}
func (f *batchStubFetcher) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return f.fetchFn(ctx, req)
}

func TestFetchBatchBoundedConcurrencyAndOrder(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.FetchOrder = []string{"keenable"}

	var inFlight, maxInFlight atomic.Int64
	f := &batchStubFetcher{
		name: "keenable",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			inFlight.Add(-1)
			return &provider.FetchResponse{
				Provider: "keenable",
				URL:      req.URL,
				Content:  "body for " + req.URL,
			}, nil
		},
	}

	r := NewWithProviders(cfg, nil, []provider.Fetcher{f})
	reqs := make([]provider.FetchRequest, MaxBatchFetchURLs)
	for i := range reqs {
		reqs[i] = provider.FetchRequest{URL: fmt.Sprintf("https://example.com/p/%d", i+1)}
	}

	items, err := r.FetchBatch(context.Background(), reqs)
	if err != nil {
		t.Fatalf("FetchBatch returned unexpected error: %v", err)
	}
	if len(items) != MaxBatchFetchURLs {
		t.Fatalf("expected %d items, got %d", MaxBatchFetchURLs, len(items))
	}
	for i, item := range items {
		wantURL := fmt.Sprintf("https://example.com/p/%d", i+1)
		if item.Err != nil || item.Response == nil {
			t.Fatalf("item %d failed: %+v", i, item)
		}
		if item.URL != wantURL || item.Response.Content != "body for "+wantURL {
			t.Fatalf("item %d out of order: got %+v want %s", i, item, wantURL)
		}
	}
	peak := maxInFlight.Load()
	if peak < 2 || peak > defaultBatchFetchConcurrency {
		t.Fatalf("expected bounded concurrency in [2..%d], got peak=%d", defaultBatchFetchConcurrency, peak)
	}
}

func TestFetchBatchPartialFailureAndCacheReuse(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.FetchOrder = []string{"keenable"}

	var calls atomic.Int64
	f := &batchStubFetcher{
		name: "keenable",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			calls.Add(1)
			if strings.HasSuffix(req.URL, "/403") {
				return nil, errors.New("HTTP 403 forbidden")
			}
			return &provider.FetchResponse{
				Provider: "keenable",
				URL:      req.URL,
				Content:  "ok:" + req.URL,
			}, nil
		},
	}

	r := NewWithProviders(cfg, nil, []provider.Fetcher{f})
	items, err := r.FetchBatch(context.Background(), []provider.FetchRequest{
		{URL: "https://example.com/a"},
		{URL: "https://example.com/403"},
		{URL: "https://example.com/b"},
	})
	if err != nil {
		t.Fatalf("partial success should not fail whole batch: %v", err)
	}
	if items[0].Err != nil || items[0].Response == nil || items[0].Response.Content != "ok:https://example.com/a" {
		t.Fatalf("expected item 0 success, got %+v", items[0])
	}
	if items[1].Err == nil || !strings.Contains(items[1].Err.Error(), "403") {
		t.Fatalf("expected item 1 error containing 403, got %+v", items[1])
	}
	if items[2].Err != nil || items[2].Response == nil || items[2].Response.Content != "ok:https://example.com/b" {
		t.Fatalf("expected item 2 success, got %+v", items[2])
	}

	// Follow-up single Fetch should serve from cache with 0 new backend calls.
	before := calls.Load()
	cachedResp, err := r.Fetch(context.Background(), provider.FetchRequest{URL: "https://example.com/a"})
	if err != nil || !cachedResp.Cached {
		t.Fatalf("expected cached follow-up fetch, got resp=%+v err=%v", cachedResp, err)
	}
	if calls.Load() != before {
		t.Fatalf("expected 0 backend calls on cached follow-up, got +%d", calls.Load()-before)
	}
}

func TestFetchBatchAllFailedAndValidation(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.FetchOrder = []string{"keenable"}

	f := &batchStubFetcher{
		name: "keenable",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return nil, errors.New("upstream down for " + req.URL)
		},
	}
	r := NewWithProviders(cfg, nil, []provider.Fetcher{f})

	if _, err := r.FetchBatch(context.Background(), nil); err == nil {
		t.Fatalf("expected error on empty batch")
	}
	tooMany := make([]provider.FetchRequest, MaxBatchFetchURLs+1)
	for i := range tooMany {
		tooMany[i] = provider.FetchRequest{URL: fmt.Sprintf("https://example.com/%d", i)}
	}
	if _, err := r.FetchBatch(context.Background(), tooMany); err == nil {
		t.Fatalf("expected error when exceeding MaxBatchFetchURLs")
	}

	items, err := r.FetchBatch(context.Background(), []provider.FetchRequest{
		{URL: "https://example.com/x"},
		{URL: "https://example.com/y"},
	})
	if err == nil {
		t.Fatalf("expected error when all URLs fail")
	}
	if len(items) != 2 || items[0].Err == nil || items[1].Err == nil {
		t.Fatalf("expected per-item errors preserved, got %+v", items)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	items, err = r.FetchBatch(canceledCtx, []provider.FetchRequest{
		{URL: "https://example.com/c1"},
		{URL: "https://example.com/c2"},
	})
	if err == nil || len(items) != 2 {
		t.Fatalf("expected canceled batch error with 2 items, got err=%v items=%+v", err, items)
	}
}
