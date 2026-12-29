package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

// SearchRequest represents a normalized web search request.
type SearchRequest struct {
	Query          string
	Count          int
	Provider       string // "", "auto", "keenable", "tavily"
	Strategy       string // "", "single", "hedged", "fused", "auto"
	AllowedDomains []string
	BlockedDomains []string
	RecencyDays    int
	TimeRange      string // "", "day", "week", "month", "year"
	SearchDepth    string // Tavily: "auto", "basic", "fast", "ultra-fast", "advanced"
	Mode           string // Keenable: "pro", "realtime"
	NoCache        bool
	Explain        bool
}

// SearchResult is a single normalized search hit (possibly fused across multiple providers).
type SearchResult struct {
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Snippet     string   `json:"snippet"`
	PublishedAt string   `json:"published_at,omitempty"`
	Sources     []string `json:"sources,omitempty"`
	RRFScore    float64  `json:"rrf_score,omitempty"`
}

// AttemptTrace captures one provider attempt for optional explain diagnostics.
type AttemptTrace struct {
	Provider  string `json:"provider"`
	KeyHint   string `json:"key_hint,omitempty"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Hits      int    `json:"hits,omitempty"`
	Error     string `json:"error,omitempty"`
}

// RoutingTrace explains why a specific provider/strategy ran for a search call.
type RoutingTrace struct {
	Policy         string         `json:"policy"`
	Strategy       string         `json:"strategy"`
	Intent         string         `json:"intent,omitempty"`
	HedgeDelayMs   int64          `json:"hedge_delay_ms,omitempty"`
	CandidateOrder []string       `json:"candidate_order,omitempty"`
	HintsApplied   string         `json:"hints_applied,omitempty"`
	Cached         bool           `json:"cached,omitempty"`
	Coalesced      bool           `json:"coalesced,omitempty"`
	Attempts       []AttemptTrace `json:"attempts,omitempty"`
}

// SearchResponse is returned by a Searcher or Router.
type SearchResponse struct {
	Provider       string         `json:"provider"`
	FusedProviders []string       `json:"fused_providers,omitempty"`
	KeyHint        string         `json:"key_hint,omitempty"`
	Query          string         `json:"query"`
	Results        []SearchResult `json:"results"`
	Cached         bool           `json:"cached,omitempty"`
	Elapsed        time.Duration  `json:"elapsed_ms"`
	Trace          *RoutingTrace  `json:"trace,omitempty"`
}

// FetchRequest represents a normalized webpage fetch/extract request.
type FetchRequest struct {
	URL          string
	Provider     string // "", "auto", "keenable", "tavily", "local"
	Prompt       string // Optional extraction prompt (Keenable prompt / Tavily query)
	ExtractDepth string // Tavily: "basic" | "advanced"
	MaxAgeHours  *float64
	MaxChars     int // Upstream ceiling requested when fetching full text
}

// FetchResponse holds the full extracted Markdown/text of a page (before client-side offset slicing).
type FetchResponse struct {
	Provider string        `json:"provider"`
	KeyHint  string        `json:"key_hint,omitempty"`
	URL      string        `json:"url"`
	Title    string        `json:"title,omitempty"`
	Content  string        `json:"content"`
	Cached   bool          `json:"cached,omitempty"`
	Elapsed  time.Duration `json:"elapsed_ms"`
}

// ProviderStatus reports runtime status for a single provider (strictly redacted).
type ProviderStatus struct {
	Name        string              `json:"name"`
	Enabled     bool                `json:"enabled"`
	Configured  bool                `json:"configured"`
	Supports    []string            `json:"supports"`
	BaseURL     string              `json:"base_url,omitempty"`
	KeyStrategy string              `json:"key_strategy,omitempty"`
	AllowPublic bool                `json:"allow_public,omitempty"`
	HealthyKeys int                 `json:"healthy_keys,omitempty"`
	TotalKeys   int                 `json:"total_keys,omitempty"`
	QuotaRatio  float64             `json:"quota_headroom_ratio,omitempty"`
	Keys        []keypool.KeyStatus `json:"keys,omitempty"`
}

// Provider is the common interface implemented by search/fetch backends.
type Provider interface {
	Name() string
	Configured() bool
	Status() ProviderStatus
}

// Searcher can execute web searches.
type Searcher interface {
	Provider
	Search(ctx context.Context, req SearchRequest) (*SearchResponse, error)
}

// Fetcher can fetch/extract clean page content for a URL.
type Fetcher interface {
	Provider
	Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error)
}

// PoolAware is optionally implemented by providers backed by a multi-key pool.
type PoolAware interface {
	Headroom() (healthy int, total int, quotaRatio float64)
	ExportKeyState() map[string]state.KeySnapshot
	ImportKeyState(saved map[string]state.KeySnapshot)
	SetOnKeyStateChange(fn func())
}

// QuotaSyncer is optionally implemented by providers that expose a live usage/billing API.
type QuotaSyncer interface {
	SyncQuota(ctx context.Context) error
}

// ErrorScope identifies which boundary produced a provider failure.
type ErrorScope string

const (
	ErrorScopeProvider  ErrorScope = "provider"
	ErrorScopeTransport ErrorScope = "transport"
	ErrorScopeRequest   ErrorScope = "request"
	ErrorScopeTarget    ErrorScope = "target"
)

// APIError is the common typed provider failure. Scope and Retryable are explicit
// when a caller knows the boundary; EffectiveScope and IsRetryable provide safe
// status-based defaults for legacy constructors.
type APIError struct {
	Provider   string
	Scope      ErrorScope
	Retryable  bool
	StatusCode int
	RetryAfter time.Duration
	Message    string
	Cause      error

	// retryableSet distinguishes an explicit false from a legacy zero value.
	retryableSet bool
}

// NewAPIError constructs a typed upstream API error with status-derived retry policy.
func NewAPIError(provider string, statusCode int, retryAfter time.Duration, message string) *APIError {
	err := &APIError{
		Provider:   provider,
		StatusCode: statusCode,
		RetryAfter: retryAfter,
		Message:    message,
	}
	err.Scope = err.EffectiveScope()
	err.Retryable = err.isRetryableByStatus()
	err.retryableSet = true
	return err
}

// NewAPIErrorWithPolicy constructs an API error with an explicit scope/retry policy.
func NewAPIErrorWithPolicy(provider string, scope ErrorScope, retryable bool, statusCode int, retryAfter time.Duration, message string, cause error) *APIError {
	return &APIError{
		Provider:     provider,
		Scope:        scope,
		Retryable:    retryable,
		StatusCode:   statusCode,
		RetryAfter:   retryAfter,
		Message:      message,
		Cause:        cause,
		retryableSet: true,
	}
}

// NewTransportError wraps a network/transport failure as a retryable provider error.
func NewTransportError(provider string, cause error) *APIError {
	message := "transport failure"
	if cause != nil {
		message = cause.Error()
	}
	return NewAPIErrorWithPolicy(provider, ErrorScopeTransport, true, 0, 0, message, cause)
}

// NewRequestError marks malformed or unsupported input as a non-retryable request error.
// The optional cause is retained so callers can use errors.Is/errors.As.
func NewRequestError(provider, message string, causes ...error) *APIError {
	var cause error
	if len(causes) > 0 {
		cause = causes[0]
	}
	return NewAPIErrorWithPolicy(provider, ErrorScopeRequest, false, 0, 0, message, cause)
}

// EffectiveScope returns the explicit scope or a conservative status-based default.
func (e *APIError) EffectiveScope() ErrorScope {
	if e.Scope != "" {
		return e.Scope
	}
	switch e.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return ErrorScopeTarget
	case http.StatusBadRequest:
		return ErrorScopeRequest
	case http.StatusMethodNotAllowed:
		return ErrorScopeRequest
	case http.StatusConflict:
		return ErrorScopeRequest
	case http.StatusPreconditionFailed:
		return ErrorScopeRequest
	case http.StatusRequestEntityTooLarge:
		return ErrorScopeRequest
	case http.StatusRequestedRangeNotSatisfiable:
		return ErrorScopeRequest
	case http.StatusUnprocessableEntity:
		return ErrorScopeRequest
	case http.StatusUnsupportedMediaType:
		return ErrorScopeRequest
	case http.StatusUpgradeRequired:
		return ErrorScopeRequest
	case http.StatusPreconditionRequired:
		return ErrorScopeRequest
	case http.StatusRequestHeaderFieldsTooLarge:
		return ErrorScopeRequest
	default:
		return ErrorScopeProvider
	}
}

// isRetryableByStatus is the backwards-compatible HTTP status policy.
func (e *APIError) isRetryableByStatus() bool {
	switch {
	case e.StatusCode == 0:
		return true
	case e.StatusCode == http.StatusUnauthorized:
		return true
	case e.StatusCode == http.StatusForbidden:
		return true
	case e.StatusCode == http.StatusPaymentRequired:
		return true
	case e.StatusCode == http.StatusRequestTimeout:
		return true
	case e.StatusCode == http.StatusConflict:
		return true
	case e.StatusCode == http.StatusTooEarly:
		return true
	case e.StatusCode == http.StatusTooManyRequests:
		return true
	case e.StatusCode == 432 || e.StatusCode == 433 || e.StatusCode == 434:
		return true
	case e.StatusCode >= 500:
		return true
	default:
		return false
	}
}

// IsRetryable reports whether the provider or transport should be retried.
func (e *APIError) IsRetryable() bool {
	if e.retryableSet {
		return e.Retryable
	}
	if e.Retryable {
		return true
	}
	if e.Scope == ErrorScopeRequest || e.Scope == ErrorScopeTarget {
		return false
	}
	return e.isRetryableByStatus()
}

func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Provider, e.Message)
}

func (e *APIError) Unwrap() error { return e.Cause }

// IsProviderFault reports whether an error indicates an upstream provider/key/infrastructure
// failure (rate limit, auth, quota, 5xx, timeout, network error) rather than a page-level or
// request-level issue (e.g. target URL returning 404/410 or invalid user input).
// Router rolling stats and circuit breakers only penalize providers on provider faults.
func IsProviderFault(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var coolingErr *keypool.AllCoolingError
	if errors.As(err, &coolingErr) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsRetryable()
	}
	return true
}

// ExtractMarkdownTitle pulls the first ATX heading from Markdown text if no title was provided.
func ExtractMarkdownTitle(md string) string {
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		}
		if len(trimmed) > 0 && !strings.HasPrefix(trimmed, "---") && !strings.HasPrefix(trimmed, ">") {
			break
		}
	}
	return ""
}
