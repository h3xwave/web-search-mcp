package router

import (
	"context"

	"github.com/h3xwave/web-search-mcp/internal/provider"
)

// SearchCoordinator owns the search request boundary. The Router remains the
// shared dependency container while search execution can evolve independently.
type SearchCoordinator struct {
	router *Router
}

// Search executes a normalized search through the coordinator-owned boundary.
func (c *SearchCoordinator) Search(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	return c.router.searchInternal(ctx, req)
}

// FetchCoordinator owns the fetch request boundary. It is deliberately
// independent from SearchCoordinator so their policies and caches can diverge.
type FetchCoordinator struct {
	router *Router
}

// Fetch executes a normalized fetch through the coordinator-owned boundary.
func (c *FetchCoordinator) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return c.router.fetchInternal(ctx, req)
}

// FetchBatch concurrently fetches multiple URLs through the coordinator-owned boundary
// with bounded concurrency and per-URL failure isolation.
func (c *FetchCoordinator) FetchBatch(ctx context.Context, reqs []provider.FetchRequest) ([]provider.BatchFetchItem, error) {
	return c.router.fetchBatchInternal(ctx, reqs)
}
