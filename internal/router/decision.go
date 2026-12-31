package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
)

const decisionMaxCacheEntries = 512
const fallbackDecisionCacheTTL = 30 * time.Second

// DecisionRouterStatus summarizes runtime metrics for the optional decision router (strictly redacted).
type DecisionRouterStatus struct {
	Enabled              bool   `json:"enabled"`
	Protocol             string `json:"protocol,omitempty"`
	Model                string `json:"model,omitempty"`
	BaseURL              string `json:"base_url,omitempty"`
	PrimaryCoolingDown   bool   `json:"primary_cooling_down,omitempty"`
	FallbackProtocol     string `json:"fallback_protocol,omitempty"`
	FallbackModel        string `json:"fallback_model,omitempty"`
	FallbackBaseURL      string `json:"fallback_base_url,omitempty"`
	FallbackModelCalls   int64  `json:"fallback_model_calls,omitempty"`
	FallbackModelApplied int64  `json:"fallback_model_applied,omitempty"`
	Calls                int64  `json:"calls"`
	Applied              int64  `json:"applied"`
	Fallbacks            int64  `json:"fallbacks"`
	CacheHits            int64  `json:"cache_hits"`
}

// DecisionResult holds a validated routing decision returned by an external decision model.
type DecisionResult struct {
	Provider       string
	Confidence     float64
	HasConfidence  bool
	Probabilities  map[string]float64
	Strategy       string // "", "single", or "fused"
	RewrittenQuery string
	TimeRange      string // "", "day", "week", "month", "year"
	Fresh          bool
	Model          string
}

type decisionCacheEntry struct {
	result            *DecisionResult
	protocol          string
	model             string
	fallback          string
	usedFallbackModel bool
	expiresAt         time.Time
}

type decisionEndpoint struct {
	protocol string
	baseURL  string
	apiKey   string
	model    string
	timeout  time.Duration
	client   *http.Client
}

// DecisionRouter invokes an optional primary System One (/v1/systemone) or OpenAI-compatible
// (/v1/chat/completions) decision model to rank healthy search providers, with optional
// cross-protocol fallback model (fast-fail failover + primary failure cooldown), bounded
// timeout, in-memory TTL caching, and silent fallback to local rules.
type DecisionRouter struct {
	cfg      config.DecisionRouterConfig
	primary  decisionEndpoint
	fallback *decisionEndpoint
	now      func() time.Time

	primaryMu            sync.Mutex
	primaryFailures      int
	primaryCooldown      time.Time
	primaryProbeInFlight bool

	cacheMu sync.Mutex
	cache   map[string]decisionCacheEntry

	calls                atomic.Int64
	applied              atomic.Int64
	fallbacks            atomic.Int64
	cacheHits            atomic.Int64
	fallbackModelCalls   atomic.Int64
	fallbackModelApplied atomic.Int64
}

var providerDescriptions = map[string]string{
	"keenable":     "Global and English web search, official software docs, APIs, error logs, GitHub, international/academic info.",
	"tavily":       "Deep English or global factual research, structured summaries, multi-source technical or business overviews.",
	"zhihu_global": "Chinese-language general web search, Chinese news, domestic products, Chinese tutorials, weather/local facts.",
	"zhihu":        "Zhihu Q&A community opinions, real user reviews, comparisons, practical experience, and Chinese tech/product discussions.",
	"yuanbao":      "Tencent Cloud Yuanbao Chinese web search with fresh Chinese news, domestic services, and Tencent/WeChat ecosystem coverage.",
	"doubao":       "Volcengine Doubao Custom web search with LLM-friendly summaries, strong Chinese and general web coverage, and site/blocklist filters.",
	"jina":         "General web search and clean Markdown extraction for JS-rendered or PDF pages (best when no domain/time filters are required).",
	"firecrawl":    "Web search and JavaScript-rendered page scraping with clean Markdown output and domain/recency filtering.",
	"exa":          "Neural semantic search for research papers, niche technical blogs, company profiles, and conceptual discovery.",
	"you":          "General web search with fresh news snippets and broad multilingual coverage.",
	"searxng":      "Self-hosted meta-search instance aggregating multiple upstream engines; privacy-friendly and coverage depends on instance settings.",
	"grok":         "Optional Grok real-time web and X/Twitter search for live social posts and breaking updates on x.com/twitter.com.",
}

func newDecisionRouter(cfg config.DecisionRouterConfig, proxyMode string, now func() time.Time) *DecisionRouter {
	if !cfg.Enabled {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 1500 * time.Millisecond
	}
	if cfg.PrimaryFailureThreshold <= 0 {
		cfg.PrimaryFailureThreshold = 3
	}
	if cfg.PrimaryCooldown <= 0 {
		cfg.PrimaryCooldown = 5 * time.Minute
	}
	primaryProtocol := normalizeRouterProtocol(cfg.Protocol, "systemone")
	primary := decisionEndpoint{
		protocol: primaryProtocol,
		baseURL:  strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		apiKey:   strings.TrimSpace(cfg.APIKey),
		model:    strings.TrimSpace(cfg.Model),
		timeout:  cfg.Timeout,
		client:   newDecisionHTTPClient(cfg.BaseURL, proxyMode, cfg.Timeout),
	}
	var fb *decisionEndpoint
	if cfg.Fallback.Configured() && strings.TrimSpace(cfg.Fallback.BaseURL) != "" && strings.TrimSpace(cfg.Fallback.Model) != "" {
		fbProtocol := normalizeRouterProtocol(cfg.Fallback.Protocol, "openai")
		fbTimeout := cfg.Fallback.Timeout
		if fbTimeout <= 0 {
			fbTimeout = cfg.Timeout
		}
		fbBase := strings.TrimRight(strings.TrimSpace(cfg.Fallback.BaseURL), "/")
		fb = &decisionEndpoint{
			protocol: fbProtocol,
			baseURL:  fbBase,
			apiKey:   strings.TrimSpace(cfg.Fallback.APIKey),
			model:    strings.TrimSpace(cfg.Fallback.Model),
			timeout:  fbTimeout,
			client:   newDecisionHTTPClient(fbBase, proxyMode, fbTimeout),
		}
	}
	return &DecisionRouter{
		cfg:      cfg,
		primary:  primary,
		fallback: fb,
		now:      now,
		cache:    make(map[string]decisionCacheEntry),
	}
}

func newDecisionHTTPClient(baseURL, proxyMode string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	// Bypass configured HTTP proxies when talking to a local loopback decision model (e.g. 127.0.0.1:3000).
	if isLoopbackURL(baseURL) {
		return &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   min(timeout, 3*time.Second),
					KeepAlive: 30 * time.Second,
				}).DialContext,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     60 * time.Second,
			},
		}
	}
	return netutil.NewAPIClient(proxyMode, timeout)
}

func normalizeRouterProtocol(raw, defaultProto string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return defaultProto
	case "typesafe":
		return "systemone"
	case "gemini_decisions", "gemini-decisions":
		return "gemini"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func isGoogleAIStudioURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "generativelanguage.googleapis.com")
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func redactDecisionStatusURL(raw string) string {
	redacted := netutil.RedactURL(raw)
	if redacted == "" {
		return ""
	}
	if isLoopbackURL(raw) {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Scheme != "" {
			return u.Scheme + "://loopback"
		}
		return "loopback"
	}
	return redacted
}

func (d *DecisionRouter) Status() *DecisionRouterStatus {
	if d == nil {
		return nil
	}
	st := &DecisionRouterStatus{
		Enabled:            d.cfg.Enabled,
		Protocol:           d.primary.protocol,
		Model:              d.primary.model,
		BaseURL:            redactDecisionStatusURL(d.primary.baseURL),
		PrimaryCoolingDown: d.isPrimaryCoolingDown(d.now()),
		Calls:              d.calls.Load(),
		Applied:            d.applied.Load(),
		Fallbacks:          d.fallbacks.Load(),
		CacheHits:          d.cacheHits.Load(),
	}
	if d.fallback != nil {
		st.FallbackProtocol = d.fallback.protocol
		st.FallbackModel = d.fallback.model
		st.FallbackBaseURL = redactDecisionStatusURL(d.fallback.baseURL)
		st.FallbackModelCalls = d.fallbackModelCalls.Load()
		st.FallbackModelApplied = d.fallbackModelApplied.Load()
	}
	return st
}

// MarkDecisionDiscarded adjusts decision application counters when a decision
// result was produced but the router ultimately restored the pre-decision request.
func (d *DecisionRouter) MarkDecisionDiscarded(usedFallbackModel bool) {
	if d == nil {
		return
	}
	for {
		cur := d.applied.Load()
		if cur <= 0 || d.applied.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	if usedFallbackModel {
		for {
			cur := d.fallbackModelApplied.Load()
			if cur <= 0 || d.fallbackModelApplied.CompareAndSwap(cur, cur-1) {
				break
			}
		}
	}
}

// MarkProviderSelectionDiscarded is kept for callers that only discard the
// provider choice; new rollback paths should use MarkDecisionDiscarded.
func (d *DecisionRouter) MarkProviderSelectionDiscarded() {
	d.MarkDecisionDiscarded(false)
}

func (d *DecisionRouter) isPrimaryCoolingDown(now time.Time) bool {
	d.primaryMu.Lock()
	defer d.primaryMu.Unlock()
	return !d.primaryCooldown.IsZero() && now.Before(d.primaryCooldown)
}

func (d *DecisionRouter) acquirePrimarySlot(now time.Time) (allowPrimary bool, isHalfOpenProbe bool) {
	d.primaryMu.Lock()
	defer d.primaryMu.Unlock()
	if d.primaryCooldown.IsZero() {
		return true, false
	}
	if now.Before(d.primaryCooldown) {
		return false, false
	}
	if d.primaryProbeInFlight {
		return false, false
	}
	d.primaryProbeInFlight = true
	return true, true
}

func (d *DecisionRouter) releasePrimaryProbe() {
	d.primaryMu.Lock()
	d.primaryProbeInFlight = false
	d.primaryMu.Unlock()
}

func (d *DecisionRouter) recordPrimarySuccess() {
	d.primaryMu.Lock()
	d.primaryFailures = 0
	d.primaryCooldown = time.Time{}
	d.primaryProbeInFlight = false
	d.primaryMu.Unlock()
}

func (d *DecisionRouter) recordPrimaryFailure(now time.Time) {
	d.primaryMu.Lock()
	d.primaryFailures++
	d.primaryProbeInFlight = false
	if d.primaryFailures >= d.cfg.PrimaryFailureThreshold {
		d.primaryCooldown = now.Add(d.cfg.PrimaryCooldown)
	}
	d.primaryMu.Unlock()
}

// Decide evaluates candidates for a query. It returns (nil, trace) whenever it bypasses
// or falls back to local rule routing, so callers never fail a search due to decision errors.
func (d *DecisionRouter) Decide(
	ctx context.Context,
	req provider.SearchRequest,
	hints query.Hints,
	candidates []string,
) (*DecisionResult, *provider.DecisionTrace) {
	if d == nil || !d.cfg.Enabled {
		return nil, nil
	}
	baseTrace := &provider.DecisionTrace{
		Protocol: d.primary.protocol,
		Model:    d.primary.model,
	}
	if len(candidates) < 2 {
		baseTrace.Fallback = "single_candidate"
		return nil, baseTrace
	}
	if len(req.AllowedDomains) > 0 {
		baseTrace.Fallback = "domain_pinned"
		return nil, baseTrace
	}

	sortedCands := append([]string(nil), candidates...)
	sort.Strings(sortedCands)
	allowStrategy := d.cfg.AllowStrategy && (req.Strategy == "" || strings.EqualFold(req.Strategy, "auto"))
	needFresh := req.RecencyDays <= 0 && strings.TrimSpace(req.TimeRange) == ""

	cacheKey := strings.Join([]string{
		d.primary.protocol,
		d.primary.model,
		strings.Join(sortedCands, ","),
		fmt.Sprintf("%t:%t", allowStrategy, needFresh),
		strings.ToLower(strings.TrimSpace(req.Query)),
	}, "|")

	if d.cfg.CacheTTL > 0 {
		if entry, ok := d.getCache(cacheKey); ok {
			d.cacheHits.Add(1)
			trace := d.buildTrace(entry.protocol, entry.model, entry.result, entry.fallback, 0, true, entry.usedFallbackModel, "")
			if entry.result != nil {
				d.applied.Add(1)
				return cloneDecisionResult(entry.result), trace
			}
			return nil, trace
		}
	}

	d.calls.Add(1)
	start := time.Now()

	// Cooldown / half-open single-probe guard: while primary is cooling down (or another
	// goroutine holds the single half-open probe lease), bypass primary and route straight
	// to the configured fallback model, or immediately to Tier 3 local 0ms rules if none.
	allowPrimary, isProbe := d.acquirePrimarySlot(d.now())
	if !allowPrimary {
		if d.fallback != nil {
			return d.runFallbackModel(ctx, cacheKey, req.Query, sortedCands, allowStrategy, needFresh, start, "primary_cooldown")
		}
		d.fallbacks.Add(1)
		baseTrace.Fallback = "primary_cooldown"
		return nil, baseTrace
	}
	probeSettled := false
	if isProbe {
		defer func() {
			if !probeSettled {
				d.releasePrimaryProbe()
			}
		}()
	}

	// Tier 1: primary decision model.
	primCtx, primCancel := context.WithTimeout(ctx, d.primary.timeout)
	res, err := d.callEndpoint(primCtx, d.primary, req.Query, sortedCands, allowStrategy, needFresh)
	primTimedOut := isTimeoutErr(err, primCtx)
	primCancel()
	elapsedMs := time.Since(start).Milliseconds()

	if err == nil {
		res, reason := d.validateDecision(res, sortedCands)
		if reason == "" {
			d.recordPrimarySuccess()
			probeSettled = true
			d.applied.Add(1)
			if d.cfg.CacheTTL > 0 {
				d.putCache(cacheKey, decisionCacheEntry{
					result:    cloneDecisionResult(res),
					protocol:  d.primary.protocol,
					model:     d.primary.model,
					expiresAt: d.now().Add(d.cfg.CacheTTL),
				})
			}
			return res, d.buildTrace(d.primary.protocol, d.primary.model, res, "", elapsedMs, false, false, "")
		}
		if reason == "low_confidence" {
			// Primary answered cleanly; low confidence is not an outage.
			d.recordPrimarySuccess()
			probeSettled = true
			d.fallbacks.Add(1)
			if d.cfg.CacheTTL > 0 {
				d.putCache(cacheKey, decisionCacheEntry{
					protocol:  d.primary.protocol,
					model:     d.primary.model,
					fallback:  "low_confidence",
					expiresAt: d.now().Add(d.cfg.CacheTTL),
				})
			}
			return nil, d.buildTrace(d.primary.protocol, d.primary.model, res, "low_confidence", elapsedMs, false, false, "")
		}
		// Malformed/out-of-bounds primary output: treat as primary failure.
		err = errors.New(reason)
	}

	// A caller cancellation or outer deadline is not a primary outage. Do not
	// mutate the shared cooldown state for unrelated future requests.
	if ctx.Err() != nil {
		baseTrace.ElapsedMs = elapsedMs
		baseTrace.Fallback = ctx.Err().Error()
		return nil, baseTrace
	}
	redactedErr := provider.RedactAttemptError(err)
	// Request-level 400/422 errors (e.g., safety filter or input rejection) are not
	// a global primary outage; drop directly to local rules without tripping cooldown.
	if isDecisionRequestError(err) {
		d.fallbacks.Add(1)
		baseTrace.ElapsedMs = elapsedMs
		baseTrace.Fallback = redactedErr
		return nil, baseTrace
	}
	d.recordPrimaryFailure(d.now())
	probeSettled = true

	// Tier 2 failover: only switch on this request for fast failures (401/402/429/5xx,
	// connection error, malformed JSON). If primary already timed out (burned its full
	// timeout budget), fall back immediately to Tier 3 local 0ms rules to avoid stacking timeouts.
	if d.fallback != nil && !primTimedOut && ctx.Err() == nil {
		return d.runFallbackModel(ctx, cacheKey, req.Query, sortedCands, allowStrategy, needFresh, start, redactedErr)
	}

	// Tier 3: silent fallback to local rule routing (0ms).
	d.fallbacks.Add(1)
	baseTrace.ElapsedMs = elapsedMs
	baseTrace.Fallback = redactedErr
	return nil, baseTrace
}

func (d *DecisionRouter) runFallbackModel(
	ctx context.Context,
	cacheKey string,
	queryText string,
	sortedCands []string,
	allowStrategy bool,
	needFresh bool,
	start time.Time,
	primaryErr string,
) (*DecisionResult, *provider.DecisionTrace) {
	d.fallbackModelCalls.Add(1)
	fbCtx, fbCancel := context.WithTimeout(ctx, d.fallback.timeout)
	res, err := d.callEndpoint(fbCtx, *d.fallback, queryText, sortedCands, allowStrategy, needFresh)
	fbCancel()
	elapsedMs := time.Since(start).Milliseconds()

	if err != nil {
		d.fallbacks.Add(1)
		return nil, d.buildTrace(d.fallback.protocol, d.fallback.model, nil, provider.RedactAttemptError(err), elapsedMs, false, true, primaryErr)
	}
	res, reason := d.validateDecision(res, sortedCands)
	if reason != "" {
		d.fallbacks.Add(1)
		return nil, d.buildTrace(d.fallback.protocol, d.fallback.model, res, reason, elapsedMs, false, true, primaryErr)
	}

	d.applied.Add(1)
	d.fallbackModelApplied.Add(1)
	if d.cfg.CacheTTL > 0 {
		ttl := d.cfg.CacheTTL
		if ttl > fallbackDecisionCacheTTL {
			ttl = fallbackDecisionCacheTTL
		}
		if cooldownRemaining := d.primaryCooldownRemaining(d.now()); cooldownRemaining > 0 {
			if ttl > cooldownRemaining {
				ttl = cooldownRemaining
			}
			d.putCache(cacheKey, decisionCacheEntry{result: cloneDecisionResult(res), protocol: d.fallback.protocol, model: d.fallback.model, usedFallbackModel: true, expiresAt: d.now().Add(ttl)})
		}
	}
	return res, d.buildTrace(d.fallback.protocol, d.fallback.model, res, "", elapsedMs, false, true, primaryErr)
}

func (d *DecisionRouter) validateDecision(res *DecisionResult, sortedCands []string) (*DecisionResult, string) {
	if res == nil || !containsString(sortedCands, res.Provider) {
		return nil, "invalid_provider"
	}
	if !res.HasConfidence {
		return nil, "missing_confidence"
	}
	if !isValidUnitFloat(res.Confidence) {
		return nil, "invalid_confidence"
	}
	if res.Confidence < d.cfg.MinConfidence {
		return res, "low_confidence"
	}
	return res, ""
}

func (d *DecisionRouter) callEndpoint(
	ctx context.Context,
	ep decisionEndpoint,
	queryText string,
	sortedCands []string,
	allowStrategy bool,
	needFresh bool,
) (*DecisionResult, error) {
	switch ep.protocol {
	case "openai":
		return d.decideOpenAI(ctx, ep, queryText, sortedCands, allowStrategy, needFresh)
	case "gemini":
		return d.decideGemini(ctx, ep, queryText, sortedCands, allowStrategy, needFresh)
	default:
		return d.decideSystemOne(ctx, ep, queryText, sortedCands, allowStrategy, needFresh)
	}
}

func isTimeoutErr(err error, callCtx context.Context) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || (callCtx != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded)) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (d *DecisionRouter) buildTrace(protocol, model string, res *DecisionResult, fallback string, elapsedMs int64, cached bool, usedFallbackModel bool, primaryErr string) *provider.DecisionTrace {
	tr := &provider.DecisionTrace{
		Protocol:          protocol,
		Model:             model,
		UsedFallbackModel: usedFallbackModel,
		PrimaryError:      primaryErr,
		ElapsedMs:         elapsedMs,
		Cached:            cached,
		Fallback:          fallback,
	}
	if res != nil {
		if res.Model != "" {
			tr.Model = res.Model
		}
		tr.Provider = res.Provider
		tr.Confidence = round4(res.Confidence)
		if len(res.Probabilities) > 0 {
			tr.Probabilities = make(map[string]float64, len(res.Probabilities))
			for k, v := range res.Probabilities {
				tr.Probabilities[k] = round4(v)
			}
		}
		tr.Strategy = res.Strategy
		tr.Rewritten = res.RewrittenQuery
		tr.Fresh = res.Fresh
	}
	return tr
}

type systemOneAnswer struct {
	Choice        string             `json:"choice"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	Noul          float64            `json:"noul"`
}

type systemOneResponse struct {
	Model   string                     `json:"model"`
	Answers map[string]systemOneAnswer `json:"answers"`
}

func buildChoiceQuestions(candidates []string, allowStrategy, needFresh bool) map[string]any {
	criteria := make(map[string]string, len(candidates))
	for _, c := range candidates {
		if desc, ok := providerDescriptions[c]; ok {
			criteria[c] = desc
		} else {
			criteria[c] = "Web search provider " + c
		}
	}

	questions := map[string]any{
		"provider": map[string]any{
			"type":         "choice",
			"instructions": "Pick the single best web search provider for this query based on language, domain, and user intent.",
			"criteria":     criteria,
		},
	}
	if allowStrategy {
		questions["use_fused"] = map[string]any{
			"type":         "noul",
			"instructions": "Does this query strongly benefit from fusing results from two search engines (e.g., cross-lingual comparison, broad multi-source research, or multi-perspective topic) rather than a single engine?",
		}
	}
	if needFresh {
		questions["is_fresh"] = map[string]any{
			"type":         "noul",
			"instructions": "Does this query ask for very recent/breaking news, latest releases, or current-day/week information?",
		}
	}
	return questions
}

func parseStructuredChoiceResponse(proto string, raw []byte, allowStrategy, needFresh bool) (*DecisionResult, error) {
	var parsed systemOneResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", proto, err)
	}
	provAns, ok := parsed.Answers["provider"]
	if !ok || strings.TrimSpace(provAns.Choice) == "" {
		return nil, fmt.Errorf("%s response missing provider choice", proto)
	}

	prov := strings.ToLower(strings.TrimSpace(provAns.Choice))
	cleanProbs := sanitizeProbabilities(provAns.Probabilities)
	res := &DecisionResult{
		Provider:      prov,
		Probabilities: cleanProbs,
		Model:         strings.TrimSpace(parsed.Model),
	}
	if provAns.Confidence != nil {
		res.Confidence = *provAns.Confidence
		res.HasConfidence = true
	} else if p, ok := cleanProbs[prov]; ok {
		res.Confidence = p
		res.HasConfidence = true
	}
	if allowStrategy {
		if fusedAns, ok := parsed.Answers["use_fused"]; ok && isValidUnitFloat(fusedAns.Noul) && fusedAns.Noul >= 0.70 {
			res.Strategy = "fused"
		}
	}
	if needFresh {
		if freshAns, ok := parsed.Answers["is_fresh"]; ok && isValidUnitFloat(freshAns.Noul) && freshAns.Noul >= 0.75 {
			res.Fresh = true
		}
	}
	return res, nil
}

func (d *DecisionRouter) decideSystemOne(ctx context.Context, ep decisionEndpoint, queryText string, candidates []string, allowStrategy, needFresh bool) (*DecisionResult, error) {
	payload := map[string]any{
		"model":     ep.model,
		"state":     map[string]string{"query": queryText},
		"questions": buildChoiceQuestions(candidates, allowStrategy, needFresh),
	}

	endpoint := ep.baseURL
	if !strings.HasSuffix(endpoint, "/v1/systemone") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/systemone"
		} else {
			endpoint += "/v1/systemone"
		}
	}

	raw, err := d.postJSON(ctx, ep, endpoint, payload)
	if err != nil {
		return nil, err
	}
	return parseStructuredChoiceResponse("systemone", raw, allowStrategy, needFresh)
}

func resolveGeminiDecisionsEndpoint(baseURL string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(endpoint, "/decisions") {
		return endpoint
	}
	if strings.HasSuffix(endpoint, "/v1beta") {
		return endpoint + "/decisions"
	}
	return endpoint + "/v1beta/decisions"
}

func (d *DecisionRouter) decideGemini(ctx context.Context, ep decisionEndpoint, queryText string, candidates []string, allowStrategy, needFresh bool) (*DecisionResult, error) {
	payload := map[string]any{
		"model":     ep.model,
		"input":     queryText,
		"questions": buildChoiceQuestions(candidates, allowStrategy, needFresh),
	}

	endpoint := resolveGeminiDecisionsEndpoint(ep.baseURL)
	raw, err := d.postJSON(ctx, ep, endpoint, payload)
	if err != nil {
		return nil, err
	}
	return parseStructuredChoiceResponse("gemini", raw, allowStrategy, needFresh)
}

type openAIChatResp struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type openAIDecisionJSON struct {
	Provider       string   `json:"provider"`
	Confidence     *float64 `json:"confidence"`
	Strategy       string   `json:"strategy"`
	RewrittenQuery string   `json:"rewritten_query"`
	TimeRange      string   `json:"time_range"`
	Fresh          bool     `json:"fresh"`
}

func (d *DecisionRouter) decideOpenAI(ctx context.Context, ep decisionEndpoint, queryText string, candidates []string, allowStrategy, needFresh bool) (*DecisionResult, error) {
	var descLines []string
	for _, c := range candidates {
		desc := providerDescriptions[c]
		if desc == "" {
			desc = "Web search provider " + c
		}
		descLines = append(descLines, fmt.Sprintf("- %s: %s", c, desc))
	}
	sysPrompt := "You are a search query router. Reply ONLY with compact JSON: " +
		`{"provider":"<one of candidates>","confidence":0.0-1.0,"strategy":"single|fused","rewritten_query":"","time_range":"|day|week|month|year","fresh":false}. ` +
		"Only set rewritten_query when the query is verbose/conversational and shortening it clearly improves search recall. " +
		"Candidates:\n" + strings.Join(descLines, "\n")

	payload := map[string]any{
		"model":       ep.model,
		"temperature": 0,
		"max_tokens":  160,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": queryText},
		},
	}

	endpoint := resolveOpenAIEndpoint(ep.baseURL)

	raw, err := d.postJSON(ctx, ep, endpoint, payload)
	if err != nil {
		return nil, err
	}
	var chat openAIChatResp
	if err := json.Unmarshal(raw, &chat); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	if len(chat.Choices) == 0 {
		return nil, errors.New("openai decision response has no choices")
	}
	jsonBlob := extractJSONObject(chat.Choices[0].Message.Content)
	if jsonBlob == "" {
		return nil, errors.New("openai decision content has no JSON object")
	}
	var dec openAIDecisionJSON
	if err := json.Unmarshal([]byte(jsonBlob), &dec); err != nil {
		return nil, fmt.Errorf("parse openai decision JSON: %w", err)
	}

	prov := strings.ToLower(strings.TrimSpace(dec.Provider))
	strat := strings.ToLower(strings.TrimSpace(dec.Strategy))
	switch strat {
	case "", "single", "fused":
	default:
		return nil, fmt.Errorf("invalid_strategy: %q", strat)
	}
	tr := strings.ToLower(strings.TrimSpace(dec.TimeRange))
	switch tr {
	case "", "day", "week", "month", "year":
	default:
		return nil, fmt.Errorf("invalid_time_range: %q", tr)
	}

	res := &DecisionResult{
		Provider: prov,
		Model:    strings.TrimSpace(chat.Model),
		Fresh:    needFresh && dec.Fresh,
	}
	if dec.Confidence != nil {
		res.Confidence = *dec.Confidence
		res.HasConfidence = true
	}
	if allowStrategy && strat == "fused" {
		res.Strategy = "fused"
	}
	if needFresh && tr != "" {
		res.TimeRange = tr
		res.Fresh = true
	}
	res.RewrittenQuery = sanitizeRewrittenQuery(queryText, dec.RewrittenQuery)
	return res, nil
}

func isValidUnitFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}

func sanitizeProbabilities(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]float64, len(in))
	for k, v := range in {
		if isValidUnitFloat(v) {
			out[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	return out
}

// sanitizeRewrittenQuery validates a model-proposed query rewrite: enforces length bounds,
// rejects control characters, and forbids injecting site:/-site: operators that could alter filters.
func sanitizeRewrittenQuery(orig, raw string) string {
	rq := strings.TrimSpace(raw)
	if rq == "" || rq == strings.TrimSpace(orig) {
		return ""
	}
	runes := []rune(rq)
	if len(runes) < 2 || len(runes) > 300 {
		return ""
	}
	for _, r := range runes {
		if unicode.IsControl(r) {
			return ""
		}
	}
	if strings.Contains(strings.ToLower(rq), "site:") {
		return ""
	}
	return rq
}

func resolveOpenAIEndpoint(baseURL string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(endpoint, "/chat/completions") {
		return endpoint
	}
	if strings.HasSuffix(endpoint, "/v1") || strings.HasSuffix(endpoint, "/openai") {
		return endpoint + "/chat/completions"
	}
	return endpoint + "/v1/chat/completions"
}

func applyDecisionAuthHeader(req *http.Request, ep decisionEndpoint) {
	if ep.apiKey == "" {
		return
	}
	if ep.protocol == "gemini" && isGoogleAIStudioURL(ep.baseURL) {
		req.Header.Set("x-goog-api-key", ep.apiKey)
		return
	}
	req.Header.Set("Authorization", "Bearer "+ep.apiKey)
}

type decisionHTTPError struct {
	statusCode int
}

func (e *decisionHTTPError) Error() string {
	return fmt.Sprintf("decision router HTTP %d", e.statusCode)
}

func isDecisionRequestError(err error) bool {
	var httpErr *decisionHTTPError
	return errors.As(err, &httpErr) && (httpErr.statusCode == http.StatusBadRequest || httpErr.statusCode == http.StatusUnprocessableEntity)
}

func (d *DecisionRouter) postJSON(ctx context.Context, ep decisionEndpoint, endpoint string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	applyDecisionAuthHeader(req, ep)

	resp, err := ep.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &decisionHTTPError{statusCode: resp.StatusCode}
	}
	return raw, nil
}

func (d *DecisionRouter) getCache(key string) (decisionCacheEntry, bool) {
	d.cacheMu.Lock()
	defer d.cacheMu.Unlock()
	entry, ok := d.cache[key]
	if !ok {
		return decisionCacheEntry{}, false
	}
	if !d.now().Before(entry.expiresAt) {
		delete(d.cache, key)
		return decisionCacheEntry{}, false
	}
	return entry, true
}

func (d *DecisionRouter) primaryCooldownRemaining(now time.Time) time.Duration {
	d.primaryMu.Lock()
	defer d.primaryMu.Unlock()
	if d.primaryCooldown.IsZero() || !now.Before(d.primaryCooldown) {
		return 0
	}
	return d.primaryCooldown.Sub(now)
}

func (d *DecisionRouter) putCache(key string, entry decisionCacheEntry) {
	d.cacheMu.Lock()
	defer d.cacheMu.Unlock()
	now := d.now()
	if len(d.cache) >= decisionMaxCacheEntries {
		for k, v := range d.cache {
			if now.After(v.expiresAt) {
				delete(d.cache, k)
			}
		}
		if len(d.cache) >= decisionMaxCacheEntries {
			// Evict oldest expiring entry.
			var oldestKey string
			var oldestTime time.Time
			for k, v := range d.cache {
				if oldestKey == "" || v.expiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(d.cache, oldestKey)
			}
		}
	}
	d.cache[key] = entry
}

func cloneDecisionResult(in *DecisionResult) *DecisionResult {
	if in == nil {
		return nil
	}
	cp := *in
	if len(in.Probabilities) > 0 {
		cp.Probabilities = make(map[string]float64, len(in.Probabilities))
		for k, v := range in.Probabilities {
			cp.Probabilities[k] = v
		}
	}
	return &cp
}

func extractJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

func containsString(items []string, target string) bool {
	for _, it := range items {
		if it == target {
			return true
		}
	}
	return false
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
