package provider

import (
	"context"
	"fmt"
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

// APIError captures an upstream HTTP/API failure with status metadata for cooldown decisions.
type APIError struct {
	Provider   string
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *APIError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Provider, e.Message)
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
