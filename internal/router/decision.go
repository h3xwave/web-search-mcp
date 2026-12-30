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

// DecisionRouterStatus summarizes runtime metrics for the optional decision router (strictly redacted).
type DecisionRouterStatus struct {
	Enabled   bool   `json:"enabled"`
	Protocol  string `json:"protocol,omitempty"`
	Model     string `json:"model,omitempty"`
	BaseURL   string `json:"base_url,omitempty"`
	Calls     int64  `json:"calls"`
	Applied   int64  `json:"applied"`
	Fallbacks int64  `json:"fallbacks"`
	CacheHits int64  `json:"cache_hits"`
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
	result    *DecisionResult
	fallback  string
	expiresAt time.Time
}

// DecisionRouter invokes an optional System One (/v1/systemone) or OpenAI-compatible
// (/v1/chat/completions) decision model to rank healthy search providers, with bounded
// timeout, in-memory TTL caching, and silent fallback to local rules.
type DecisionRouter struct {
	cfg    config.DecisionRouterConfig
	client *http.Client
	now    func() time.Time

	cacheMu sync.Mutex
	cache   map[string]decisionCacheEntry

	calls     atomic.Int64
	applied   atomic.Int64
	fallbacks atomic.Int64
	cacheHits atomic.Int64
}

var providerDescriptions = map[string]string{
	"keenable":     "Global and English web search, official software docs, APIs, error logs, GitHub, international/academic info.",
	"tavily":       "Deep English or global factual research, structured summaries, multi-source technical or business overviews.",
	"zhihu_global": "Chinese-language general web search, Chinese news, domestic products, Chinese tutorials, weather/local facts.",
	"zhihu":        "Zhihu Q&A community opinions, real user reviews, comparisons, practical experience, and Chinese tech/product discussions.",
	"jina":         "General web search and clean Markdown extraction for JS-rendered or PDF pages (best when no domain/time filters are required).",
	"firecrawl":    "Web search and JavaScript-rendered page scraping with clean Markdown output and domain/recency filtering.",
	"exa":          "Neural semantic search for research papers, niche technical blogs, company profiles, and conceptual discovery.",
	"you":          "General web search with fresh news snippets and broad multilingual coverage.",
}

func newDecisionRouter(cfg config.DecisionRouterConfig, proxyMode string, now func() time.Time) *DecisionRouter {
	if !cfg.Enabled {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &DecisionRouter{
		cfg:    cfg,
		client: newDecisionHTTPClient(cfg.BaseURL, proxyMode, cfg.Timeout),
		now:    now,
		cache:  make(map[string]decisionCacheEntry),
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

func (d *DecisionRouter) Status() *DecisionRouterStatus {
	if d == nil {
		return nil
	}
	return &DecisionRouterStatus{
		Enabled:   d.cfg.Enabled,
		Protocol:  d.cfg.Protocol,
		Model:     d.cfg.Model,
		BaseURL:   d.cfg.BaseURL,
		Calls:     d.calls.Load(),
		Applied:   d.applied.Load(),
		Fallbacks: d.fallbacks.Load(),
		CacheHits: d.cacheHits.Load(),
	}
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
		Protocol: d.cfg.Protocol,
		Model:    d.cfg.Model,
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
		d.cfg.Protocol,
		d.cfg.Model,
		strings.Join(sortedCands, ","),
		fmt.Sprintf("%t:%t", allowStrategy, needFresh),
		strings.ToLower(strings.TrimSpace(req.Query)),
	}, "|")

	if d.cfg.CacheTTL > 0 {
		if entry, ok := d.getCache(cacheKey); ok {
			d.cacheHits.Add(1)
			trace := d.buildTrace(entry.result, entry.fallback, 0, true)
			if entry.result != nil {
				d.applied.Add(1)
				return cloneDecisionResult(entry.result), trace
			}
			return nil, trace
		}
	}

	d.calls.Add(1)
	start := time.Now()
	decCtx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()

	var (
		res *DecisionResult
		err error
	)
	switch d.cfg.Protocol {
	case "openai":
		res, err = d.decideOpenAI(decCtx, req.Query, sortedCands, allowStrategy, needFresh)
	default:
		res, err = d.decideSystemOne(decCtx, req.Query, sortedCands, allowStrategy, needFresh)
	}
	elapsedMs := time.Since(start).Milliseconds()

	if err != nil {
		d.fallbacks.Add(1)
		baseTrace.ElapsedMs = elapsedMs
		baseTrace.Fallback = provider.RedactAttemptError(err)
		return nil, baseTrace
	}
	if res == nil || !containsString(sortedCands, res.Provider) {
		d.fallbacks.Add(1)
		baseTrace.ElapsedMs = elapsedMs
		baseTrace.Fallback = "invalid_provider"
		return nil, baseTrace
	}
	if res.HasConfidence {
		if !isValidUnitFloat(res.Confidence) {
			d.fallbacks.Add(1)
			baseTrace.ElapsedMs = elapsedMs
			baseTrace.Fallback = "invalid_confidence"
			return nil, baseTrace
		}
		if res.Confidence < d.cfg.MinConfidence {
			d.fallbacks.Add(1)
			if d.cfg.CacheTTL > 0 {
				d.putCache(cacheKey, decisionCacheEntry{fallback: "low_confidence", expiresAt: d.now().Add(d.cfg.CacheTTL)})
			}
			trace := d.buildTrace(res, "low_confidence", elapsedMs, false)
			return nil, trace
		}
	}

	d.applied.Add(1)
	if d.cfg.CacheTTL > 0 {
		d.putCache(cacheKey, decisionCacheEntry{result: cloneDecisionResult(res), expiresAt: d.now().Add(d.cfg.CacheTTL)})
	}
	return res, d.buildTrace(res, "", elapsedMs, false)
}

func (d *DecisionRouter) buildTrace(res *DecisionResult, fallback string, elapsedMs int64, cached bool) *provider.DecisionTrace {
	tr := &provider.DecisionTrace{
		Protocol:  d.cfg.Protocol,
		Model:     d.cfg.Model,
		ElapsedMs: elapsedMs,
		Cached:    cached,
		Fallback:  fallback,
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

func (d *DecisionRouter) decideSystemOne(ctx context.Context, queryText string, candidates []string, allowStrategy, needFresh bool) (*DecisionResult, error) {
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

	payload := map[string]any{
		"model":     d.cfg.Model,
		"state":     map[string]string{"query": queryText},
		"questions": questions,
	}

	endpoint := d.cfg.BaseURL
	if !strings.HasSuffix(endpoint, "/v1/systemone") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/systemone"
		} else {
			endpoint += "/v1/systemone"
		}
	}

	raw, err := d.postJSON(ctx, endpoint, payload)
	if err != nil {
		return nil, err
	}
	var parsed systemOneResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode systemone response: %w", err)
	}
	provAns, ok := parsed.Answers["provider"]
	if !ok || strings.TrimSpace(provAns.Choice) == "" {
		return nil, errors.New("systemone response missing provider choice")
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

func (d *DecisionRouter) decideOpenAI(ctx context.Context, queryText string, candidates []string, allowStrategy, needFresh bool) (*DecisionResult, error) {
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
		"model":       d.cfg.Model,
		"temperature": 0,
		"max_tokens":  160,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": queryText},
		},
	}

	endpoint := d.cfg.BaseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/chat/completions"
		} else {
			endpoint += "/v1/chat/completions"
		}
	}

	raw, err := d.postJSON(ctx, endpoint, payload)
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

func (d *DecisionRouter) postJSON(ctx context.Context, endpoint string, payload any) ([]byte, error) {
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
	if d.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+d.cfg.APIKey)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("decision router HTTP %d", resp.StatusCode)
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
	if d.now().After(entry.expiresAt) {
		delete(d.cache, key)
		return decisionCacheEntry{}, false
	}
	return entry, true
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
