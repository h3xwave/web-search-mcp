package router

import "github.com/h3xwave/web-search-mcp/internal/provider"

// FetchError carries the routing trace of a failed fetch so callers can
// surface per-provider attempts without losing the underlying error.
type FetchError struct {
	Err   error
	Trace *provider.RoutingTrace
}

func (e *FetchError) Error() string {
	if e == nil || e.Err == nil {
		return "fetch failed"
	}
	return e.Err.Error()
}

func (e *FetchError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
