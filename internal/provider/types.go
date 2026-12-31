package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

// SearchRequest represents a normalized web search request.
type SearchRequest struct {
	RequestID      string
	Query          string
	Count          int
	Provider       string // "", "auto", "keenable", "tavily", "doubao", "firecrawl", "zhihu", "zhihu_global", "yuanbao", "jina", "exa", "you", "searxng", "duck"
	Strategy       string // "", "single", "hedged", "fused", "auto"
	AllowedDomains []string
	BlockedDomains []string
	RecencyDays    int
	TimeRange      string // "", "day", "week", "month", "year"
	SearchDepth    string // Tavily: "auto", "basic", "fast", "ultra-fast", "advanced"
	Mode           string // Keenable: "pro", "realtime"
	NoCache        bool
	Explain        bool
	ContextSize    string // local output context budget: low | medium | high (default medium)
}

var attemptURLPattern = regexp.MustCompile(`https?://[^\s;,)]+`)

// RedactAttemptError removes URLs and query-bearing targets from optional provider
// traces while retaining enough text to diagnose routing failures.
func RedactAttemptError(err error) string {
	if err == nil {
		return ""
	}
	return attemptURLPattern.ReplaceAllString(err.Error(), "<url>")
}

// SearchResult is a single normalized search hit (possibly fused across multiple providers).
type SearchResult struct {
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Snippet     string   `json:"snippet"`
	PublishedAt string   `json:"published_at,omitempty"`
	Meta        string   `json:"meta,omitempty"`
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

// DecisionTrace records optional decision-model routing details for explain diagnostics.
type DecisionTrace struct {
	Protocol          string             `json:"protocol,omitempty"`
	Model             string             `json:"model,omitempty"`
	UsedFallbackModel bool               `json:"used_fallback_model,omitempty"`
	PrimaryError      string             `json:"primary_error,omitempty"`
	Provider          string             `json:"provider,omitempty"`
	Confidence        float64            `json:"confidence,omitempty"`
	Probabilities     map[string]float64 `json:"probabilities,omitempty"`
	Strategy          string             `json:"strategy,omitempty"`
	Rewritten         string             `json:"rewritten_query,omitempty"`
	Fresh             bool               `json:"fresh,omitempty"`
	ElapsedMs         int64              `json:"elapsed_ms,omitempty"`
	Cached            bool               `json:"cached,omitempty"`
	Fallback          string             `json:"fallback,omitempty"`
}

// RoutingTrace explains why a specific provider/strategy ran for a search call.
type RoutingTrace struct {
	RequestID      string         `json:"request_id,omitempty"`
	DeadlineUnixMs int64          `json:"deadline_unix_ms,omitempty"`
	Policy         string         `json:"policy"`
	Strategy       string         `json:"strategy"`
	Intent         string         `json:"intent,omitempty"`
	Language       string         `json:"language,omitempty"`
	HedgeDelayMs   int64          `json:"hedge_delay_ms,omitempty"`
	CandidateOrder []string       `json:"candidate_order,omitempty"`
	HintsApplied   string         `json:"hints_applied,omitempty"`
	Decision       *DecisionTrace `json:"decision,omitempty"`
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
	RequestID    string
	URL          string
	Provider     string // "", "auto", "keenable", "tavily", "firecrawl", "jina", "local"
	Prompt       string // Optional extraction prompt (Keenable prompt / Tavily query)
	ExtractDepth string // Tavily: "basic" | "advanced"
	MaxAgeHours  *float64
	MaxChars     int // Upstream ceiling requested when fetching full text
}

// FetchResponse holds the full extracted Markdown/text of a page (before client-side offset slicing).
type FetchResponse struct {
	Provider   string        `json:"provider"`
	SourceType string        `json:"source_type,omitempty"`
	KeyHint    string        `json:"key_hint,omitempty"`
	URL        string        `json:"url"`
	Title      string        `json:"title,omitempty"`
	Content    string        `json:"content"`
	Cached     bool          `json:"cached,omitempty"`
	Elapsed    time.Duration `json:"elapsed_ms"`
	Trace      *RoutingTrace `json:"trace,omitempty"`
}

// BatchFetchItem holds the per-URL outcome of a concurrent FetchBatch call.
type BatchFetchItem struct {
	URL          string         `json:"url"`
	Response     *FetchResponse `json:"response,omitempty"`
	Err          error          `json:"-"`
	Provider     string         `json:"-"`
	Prompt       string         `json:"-"`
	ExtractDepth string         `json:"-"`
	MaxAgeHours  *float64       `json:"-"`
	Trace        *RoutingTrace  `json:"trace,omitempty"`
}

// ProviderStatus reports runtime status for a single provider (strictly redacted).
type ProviderStatus struct {
	Name                 string              `json:"name"`
	Enabled              bool                `json:"enabled"`
	Configured           bool                `json:"configured"`
	Supports             []string            `json:"supports"`
	BaseURL              string              `json:"base_url,omitempty"`
	KeyStrategy          string              `json:"key_strategy,omitempty"`
	AllowPublic          bool                `json:"allow_public,omitempty"`
	HealthyKeys          int                 `json:"healthy_keys,omitempty"`
	TotalKeys            int                 `json:"total_keys,omitempty"`
	OmittedHealthyKeys   int                 `json:"omitted_healthy_keys,omitempty"`
	OmittedUnhealthyKeys int                 `json:"omitted_unhealthy_keys,omitempty"`
	QuotaRatio           float64             `json:"quota_headroom_ratio,omitempty"`
	Keys                 []keypool.KeyStatus `json:"keys,omitempty"`
}

// Provider is the common interface implemented by search/fetch backends.
type Provider interface {
	Name() string
	Configured() bool
	Status() ProviderStatus
}

// ImageSearchRequest describes an image search request routed through configured providers.
type ImageSearchRequest struct {
	RequestID  string
	Query      string
	Count      int
	Provider   string // "", "auto", "tavily", "firecrawl", "doubao", "searxng", "duck"
	Region     string
	SafeSearch string
	NoCache    bool
	Explain    bool
}

// ImageResult is an image URL plus its source page metadata.
type ImageResult struct {
	Title        string `json:"title,omitempty"`
	ImageURL     string `json:"image_url"`
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
	SourceURL    string `json:"source_url,omitempty"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
}

// ImageSearchResponse wraps image results with routing metadata.
type ImageSearchResponse struct {
	Provider  string        `json:"provider"`
	KeyHint   string        `json:"key_hint,omitempty"`
	Query     string        `json:"query"`
	Results   []ImageResult `json:"results"`
	Elapsed   time.Duration `json:"-"`
	ElapsedMs int64         `json:"elapsed_ms"`
	Cached    bool          `json:"cached,omitempty"`
	Trace     *RoutingTrace `json:"trace,omitempty"`
}

// ImageSearcher is implemented by providers that expose image search.
type ImageSearcher interface {
	Provider
	SearchImages(ctx context.Context, req ImageSearchRequest) (*ImageSearchResponse, error)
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

// FallbackProvider is optionally implemented by keyless/best-effort fallback backends
// (such as DuckDuckGo HTML scraping or local HTML fetching) so routers keep healthy
// keyed API providers ahead of them unless explicitly ordered first.
type FallbackProvider interface {
	IsFallback() bool
}

// URLMatcher is optionally implemented by specialist fetchers that handle only a
// known set of URL patterns (e.g. GitHub issues/PRs/releases, StackExchange, arXiv, Wikipedia).
type URLMatcher interface {
	SupportsURL(rawURL string) bool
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
func NewAPIError(provider string, statusCode int, retryAfter time.Duration, message string, causes ...error) *APIError {
	var cause error
	if len(causes) > 0 {
		cause = causes[0]
	}
	err := &APIError{
		Provider:   provider,
		StatusCode: statusCode,
		RetryAfter: retryAfter,
		Message:    message,
		Cause:      cause,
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

// ErrResponseTooLarge is returned by ReadBodyLimited when an upstream body exceeds maxBytes.
var ErrResponseTooLarge = errors.New("response body exceeded maximum size")

// NewResponseError marks a corrupt or oversized HTTP 200 upstream response as
// non-retryable across keys so broken payloads do not cool down healthy API keys.
func NewResponseError(provider, message string, cause error) *APIError {
	return NewAPIErrorWithPolicy(provider, ErrorScopeProvider, false, 0, 0, message, cause)
}

// ReadBodyLimited reads up to maxBytes from r and returns an explicit error if the
// stream exceeds maxBytes rather than silently truncating JSON mid-payload.
func ReadBodyLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return io.ReadAll(r)
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, maxBytes)
	}
	return raw, nil
}

// runKeyedPool executes fn across keypool candidates, prioritizing caller cancellation
// before error classification so timeouts and hedged/fused cancellations never cool down keys.
func runKeyedPool[T any](
	ctx context.Context,
	pool *keypool.Pool,
	fn func(cand keypool.Candidate) (T, time.Duration, error),
) (T, error) {
	var zero T
	candidates, err := pool.PickOrder()
	if err != nil {
		return zero, err
	}

	var lastErr error
	processed := 0
	defer func() { pool.ReleaseUnused(candidates, processed) }()

	for _, cand := range candidates {
		processed++
		if !pool.ReserveAttempt(cand.Index) {
			// Another request owns this candidate's reservation. Release only this
			// caller's half-open probe lease; never decrement the other request's
			// monthInFlight counter.
			if cand.HalfOpen {
				pool.ReleaseProbeWithToken(cand.Index, cand.ProbeToken)
			}
			continue
		}
		var resp T
		var elapsed time.Duration
		var err error
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					pool.CancelAttemptWithToken(cand.Index, cand.ProbeToken)
					panic(recovered)
				}
			}()
			resp, elapsed, err = fn(cand)
		}()
		if err == nil {
			pool.RecordSuccessWithToken(cand.Index, cand.ProbeToken, elapsed)
			return resp, nil
		}
		if ctx.Err() != nil {
			pool.CancelAttemptWithToken(cand.Index, cand.ProbeToken)
			return zero, ctx.Err()
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if !apiErr.IsRetryable() {
				pool.CancelAttemptWithToken(cand.Index, cand.ProbeToken)
				return zero, err
			}
			retryable := pool.RecordFailureWithToken(cand.Index, cand.ProbeToken, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			if !retryable {
				return zero, err
			}
			continue
		}
		pool.RecordFailureWithToken(cand.Index, cand.ProbeToken, 0, 0, err.Error())
	}
	if lastErr == nil {
		lastErr = errors.New("all API keys reached their monthly limit")
	}
	return zero, lastErr
}

// EffectiveScope returns the explicit scope or a conservative status-based default.
func (e *APIError) EffectiveScope() ErrorScope {
	if e == nil {
		return ErrorScopeProvider
	}
	if e.Scope != "" {
		return e.Scope
	}
	switch e.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return ErrorScopeTarget
	case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return ErrorScopeRequest
	case http.StatusMethodNotAllowed, http.StatusConflict, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusTooEarly, http.StatusPreconditionRequired,
		http.StatusRequestHeaderFieldsTooLarge:
		return ErrorScopeRequest
	default:
		return ErrorScopeProvider
	}
}

// isRetryableByStatus is the backwards-compatible HTTP status policy.
func (e *APIError) isRetryableByStatus() bool {
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusGone,
		http.StatusMethodNotAllowed, http.StatusConflict, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusRequestHeaderFieldsTooLarge,
		http.StatusPreconditionRequired, http.StatusTooEarly,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return false
	default:
		return true
	}
}

// IsRetryable reports whether the provider or transport should be retried.
func (e *APIError) IsRetryable() bool {
	if e == nil {
		return false
	}
	if e.retryableSet {
		return e.Retryable
	}
	if e.Retryable {
		return true
	}
	return e.isRetryableByStatus()
}

func (e *APIError) Error() string {
	if e == nil {
		return "<nil provider error>"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Provider, e.Message)
}

func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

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
		if apiErr.EffectiveScope() == ErrorScopeProvider {
			return true
		}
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
