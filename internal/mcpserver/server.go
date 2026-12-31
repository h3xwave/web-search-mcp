package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/reader"
	"github.com/h3xwave/web-search-mcp/internal/router"
	"github.com/h3xwave/web-search-mcp/internal/stats"
)

type requestIDContextKey struct{}

var requestSequence atomic.Uint64

func requestID(ctx context.Context) (context.Context, string) {
	if id, ok := ctx.Value(requestIDContextKey{}).(string); ok && id != "" {
		return ctx, id
	}
	id := fmt.Sprintf("req-%d", requestSequence.Add(1))
	return context.WithValue(ctx, requestIDContextKey{}, id), id
}

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		ctx := r.Context()
		if id == "" {
			ctx, id = requestID(ctx)
		} else {
			ctx = context.WithValue(ctx, requestIDContextKey{}, id)
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

const ServerName = "web-search-mcp"

// ServerVersion is set from the release tag via -ldflags and remains the development fallback.
var ServerVersion = "0.2.0"

// Server wraps the official MCP Go SDK server and exposes both stdio and Streamable HTTP transports.
type Server struct {
	cfg    *config.Config
	router *router.Router
	mcpSrv *mcp.Server
}

type webSearchInput struct {
	Query             string   `json:"query" jsonschema:"What to search for on the web (supports bilingual site:/-site: and recency hints)"`
	Count             int      `json:"count,omitempty" jsonschema:"Number of results to return (1-20, default from config)"`
	Provider          string   `json:"provider,omitempty" jsonschema:"Optional provider override: auto, keenable, tavily, doubao, firecrawl, zhihu (Zhihu site Q&A/articles only), zhihu_global (Chinese web-wide search via Zhihu index; includes external Chinese media/blogs/GitHub, not limited to zhihu.com), yuanbao, jina, exa, you, searxng, duck, or grok (optional on-demand Grok/X real-time search)"`
	Strategy          string   `json:"strategy,omitempty" jsonschema:"Optional retrieval strategy override: single, hedged, fused (multi-provider RRF), or auto"`
	AllowedDomains    []string `json:"allowed_domains,omitempty" jsonschema:"Only return results from these domains, e.g. [\"docs.python.org\"]"`
	BlockedDomains    []string `json:"blocked_domains,omitempty" jsonschema:"Exclude results from these domains"`
	RecencyDays       int      `json:"recency_days,omitempty" jsonschema:"Only return pages published within the last N days"`
	TimeRange         string   `json:"time_range,omitempty" jsonschema:"Optional relative time range: day, week, month, or year"`
	SearchDepth       string   `json:"search_depth,omitempty" jsonschema:"Optional Tavily depth override: auto, basic, fast, ultra-fast, or advanced"`
	Mode              string   `json:"mode,omitempty" jsonschema:"Optional Keenable mode override: pro or realtime"`
	NoCache           bool     `json:"no_cache,omitempty" jsonschema:"Bypass the short-TTL search result cache and fetch live results"`
	Explain           bool     `json:"explain,omitempty" jsonschema:"Include routing decision, parsed query hints, and per-provider attempt timings"`
	SearchContextSize string   `json:"search_context_size,omitempty" jsonschema:"Local output context budget: low, medium, or high (default medium, about 1500 runes)"`
}

type imageSearchInput struct {
	Query      string `json:"query" jsonschema:"Image search query"`
	Count      int    `json:"count,omitempty" jsonschema:"Number of image results (1-20, default 10; Doubao caps at 5)"`
	Provider   string `json:"provider,omitempty" jsonschema:"Optional provider override: auto, tavily, firecrawl, doubao, searxng, or duck (defaults to routing.image_search_order or active web_search routing)"`
	Region     string `json:"region,omitempty" jsonschema:"Optional region/language hint (e.g. us-en for DuckDuckGo, zh-CN for SearXNG)"`
	SafeSearch string `json:"safe_search,omitempty" jsonschema:"off, moderate, or strict"`
	NoCache    bool   `json:"no_cache,omitempty" jsonschema:"Bypass the short-TTL image search cache and fetch live results"`
	Explain    bool   `json:"explain,omitempty" jsonschema:"Include routing policy, candidate order, and per-provider attempt timings in the response"`
}

type webFetchInput struct {
	URL          string   `json:"url,omitempty" jsonschema:"Single public http or https URL to fetch (provide url or urls)"`
	URLs         []string `json:"urls,omitempty" jsonschema:"Batch of public http or https URLs to fetch concurrently (max 5; provide url or urls; offset is only for single-URL mode)"`
	MaxChars     int      `json:"max_chars,omitempty" jsonschema:"Maximum characters to return per call (default 15000, max 100000; in batch mode this is the total budget distributed across succeeded pages)"`
	Offset       int      `json:"offset,omitempty" jsonschema:"Character offset to continue reading a previously truncated page (single-URL mode only)"`
	Provider     string   `json:"provider,omitempty" jsonschema:"Optional provider override: auto, specialist (built-in keyless GitHub/StackExchange/arXiv/Wikipedia), keenable, tavily, firecrawl, jina, or local"`
	Prompt       string   `json:"prompt,omitempty" jsonschema:"Optional extraction prompt (Keenable prompt extraction or Tavily focused chunk reranking)"`
	ExtractDepth string   `json:"extract_depth,omitempty" jsonschema:"Optional Tavily extract depth: basic or advanced"`
	MaxAgeHours  *float64 `json:"max_age_hours,omitempty" jsonschema:"Optional Keenable cache age in hours (0 forces live read; -1 index only; 0..720)"`
	Explain      bool     `json:"explain,omitempty" jsonschema:"Include routing policy, candidate order, and per-provider attempt timings and errors"`
}

type webReadInput struct {
	URL         string   `json:"url" jsonschema:"Public http or https URL to inspect"`
	Focus       string   `json:"focus,omitempty" jsonschema:"Question or topic used to BM25-rank the most relevant sections"`
	Section     string   `json:"section,omitempty" jsonschema:"Specific section ID from an earlier outline (e.g. s2) to read in full"`
	ContentID   string   `json:"content_id,omitempty" jsonschema:"8-char content_id returned by an earlier outline call to detect live page changes"`
	MaxChars    int      `json:"max_chars,omitempty" jsonschema:"Character budget for returned passages (default 6000)"`
	Provider    string   `json:"provider,omitempty" jsonschema:"Optional provider override: auto, specialist, keenable, tavily, firecrawl, jina, or local"`
	MaxAgeHours *float64 `json:"max_age_hours,omitempty" jsonschema:"Optional Keenable cache age in hours (0 forces live read)"`
}

type providersStatusInput struct {
	RefreshQuota bool   `json:"refresh_quota,omitempty" jsonschema:"When true, live-sync Tavily GET /usage, Keenable GET /v1/billing, and Zhihu GET /api/v1/quota before returning status"`
	Provider     string `json:"provider,omitempty" jsonschema:"Optional provider name to inspect in full detail (e.g. keenable, tavily, jina, doubao, yuanbao, zhihu)"`
	Verbose      bool   `json:"verbose,omitempty" jsonschema:"Include full per-key arrays even for large pools (>5 keys) and zero-traffic stats (default false for compact output)"`
}

const (
	maxWebReadOutlineSections  = 200
	maxWebReadOutlineChars     = 12000
	defaultSearchMaxTotalChars = 32000
	untrustedPageStart         = "<<<UNTRUSTED_PAGE_CONTENT>>>"
	untrustedPageEnd           = "<<<END_UNTRUSTED_PAGE_CONTENT>>>"
)

var untrustedFencePattern = regexp.MustCompile(`(?i)<<<\s*(?:END_)?UNTRUSTED_PAGE_CONTENT\s*>>>`)

func fenceUntrustedPageContent(text string) string {
	sanitized := untrustedFencePattern.ReplaceAllString(text, "[redacted-fence]")
	return untrustedPageStart + "\n" + sanitized + "\n" + untrustedPageEnd
}

func sanitizeUntrustedHeaderField(text string) string {
	s := untrustedFencePattern.ReplaceAllString(text, "[redacted-fence]")
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func validateWebSearchInput(in webSearchInput, cfg *config.Config) error {
	if in.Count < 0 || in.Count > 20 {
		return fmt.Errorf("count must be 0 (default) or between 1 and 20")
	}
	if in.RecencyDays < 0 {
		return fmt.Errorf("recency_days must be non-negative")
	}
	for _, item := range []struct {
		field, value string
		allowed      []string
	}{
		{"strategy", in.Strategy, []string{"single", "hedged", "fused", "auto"}},
		{"time_range", in.TimeRange, []string{"day", "week", "month", "year", "d", "w", "m", "y"}},
		{"search_depth", in.SearchDepth, []string{"auto", "basic", "fast", "ultra-fast", "advanced"}},
		{"mode", in.Mode, []string{"pro", "realtime"}},
		{"search_context_size", in.SearchContextSize, []string{"low", "medium", "high"}},
	} {
		if !oneOf(item.value, item.allowed...) {
			return fmt.Errorf("invalid %s %q (want %s)", item.field, item.value, strings.Join(item.allowed, ", "))
		}
	}
	if cfg == nil {
		return fmt.Errorf("server configuration is unavailable")
	}
	return nil
}

func validateImageSearchInput(in imageSearchInput) error {
	if in.Count < 0 || in.Count > 20 {
		return fmt.Errorf("count must be 0 (default) or between 1 and 20")
	}
	if !oneOf(in.SafeSearch, "off", "moderate", "strict") {
		return fmt.Errorf("invalid safe_search %q (want off, moderate, or strict)", in.SafeSearch)
	}
	return nil
}

func validateWebFetchInput(in webFetchInput, cfg *config.Config) error {
	if in.MaxChars < 0 || (cfg != nil && cfg.Fetch.MaxCharsLimit > 0 && in.MaxChars > cfg.Fetch.MaxCharsLimit) {
		return fmt.Errorf("max_chars must be between 1 and the configured limit when provided")
	}
	if in.Offset < 0 {
		return fmt.Errorf("offset must be non-negative")
	}
	if !oneOf(in.ExtractDepth, "basic", "advanced") {
		return fmt.Errorf("extract_depth must be basic or advanced")
	}
	if !validMaxAge(in.MaxAgeHours) {
		return fmt.Errorf("max_age_hours must be -1 or between 0 and 720")
	}
	return nil
}

func validateWebReadInput(in webReadInput, cfg *config.Config) error {
	if strings.TrimSpace(in.URL) == "" {
		return fmt.Errorf("url is required")
	}
	if in.MaxChars < 0 || (cfg != nil && cfg.Fetch.MaxCharsLimit > 0 && in.MaxChars > cfg.Fetch.MaxCharsLimit) {
		return fmt.Errorf("max_chars must be between 1 and the configured limit when provided")
	}
	if !validMaxAge(in.MaxAgeHours) {
		return fmt.Errorf("max_age_hours must be -1 or between 0 and 720")
	}
	if utf8.RuneCountInString(in.Focus) > 2000 {
		return fmt.Errorf("focus exceeds the 2000-character limit")
	}
	return nil
}

func validMaxAge(value *float64) bool {
	if value == nil {
		return true
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) {
		return false
	}
	return *value == -1 || (*value >= 0 && *value <= 720)
}

func oneOf(value string, allowed ...string) bool {
	if strings.TrimSpace(value) == "" {
		return true
	}
	for _, candidate := range allowed {
		if strings.EqualFold(strings.TrimSpace(value), candidate) {
			return true
		}
	}
	return false
}

// New creates a configured MCP server with all search/fetch/read tools registered.
func New(cfg *config.Config, r *router.Router) *Server {
	s := &Server{
		cfg:    cfg,
		router: r,
		mcpSrv: mcp.NewServer(&mcp.Implementation{
			Name:    ServerName,
			Version: ServerVersion,
		}, nil),
	}

	falseVal := false
	trueVal := true
	readOnlyOpen := &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: &falseVal,
		IdempotentHint:  true,
		OpenWorldHint:   &trueVal,
	}
	readOnlyLocal := &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: &falseVal,
		IdempotentHint:  true,
		OpenWorldHint:   &falseVal,
	}

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "web_search",
		Description: "Search the web with bilingual (CN/EN) intent-aware adaptive routing (optional decision model), smart quota-aware multi-key pooling, single/hedged/fused (RRF) strategies, and singleflight coalescing. Leave provider empty/auto for automatic routing, or pick explicitly (e.g. zhihu for Zhihu community reviews/opinions, zhihu_global for Chinese web-wide search including external Chinese media/blogs/GitHub, yuanbao/doubao for Chinese web, keenable/tavily/exa for English/global docs & research, or grok for optional Grok/X real-time search).",
		Annotations: readOnlyOpen,
	}, s.handleWebSearch)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "image_search",
		Description: "Search images with policy-based adaptive routing (Tavily / Firecrawl / Doubao / SearXNG / DuckDuckGo), short-TTL caching, singleflight coalescing, and automatic failover. Uses routing.image_search_order when set or derives order from routing.search_order.",
		Annotations: readOnlyOpen,
	}, s.handleImageSearch)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "web_fetch",
		Description: "Fetch and extract one URL (url) or up to 5 URLs concurrently (urls) as clean Markdown using built-in keyless specialists (GitHub issues/PRs/releases, StackExchange, arXiv, Wikipedia) followed by adaptive Keenable / Tavily / Firecrawl / Jina routing with automatic failover to local Readability. External page content is wrapped in untrusted content fences; supports offset pagination in single-URL mode and shared character-budget water-filling in batch mode, backed by an in-memory cache.",
		Annotations: readOnlyOpen,
	}, s.handleWebFetch)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "web_read",
		Description: "Read long web pages within a tight character budget using local BM25 section ranking (CN+EN). Pass focus to get top passages plus an outline (s0..sN) and content_id, then pass section + content_id to read any section in full.",
		Annotations: readOnlyOpen,
	}, s.handleWebRead)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "providers_status",
		Description: "Inspect routing policy, 24h rolling search/fetch P50/P90 latency & success rates, cache/singleflight stats, and redacted multi-key pool health & live quotas. Optional provider filter and verbose full output; default compact mode omits zero-traffic closed stats and folds large key pools.",
		Annotations: readOnlyLocal,
	}, s.handleProvidersStatus)

	return s
}

// MCPServer returns the underlying SDK server (useful for in-memory tests).
func (s *Server) MCPServer() *mcp.Server {
	return s.mcpSrv
}

// RunStdio serves MCP over stdin/stdout until ctx is canceled or EOF.
func (s *Server) RunStdio(ctx context.Context) error {
	return s.mcpSrv.Run(ctx, &mcp.StdioTransport{})
}

// NewHTTPHandler builds an http.Handler serving Streamable HTTP at cfg.Server.Path and /healthz.
func (s *Server) NewHTTPHandler() http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return s.mcpSrv
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
	})

	mux := http.NewServeMux()
	mux.Handle(s.cfg.Server.Path, s.withBearerAuth(mcpHandler))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"name":    ServerName,
			"version": ServerVersion,
			"path":    s.cfg.Server.Path,
		}); err != nil {
			return
		}
	})
	return withRequestID(mux)
}

func (s *Server) withBearerAuth(next http.Handler) http.Handler {
	expected := strings.TrimSpace(s.cfg.Server.BearerToken)
	if expected == "" {
		return next
	}
	expectedBytes := []byte("Bearer " + expected)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		space := strings.IndexByte(auth, ' ')
		validScheme := space > 0 && strings.EqualFold(auth[:space], "Bearer") && strings.IndexByte(auth[space+1:], ' ') < 0 && auth[space+1:] != ""
		token := ""
		if validScheme {
			token = auth[space+1:]
		}
		got := []byte("Bearer " + token)
		if !validScheme || subtle.ConstantTimeCompare(got, expectedBytes) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="web-search-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleWebSearch(ctx context.Context, _ *mcp.CallToolRequest, in webSearchInput) (*mcp.CallToolResult, any, error) {
	if err := validateWebSearchInput(in, s.cfg); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	ctx, id := requestID(ctx)
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.Server.RequestTimeout)
	defer cancel()

	resp, err := s.router.Search(reqCtx, provider.SearchRequest{
		RequestID:      id,
		Query:          in.Query,
		Count:          in.Count,
		Provider:       in.Provider,
		Strategy:       in.Strategy,
		AllowedDomains: in.AllowedDomains,
		BlockedDomains: in.BlockedDomains,
		RecencyDays:    in.RecencyDays,
		TimeRange:      in.TimeRange,
		SearchDepth:    in.SearchDepth,
		Mode:           in.Mode,
		NoCache:        in.NoCache,
		Explain:        in.Explain,
		ContextSize:    in.SearchContextSize,
	})
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}

	return textResult(formatSearchResponseWithBudget(resp, in.Explain, s.cfg.Routing.SearchMaxTotalChars)), nil, nil
}

func (s *Server) handleImageSearch(ctx context.Context, _ *mcp.CallToolRequest, in imageSearchInput) (*mcp.CallToolResult, any, error) {
	if err := validateImageSearchInput(in); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	ctx, id := requestID(ctx)
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.Server.RequestTimeout)
	defer cancel()

	resp, err := s.router.ImageSearch(reqCtx, provider.ImageSearchRequest{
		RequestID:  id,
		Query:      in.Query,
		Count:      in.Count,
		Provider:   in.Provider,
		Region:     in.Region,
		SafeSearch: in.SafeSearch,
		NoCache:    in.NoCache,
		Explain:    in.Explain,
	})
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}
	if !in.Explain {
		resp.Trace = nil
	}
	raw, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}
	return textResult(string(raw)), nil, nil
}

func (s *Server) handleWebFetch(ctx context.Context, _ *mcp.CallToolRequest, in webFetchInput) (*mcp.CallToolResult, any, error) {
	if err := validateWebFetchInput(in, s.cfg); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	ctx, id := requestID(ctx)
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.Server.RequestTimeout)
	defer cancel()

	if strings.TrimSpace(in.URL) != "" && len(in.URLs) > 0 {
		return errorResult("provide either url or urls, not both"), nil, nil
	}
	urls := normalizeFetchURLs(in.URL, in.URLs)
	if len(urls) == 0 {
		return errorResult("url or urls is required"), nil, nil
	}
	if len(urls) > router.MaxBatchFetchURLs {
		return errorResult(fmt.Sprintf("too many URLs: batch web_fetch accepts at most %d unique URLs (got %d)", router.MaxBatchFetchURLs, len(urls))), nil, nil
	}

	maxChars := in.MaxChars
	if maxChars <= 0 {
		maxChars = s.cfg.Fetch.DefaultMaxChars
	}
	if s.cfg.Fetch.MaxCharsLimit > 0 && maxChars > s.cfg.Fetch.MaxCharsLimit {
		maxChars = s.cfg.Fetch.MaxCharsLimit
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}

	if len(urls) == 1 {
		resp, err := s.router.Fetch(reqCtx, provider.FetchRequest{
			RequestID:    id,
			URL:          urls[0],
			Provider:     in.Provider,
			Prompt:       in.Prompt,
			ExtractDepth: in.ExtractDepth,
			MaxAgeHours:  in.MaxAgeHours,
			MaxChars:     s.cfg.Fetch.MaxCharsLimit,
		})
		if err != nil {
			return errorResult(formatFetchError(err, in.Explain)), nil, nil
		}
		return textResult(formatFetchResponse(resp, offset, maxChars, in.Explain)), nil, nil
	}

	if offset > 0 {
		return errorResult("offset is only supported for single-URL web_fetch; call web_fetch with a single url or web_read for follow-up reading"), nil, nil
	}

	reqs := make([]provider.FetchRequest, len(urls))
	for i, u := range urls {
		reqs[i] = provider.FetchRequest{
			RequestID:    fmt.Sprintf("%s#%d", id, i+1),
			URL:          u,
			Provider:     in.Provider,
			Prompt:       in.Prompt,
			ExtractDepth: in.ExtractDepth,
			MaxAgeHours:  in.MaxAgeHours,
			MaxChars:     s.cfg.Fetch.MaxCharsLimit,
		}
	}

	items, err := s.router.FetchBatch(reqCtx, reqs)
	if err != nil {
		if len(items) > 0 {
			return errorResult(formatBatchFetchErrors(items, in.Explain)), nil, nil
		}
		return errorResult(formatFetchError(err, in.Explain)), nil, nil
	}

	return textResult(formatBatchFetchResponse(items, maxChars, in.Explain)), nil, nil
}

func (s *Server) handleWebRead(ctx context.Context, _ *mcp.CallToolRequest, in webReadInput) (*mcp.CallToolResult, any, error) {
	if err := validateWebReadInput(in, s.cfg); err != nil {
		return errorResult(err.Error()), nil, nil
	}
	ctx, id := requestID(ctx)
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.Server.RequestTimeout)
	defer cancel()

	resp, err := s.router.Fetch(reqCtx, provider.FetchRequest{
		RequestID:   id,
		URL:         in.URL,
		Provider:    in.Provider,
		MaxAgeHours: in.MaxAgeHours,
		MaxChars:    s.cfg.Fetch.MaxCharsLimit,
	})
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}

	doc := reader.Parse(resp.Content)
	maxChars := in.MaxChars
	if maxChars <= 0 {
		maxChars = 6000
	}
	if maxChars > s.cfg.Fetch.MaxCharsLimit {
		maxChars = s.cfg.Fetch.MaxCharsLimit
	}

	if secID := strings.TrimSpace(in.Section); secID != "" {
		sec, _, err := doc.GetSection(secID, strings.TrimSpace(in.ContentID))
		if err != nil {
			return errorResult(err.Error()), nil, nil
		}
		var b strings.Builder
		writePageHeader(&b, resp)
		fmt.Fprintf(&b, "Content-ID: %s | Section: %s (%s, %d chars)\n\n", doc.ContentID, sec.ID, sanitizeUntrustedHeaderField(sec.Heading), sec.Chars)
		b.WriteString(fenceUntrustedPageContent(sec.Text))
		if sec.Chars > maxChars {
			fmt.Fprintf(&b, "\n\n[Tip: section truncated at %d characters; call web_read with a larger max_chars or section=%q again]", maxChars, sec.ID)
		}
		return textResult(truncateWebReadOutput(b.String(), maxChars)), nil, nil
	}

	selectionBudget := maxChars
	if maxChars > 0 {
		selectionBudget = maxChars - maxChars/4
		if selectionBudget < 1 {
			selectionBudget = maxChars
		}
	}
	res := doc.SelectByFocus(in.Focus, selectionBudget)
	var b strings.Builder
	writePageHeader(&b, resp)
	fmt.Fprintf(&b, "Content-ID: %s | Total: %d chars | Sections: %d\n\n", res.ContentID, res.TotalChars, len(res.Outline))

	var body strings.Builder
	body.WriteString("## Outline\n")
	outlines := 0
	outlineChars := 0
	for _, sec := range res.Outline {
		if outlines >= maxWebReadOutlineSections {
			break
		}
		line := fmt.Sprintf("- `%s` %s (%d chars)\n", sec.ID, sec.Heading, sec.Chars)
		lineChars := len([]rune(line))
		outlineBudget := maxWebReadOutlineChars
		if maxChars > 0 && maxChars/4 < outlineBudget {
			outlineBudget = maxChars / 4
		}
		if outlineChars+lineChars > outlineBudget {
			break
		}
		body.WriteString(line)
		outlines++
		outlineChars += lineChars
	}
	if outlines < len(res.Outline) {
		fmt.Fprintf(&body, "- ... (%d more sections omitted)\n", len(res.Outline)-outlines)
	}
	body.WriteString("\n## Selected Passages\n\n")
	for i, sec := range res.Selected {
		if i > 0 {
			body.WriteString("\n\n---\n\n")
		}
		fmt.Fprintf(&body, "### [%s] %s\n\n%s", sec.ID, sec.Heading, sec.Text)
	}
	b.WriteString(fenceUntrustedPageContent(body.String()))
	if !res.ReturnedAll {
		fmt.Fprintf(&b, "\n\n[Tip: call web_read with url=%q, provider=%q, section=\"sN\", content_id=%q to read any section in full]", sanitizeUntrustedHeaderField(in.URL), resp.Provider, res.ContentID)
	}
	return textResult(truncateWebReadOutput(b.String(), maxChars)), nil, nil
}

func truncateWebReadOutput(text string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	start := strings.Index(text, untrustedPageStart)
	end := strings.LastIndex(text, untrustedPageEnd)
	if start >= 0 && end > start {
		prefixEnd := start + len(untrustedPageStart)
		suffixStart := end
		prefix := text[:prefixEnd]
		suffix := text[suffixStart:]
		fixed := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(suffix)
		available := maxChars - fixed
		if available <= 0 {
			minimalFence := untrustedPageStart + "\n" + untrustedPageEnd
			if utf8.RuneCountInString(minimalFence) <= maxChars {
				return minimalFence
			}
			notice := []rune("web_read max_chars is too small to include the safety fence")
			if len(notice) > maxChars {
				notice = notice[:maxChars]
			}
			return string(notice)
		}
		body := text[prefixEnd:suffixStart]
		bodyRunes := []rune(body)
		if len(bodyRunes) > available {
			body = string(bodyRunes[:available])
		}
		return prefix + body + suffix
	}
	return string(runes[:maxChars])
}

func (s *Server) handleProvidersStatus(ctx context.Context, _ *mcp.CallToolRequest, in providersStatusInput) (*mcp.CallToolResult, any, error) {
	// Validate a provider filter before refreshing quotas. A typo must not trigger
	// up to 15 seconds of upstream calls or mutate persisted quota state.
	target := strings.TrimSpace(in.Provider)
	if target != "" {
		status := s.router.Status()
		found := false
		for _, p := range status.Providers {
			if strings.EqualFold(p.Name, target) {
				found = true
				break
			}
		}
		if !found {
			return errorResult(fmt.Sprintf("unknown provider %q", in.Provider)), nil, nil
		}
	}
	var syncErrs map[string]string
	if in.RefreshQuota {
		syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		syncErrs = s.router.RefreshQuotas(syncCtx)
		cancel()
	}
	status := s.router.Status()
	if len(syncErrs) > 0 {
		status.SyncErrors = syncErrs
	}
	status = compactStatusReport(status, in.Provider, in.Verbose)
	raw, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}
	return textResult(string(raw)), nil, nil
}

const (
	compactKeyPoolThreshold   = 5
	compactHealthyKeySample   = 2
	compactUnhealthyKeySample = 10
)

func compactStatusReport(st router.StatusReport, filterProvider string, verbose bool) router.StatusReport {
	target := strings.ToLower(strings.TrimSpace(filterProvider))
	if target != "" {
		matched := make([]provider.ProviderStatus, 0)
		for _, p := range st.Providers {
			if strings.EqualFold(p.Name, target) {
				matched = append(matched, p)
			}
		}
		st.Providers = matched
		st.SearchStats24h = filterStatsMap(st.SearchStats24h, target, true)
		st.ImageStats24h = filterStatsMap(st.ImageStats24h, target, true)
		st.FetchStats24h = filterStatsMap(st.FetchStats24h, target, true)
		if len(st.SyncErrors) > 0 {
			filtered := make(map[string]string, 1)
			for name, msg := range st.SyncErrors {
				if strings.EqualFold(name, target) {
					filtered[name] = msg
				}
			}
			if len(filtered) == 0 {
				st.SyncErrors = nil
			} else {
				st.SyncErrors = filtered
			}
		}
		return st
	}
	if verbose {
		return st
	}

	st.SearchStats24h = filterStatsMap(st.SearchStats24h, "", false)
	st.ImageStats24h = filterStatsMap(st.ImageStats24h, "", false)
	st.FetchStats24h = filterStatsMap(st.FetchStats24h, "", false)

	compactProvs := make([]provider.ProviderStatus, 0, len(st.Providers))
	for _, p := range st.Providers {
		if !p.Enabled && !p.Configured {
			p.Keys = nil
			compactProvs = append(compactProvs, p)
			continue
		}
		if len(p.Keys) > compactKeyPoolThreshold {
			var kept []keypool.KeyStatus
			healthyShown := 0
			unhealthyShown := 0
			omittedHealthy := 0
			omittedUnhealthy := 0
			for _, k := range p.Keys {
				if k.State != "healthy" {
					if unhealthyShown < compactUnhealthyKeySample {
						kept = append(kept, k)
						unhealthyShown++
					} else {
						omittedUnhealthy++
					}
					continue
				}
				if healthyShown < compactHealthyKeySample {
					kept = append(kept, k)
					healthyShown++
				} else {
					omittedHealthy++
				}
			}
			p.Keys = kept
			p.OmittedHealthyKeys = omittedHealthy
			p.OmittedUnhealthyKeys = omittedUnhealthy
		}
		compactProvs = append(compactProvs, p)
	}
	st.Providers = compactProvs
	return st
}

func filterStatsMap(in map[string]stats.Summary, target string, keepEmpty bool) map[string]stats.Summary {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]stats.Summary, len(in))
	for name, s := range in {
		if target != "" && !strings.EqualFold(name, target) {
			continue
		}
		if !keepEmpty && s.Successes == 0 && s.Failures == 0 && s.ConsecutiveFailures == 0 && (s.CircuitState == "" || s.CircuitState == "closed") {
			continue
		}
		out[name] = s
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatSearchResponse(resp *provider.SearchResponse, explain bool) string {
	return formatSearchResponseWithBudget(resp, explain, defaultSearchMaxTotalChars)
}

func formatSearchResponseWithBudget(resp *provider.SearchResponse, explain bool, maxTotalChars int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Provider: %s", resp.Provider)
	if resp.KeyHint != "" {
		fmt.Fprintf(&b, " (%s)", resp.KeyHint)
	}
	flags := ""
	if resp.Cached {
		flags += ", cached"
	}
	if resp.Trace != nil && resp.Trace.Coalesced {
		flags += ", coalesced"
	}
	fmt.Fprintf(&b, " | %d results | %dms%s\n\n", len(resp.Results), resp.Elapsed.Milliseconds(), flags)

	traceBlock := ""
	traceRunes := 0
	if explain && resp.Trace != nil {
		if rawTrace, err := json.Marshal(resp.Trace); err == nil {
			traceBlock = "\n\nRouting-Trace: " + string(rawTrace)
			traceRunes = utf8.RuneCountInString(traceBlock)
		}
	}

	bodyBudget := maxTotalChars
	if maxTotalChars > 0 && traceRunes > 0 {
		if traceRunes < maxTotalChars-100 {
			bodyBudget = maxTotalChars - traceRunes
		} else {
			// Budget is too small to preserve Routing-Trace intact without slicing JSON.
			traceBlock = ""
			traceRunes = 0
		}
	}

	if len(resp.Results) == 0 {
		b.WriteString("No results found.")
	} else {
		usedRunes := utf8.RuneCountInString(b.String())
		headers := make([]string, len(resp.Results))
		entries := make([]string, len(resp.Results))
		entryRunes := make([]int, len(resp.Results))
		totalEntriesRunes := 0
		for i, r := range resp.Results {
			headers[i] = formatSearchResultHeader(i+1, r)
			fullBlock := headers[i]
			if r.Snippet != "" {
				fullBlock += r.Snippet + "\n"
			}
			entries[i] = fullBlock
			entryRunes[i] = utf8.RuneCountInString(fullBlock)
			totalEntriesRunes += entryRunes[i]
			if i > 0 {
				totalEntriesRunes++ // blank separator line
			}
		}

		if maxTotalChars <= 0 || usedRunes+totalEntriesRunes <= bodyBudget {
			for i, fullBlock := range entries {
				if i > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(fullBlock)
			}
		} else {
			omitted := 0
			formatNotice := func(n int) string {
				return fmt.Sprintf("\n[Output truncated: %d more result(s) omitted to fit %d-char response budget; refine query or lower count/search_context_size]", n, maxTotalChars)
			}
			for i, r := range resp.Results {
				sep := ""
				sepRunes := 0
				if i > 0 {
					sep = "\n"
					sepRunes = 1
				}
				tailReserve := 0
				if i+1 < len(resp.Results) {
					tailReserve = utf8.RuneCountInString(formatNotice(len(resp.Results) - (i + 1)))
				}
				if usedRunes+sepRunes+entryRunes[i]+tailReserve > bodyBudget {
					headerBlock := headers[i]
					headerRunes := utf8.RuneCountInString(headerBlock)
					if i == 0 {
						omitted = len(resp.Results) - 1
						remaining := bodyBudget - usedRunes - tailReserve
						b.WriteString(headerBlock)
						usedRunes += headerRunes
						if r.Snippet != "" {
							snipBudget := remaining - headerRunes - 1
							if snipBudget > 16 {
								trimmed := truncateRunesEllipsis(r.Snippet, snipBudget)
								b.WriteString(trimmed)
								b.WriteByte('\n')
								usedRunes += utf8.RuneCountInString(trimmed) + 1
							}
						}
						break
					}
					remWithThis := bodyBudget - usedRunes - sepRunes - tailReserve
					if r.Snippet != "" && remWithThis-headerRunes >= 80 {
						trimmed := truncateRunesEllipsis(r.Snippet, remWithThis-headerRunes-1)
						b.WriteString(sep)
						b.WriteString(headerBlock)
						b.WriteString(trimmed)
						b.WriteByte('\n')
						omitted = len(resp.Results) - (i + 1)
						break
					}
					omitted = len(resp.Results) - i
					break
				}
				b.WriteString(sep)
				b.WriteString(entries[i])
				usedRunes += sepRunes + entryRunes[i]
			}
			if omitted > 0 {
				b.WriteString(formatNotice(omitted))
			}
		}
	}

	out := strings.TrimRight(b.String(), "\n")
	if maxTotalChars > 0 {
		if traceBlock != "" {
			if utf8.RuneCountInString(out)+traceRunes <= maxTotalChars {
				return out + traceBlock
			}
			// Clip only the body to bodyBudget so Routing-Trace JSON is never sliced in half.
			if bodyBudget > 0 {
				return truncateRunesEllipsis(out, bodyBudget) + traceBlock
			}
		}
		if utf8.RuneCountInString(out) > maxTotalChars {
			return truncateRunesEllipsis(out, maxTotalChars)
		}
		return out
	}
	if traceBlock != "" {
		out += traceBlock
	}
	return out
}

func formatSearchResultHeader(rank int, r provider.SearchResult) string {
	var b strings.Builder
	title := sanitizeUntrustedHeaderField(r.Title)
	url := sanitizeUntrustedHeaderField(r.URL)
	if title == "" {
		title = url
	}
	if url != "" {
		fmt.Fprintf(&b, "%d. %s — %s", rank, title, url)
	} else {
		fmt.Fprintf(&b, "%d. %s", rank, title)
	}
	if publishedAt := sanitizeUntrustedHeaderField(r.PublishedAt); publishedAt != "" {
		fmt.Fprintf(&b, " (%s)", publishedAt)
	}
	if len(r.Sources) > 1 {
		sources := make([]string, 0, len(r.Sources))
		for _, source := range r.Sources {
			sources = append(sources, sanitizeUntrustedHeaderField(source))
		}
		fmt.Fprintf(&b, " [%s]", strings.Join(sources, "+"))
	}
	b.WriteByte('\n')
	if meta := sanitizeUntrustedHeaderField(r.Meta); meta != "" {
		fmt.Fprintf(&b, "[%s]\n", meta)
	}
	return b.String()
}

// truncateRunesEllipsis returns a string of at most maxRunes runes (including
// the trailing ellipsis when truncated).
func truncateRunesEllipsis(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	if maxRunes == 1 {
		return "…"
	}
	keep := maxRunes - 1
	count := 0
	for i := range text {
		if count == keep {
			return strings.TrimSpace(text[:i]) + "…"
		}
		count++
	}
	return text
}

func formatFetchResponse(resp *provider.FetchResponse, offset, maxChars int, explain bool) string {
	runes := []rune(resp.Content)
	total := len(runes)

	var b strings.Builder
	writePageHeader(&b, resp)
	b.WriteByte('\n')

	if offset >= total {
		fmt.Fprintf(&b, "[Offset %d is at or beyond end of document (%d characters total)]", offset, total)
		if explain {
			appendRoutingTrace(&b, resp.Trace)
		}
		return b.String()
	}

	end := offset + maxChars
	if end > total {
		end = total
	}
	b.WriteString(fenceUntrustedPageContent(string(runes[offset:end])))

	if rem := total - end; rem > 0 {
		fmt.Fprintf(&b, "\n\n[%d more characters: call web_fetch with offset=%d to read on]", rem, end)
	}
	if explain {
		appendRoutingTrace(&b, resp.Trace)
	}
	return b.String()
}

func appendRoutingTrace(b *strings.Builder, trace *provider.RoutingTrace) {
	if trace == nil {
		return
	}
	if rawTrace, err := json.Marshal(trace); err == nil {
		b.WriteString("\n\nRouting-Trace: ")
		b.Write(rawTrace)
	}
}

func formatFetchError(err error, explain bool) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if !explain {
		return msg
	}
	var fetchErr *router.FetchError
	if errors.As(err, &fetchErr) && fetchErr.Trace != nil {
		var b strings.Builder
		b.WriteString(msg)
		appendRoutingTrace(&b, fetchErr.Trace)
		return b.String()
	}
	return msg
}

func normalizeFetchURLs(single string, batch []string) []string {
	seen := make(map[string]struct{}, len(batch)+1)
	out := make([]string, 0, len(batch)+1)
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	add(single)
	for _, u := range batch {
		add(u)
	}
	return out
}

// allocateBatchBudgets distributes totalBudget across succeeded pages via water-filling:
// short pages keep their full rune content and unused budget flows fairly to longer pages.
func allocateBatchBudgets(lengths []int, totalBudget int) []int {
	alloc := make([]int, len(lengths))
	if totalBudget <= 0 || len(lengths) == 0 {
		return alloc
	}

	remaining := totalBudget
	for remaining > 0 {
		active := 0
		for i, n := range lengths {
			if alloc[i] < n {
				active++
			}
		}
		if active == 0 {
			break
		}
		share := remaining / active
		if share == 0 {
			for i, n := range lengths {
				if remaining == 0 {
					break
				}
				if alloc[i] < n {
					alloc[i]++
					remaining--
				}
			}
			break
		}
		progressed := false
		for i, n := range lengths {
			need := n - alloc[i]
			if need <= 0 {
				continue
			}
			give := share
			if need < give {
				give = need
			}
			alloc[i] += give
			remaining -= give
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return alloc
}

func formatBatchFetchResponse(items []provider.BatchFetchItem, totalBudget int, explain bool) string {
	runeSlices := make([][]rune, len(items))
	lengths := make([]int, len(items))
	succeeded := 0
	for i, item := range items {
		if item.Err == nil && item.Response != nil {
			succeeded++
			runeSlices[i] = []rune(item.Response.Content)
			lengths[i] = len(runeSlices[i])
		}
	}
	budgets := allocateBatchBudgets(lengths, totalBudget)

	var b strings.Builder
	fmt.Fprintf(&b, "Batch Fetch: %d/%d succeeded | Budget: %d chars\n", succeeded, len(items), totalBudget)
	for i, item := range items {
		b.WriteString("\n---\n\n")
		if item.Err != nil || item.Response == nil {
			errMsg := "empty response"
			if item.Err != nil {
				errMsg = item.Err.Error()
			}
			fmt.Fprintf(&b, "### [%d/%d] %s (FAILED)\nError: %s", i+1, len(items), sanitizeUntrustedHeaderField(item.URL), errMsg)
			if explain {
				appendRoutingTrace(&b, item.Trace)
			}
			b.WriteByte('\n')
			continue
		}

		resp := item.Response
		total := lengths[i]
		limit := budgets[i]
		if limit > total {
			limit = total
		}
		fmt.Fprintf(&b, "### [%d/%d] %s\n", i+1, len(items), sanitizeUntrustedHeaderField(resp.URL))
		if resp.Title != "" {
			fmt.Fprintf(&b, "Title: %s\n", sanitizeUntrustedHeaderField(resp.Title))
		}
		cacheNote := ""
		if resp.Cached {
			cacheNote = ", cached"
		}
		sourceLabel := formatFetchSourceLabel(resp)
		if resp.KeyHint != "" {
			fmt.Fprintf(&b, "Source: %s (%s%s, %dms) | Returned: %d/%d chars\n\n", sourceLabel, resp.KeyHint, cacheNote, resp.Elapsed.Milliseconds(), limit, total)
		} else {
			fmt.Fprintf(&b, "Source: %s (%dms%s) | Returned: %d/%d chars\n\n", sourceLabel, resp.Elapsed.Milliseconds(), cacheNote, limit, total)
		}
		b.WriteString(fenceUntrustedPageContent(string(runeSlices[i][:limit])))
		if rem := total - limit; rem > 0 {
			fmt.Fprintf(&b, "\n\n[%d more characters cached: %s]", rem, batchContinuationHint(item, limit))
		}
		if explain {
			appendRoutingTrace(&b, resp.Trace)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func batchContinuationHint(item provider.BatchFetchItem, offset int) string {
	fetchArgs := []string{fmt.Sprintf("url=%q", item.URL)}
	readArgs := []string{fmt.Sprintf("url=%q", item.URL)}
	if item.Provider != "" {
		fetchArgs = append(fetchArgs, fmt.Sprintf("provider=%q", item.Provider))
		readArgs = append(readArgs, fmt.Sprintf("provider=%q", item.Provider))
	}
	if item.Prompt != "" {
		fetchArgs = append(fetchArgs, fmt.Sprintf("prompt=%q", item.Prompt))
	}
	if item.ExtractDepth != "" {
		fetchArgs = append(fetchArgs, fmt.Sprintf("extract_depth=%q", item.ExtractDepth))
	}
	if item.MaxAgeHours != nil {
		value := fmt.Sprintf("%g", *item.MaxAgeHours)
		fetchArgs = append(fetchArgs, "max_age_hours="+value)
		readArgs = append(readArgs, "max_age_hours="+value)
	}
	fetch := fmt.Sprintf("web_fetch(%s, offset=%d)", strings.Join(fetchArgs, ", "), offset)
	if item.Prompt == "" && item.ExtractDepth == "" {
		return fmt.Sprintf("call web_read(%s) or %s to read on", strings.Join(readArgs, ", "), fetch)
	}
	return fmt.Sprintf("call %s to read on", fetch)
}

func formatBatchFetchErrors(items []provider.BatchFetchItem, explain bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "all %d URLs failed to fetch:\n", len(items))
	for i, item := range items {
		errMsg := "empty response"
		if item.Err != nil {
			errMsg = item.Err.Error()
		}
		fmt.Fprintf(&b, "- [%d/%d] %s: %s", i+1, len(items), sanitizeUntrustedHeaderField(item.URL), errMsg)
		if explain {
			appendRoutingTrace(&b, item.Trace)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatFetchSourceLabel(resp *provider.FetchResponse) string {
	if resp.SourceType != "" {
		return fmt.Sprintf("%s [%s]", resp.Provider, resp.SourceType)
	}
	return resp.Provider
}

func writePageHeader(b *strings.Builder, resp *provider.FetchResponse) {
	fmt.Fprintf(b, "URL: %s\n", sanitizeUntrustedHeaderField(resp.URL))
	if resp.Title != "" {
		fmt.Fprintf(b, "Title: %s\n", sanitizeUntrustedHeaderField(resp.Title))
	}
	cacheNote := ""
	if resp.Cached {
		cacheNote = ", cached"
	}
	sourceLabel := formatFetchSourceLabel(resp)
	if resp.KeyHint != "" {
		fmt.Fprintf(b, "Source: %s (%s%s, %dms)\n", sourceLabel, resp.KeyHint, cacheNote, resp.Elapsed.Milliseconds())
	} else {
		fmt.Fprintf(b, "Source: %s (%dms%s)\n", sourceLabel, resp.Elapsed.Milliseconds(), cacheNote)
	}
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}

func errorResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: msg},
		},
	}
}

// ListenAndServeHTTP starts the Streamable HTTP server and shuts it down gracefully when ctx ends.
func (s *Server) ListenAndServeHTTP(ctx context.Context) error {
	// WriteTimeout is intentionally left unset because MCP Streamable HTTP serves
	// long-lived SSE streams; per-tool execution is bounded by RequestTimeout.
	httpSrv := &http.Server{
		Addr:              s.cfg.Server.Addr,
		Handler:           s.NewHTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			return fmt.Errorf("shutdown HTTP server: %w", err)
		}
		return nil
	}
}
