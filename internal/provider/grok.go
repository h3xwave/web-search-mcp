package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	grokProviderName     = "grok"
	grokMaxResponseBytes = 4 << 20 // 4 MiB
)

var (
	grokMarkdownLinkRe = regexp.MustCompile(`\[([^\]\n]{1,200})\]\((https?://[^\s()<>"]+)\)`)
	grokBareURLRe      = regexp.MustCompile(`https?://[^\s<>()\]"']+`)
)

// Grok implements Searcher and PoolAware as an opt-in Grok / X(Twitter) search
// provider supporting both xAI's native /v1/responses API (web_search + x_search)
// and OpenAI-compatible /v1/chat/completions gateways.
type Grok struct {
	cfg    config.GrokConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher  = (*Grok)(nil)
	_ PoolAware = (*Grok)(nil)
)

// NewGrok constructs an opt-in Grok search provider backed by a multi-key pool.
func NewGrok(cfg config.GrokConfig, client *http.Client, maxCooldown time.Duration) *Grok {
	return &Grok{
		cfg:    cfg,
		pool:   keypool.NewWithOptions(grokProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (g *Grok) Name() string { return grokProviderName }

func (g *Grok) Configured() bool {
	return g.cfg.Enabled && g.pool.Len() > 0 && strings.TrimSpace(g.cfg.Model) != ""
}

func (g *Grok) Headroom() (int, int, float64) { return g.pool.Headroom() }

func (g *Grok) ExportKeyState() map[string]state.KeySnapshot {
	return g.pool.ExportState()
}

func (g *Grok) ImportKeyState(saved map[string]state.KeySnapshot) {
	g.pool.ImportState(saved)
}

func (g *Grok) SetOnKeyStateChange(fn func()) { g.pool.SetOnChange(fn) }

func (g *Grok) Status() ProviderStatus {
	healthy, total, ratio := g.Headroom()
	return ProviderStatus{
		Name:        grokProviderName,
		Enabled:     g.cfg.Enabled,
		Configured:  g.Configured(),
		Supports:    []string{"search"},
		BaseURL:     netutil.RedactURL(g.baseURL()),
		KeyStrategy: g.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        g.pool.Snapshot(),
	}
}

func (g *Grok) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(g.cfg.BaseURL), "/")
	if base == "" {
		return "https://api.x.ai"
	}
	return base
}

func (g *Grok) effectiveProtocol() string {
	switch strings.ToLower(strings.TrimSpace(g.cfg.Protocol)) {
	case "responses":
		return "responses"
	case "chat":
		return "chat"
	default:
		base := g.baseURL()
		low := strings.ToLower(base)
		if strings.HasSuffix(low, "/chat/completions") {
			return "chat"
		}
		if strings.HasSuffix(low, "/responses") {
			return "responses"
		}
		if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Hostname(), "api.x.ai") {
			return "responses"
		}
		return "chat"
	}
}

func (g *Grok) resolveEndpoint(protocol string) string {
	base := g.baseURL()
	low := strings.ToLower(base)
	if protocol == "responses" {
		if strings.HasSuffix(low, "/responses") {
			return base
		}
		if strings.HasSuffix(low, "/v1") {
			return base + "/responses"
		}
		return base + "/v1/responses"
	}
	if strings.HasSuffix(low, "/chat/completions") {
		return base
	}
	if strings.HasSuffix(low, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

// Search executes a Grok live search (web + optional X/Twitter) and extracts cited results.
func (g *Grok) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !g.Configured() {
		return nil, errors.New("grok is not configured (set providers.grok.enabled=true and GROK_API_KEY / providers.grok.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(grokProviderName, "query is required")
	}
	count := req.Count
	if count <= 0 {
		count = 6
	}
	if count > 20 {
		count = 20
	}

	return runKeyedPool(ctx, g.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := g.doSearch(ctx, cand.Key, cand.Masked, req, count)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (g *Grok) doSearch(ctx context.Context, apiKey, keyHint string, req SearchRequest, count int) (*SearchResponse, error) {
	start := time.Now()
	protocol := g.effectiveProtocol()
	endpoint := g.resolveEndpoint(protocol)
	sysPrompt, userPrompt := buildGrokSearchPrompts(req, count)

	var payload any
	if protocol == "responses" {
		tools := make([]map[string]string, 0, 2)
		if g.cfg.WebSearchEnabled() {
			tools = append(tools, map[string]string{"type": "web_search"})
		}
		if g.cfg.XSearchEnabled() {
			tools = append(tools, map[string]string{"type": "x_search"})
		}
		body := map[string]any{
			"model": g.cfg.Model,
			"input": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": userPrompt},
			},
		}
		if len(tools) > 0 {
			body["tools"] = tools
		}
		payload = body
	} else {
		payload = map[string]any{
			"model": g.cfg.Model,
			"messages": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": userPrompt},
			},
			"stream": false,
		}
	}

	raw, err := g.postJSON(ctx, endpoint, apiKey, payload)
	if err != nil {
		return nil, err
	}

	var answerText string
	var citations []grokCitation
	if protocol == "responses" {
		answerText, citations, err = parseGrokResponsesPayload(raw)
	} else {
		answerText, citations, err = parseGrokChatPayload(raw)
	}
	if err != nil {
		return nil, err
	}

	results := buildGrokSearchResults(req, answerText, citations, count)
	if len(results) == 0 && strings.TrimSpace(answerText) == "" {
		return nil, NewAPIErrorWithPolicy(grokProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "Grok returned an empty search response", nil)
	}
	return &SearchResponse{
		Provider: grokProviderName,
		KeyHint:  keyHint,
		Query:    req.Query,
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func (g *Grok) postJSON(ctx context.Context, endpoint, apiKey string, payload any) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError(grokProviderName, "marshal request body", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(grokProviderName, "create request", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := g.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(grokProviderName, err)
	}
	defer resp.Body.Close()

	raw, err := ReadBodyLimited(resp.Body, grokMaxResponseBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return nil, NewResponseError(grokProviderName, "response exceeds maximum size", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(grokProviderName, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if providerResponseBodyLooksLikeError(raw) {
			return nil, NewAPIError(grokProviderName, http.StatusBadGateway, 0, extractErrorMessage(raw, "upstream returned an error response"))
		}
		return raw, nil
	}
	return nil, NewAPIError(
		grokProviderName,
		resp.StatusCode,
		keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		extractErrorMessage(raw, resp.Status),
	)
}

func buildGrokSearchPrompts(req SearchRequest, count int) (string, string) {
	sys := "You are a real-time web and X/Twitter search assistant. Search live sources and respond with concise factual findings, always citing direct source URLs in Markdown format [Title](https://...)."
	var parts []string
	parts = append(parts, fmt.Sprintf("Query: %s", strings.TrimSpace(req.Query)))
	parts = append(parts, fmt.Sprintf("Return up to %d concrete, up-to-date cited sources.", count))
	if len(req.AllowedDomains) > 0 {
		parts = append(parts, "Restrict sources to domains: "+strings.Join(req.AllowedDomains, ", "))
	}
	if len(req.BlockedDomains) > 0 {
		parts = append(parts, "Exclude domains: "+strings.Join(req.BlockedDomains, ", "))
	}
	if req.RecencyDays > 0 {
		parts = append(parts, fmt.Sprintf("Prioritize sources from the last %d days.", req.RecencyDays))
	} else if strings.TrimSpace(req.TimeRange) != "" {
		parts = append(parts, "Time range: "+strings.TrimSpace(req.TimeRange))
	}
	return sys, strings.Join(parts, "\n")
}

type grokCitation struct {
	Title   string
	URL     string
	Snippet string
}

type grokResponsesPayload struct {
	OutputText string `json:"output_text"`
	Output     []struct {
		Type    string `json:"type"`
		Content []struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Annotations []struct {
				Type  string `json:"type"`
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"annotations"`
		} `json:"content"`
		Action *struct {
			Sources []struct {
				URL     string `json:"url"`
				Title   string `json:"title"`
				Snippet string `json:"snippet"`
			} `json:"sources"`
		} `json:"action"`
	} `json:"output"`
	Citations []string `json:"citations"`
}

func parseGrokResponsesPayload(raw []byte) (string, []grokCitation, error) {
	var parsed grokResponsesPayload
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", nil, NewResponseError(grokProviderName, "decode Grok responses payload: "+err.Error(), err)
	}
	var textParts []string
	var cites []grokCitation
	if t := strings.TrimSpace(parsed.OutputText); t != "" {
		textParts = append(textParts, t)
	}
	for _, out := range parsed.Output {
		for _, c := range out.Content {
			if t := strings.TrimSpace(c.Text); t != "" && strings.TrimSpace(parsed.OutputText) == "" {
				textParts = append(textParts, t)
			}
			for _, ann := range c.Annotations {
				if u := strings.TrimSpace(ann.URL); u != "" {
					cites = append(cites, grokCitation{Title: strings.TrimSpace(ann.Title), URL: u})
				}
			}
		}
		if out.Action != nil {
			for _, src := range out.Action.Sources {
				if u := strings.TrimSpace(src.URL); u != "" {
					cites = append(cites, grokCitation{
						Title:   strings.TrimSpace(src.Title),
						URL:     u,
						Snippet: strings.TrimSpace(src.Snippet),
					})
				}
			}
		}
	}
	for _, u := range parsed.Citations {
		if u = strings.TrimSpace(u); u != "" {
			cites = append(cites, grokCitation{URL: u})
		}
	}
	return strings.TrimSpace(strings.Join(textParts, "\n\n")), cites, nil
}

type grokChatPayload struct {
	Choices []struct {
		Message struct {
			Content     string `json:"content"`
			Annotations []struct {
				Type        string `json:"type"`
				URL         string `json:"url"`
				Title       string `json:"title"`
				URLCitation *struct {
					URL   string `json:"url"`
					Title string `json:"title"`
				} `json:"url_citation"`
			} `json:"annotations"`
		} `json:"message"`
	} `json:"choices"`
	Citations     []string `json:"citations"`
	SearchSources []struct {
		URL     string `json:"url"`
		Title   string `json:"title"`
		Snippet string `json:"snippet"`
	} `json:"search_sources"`
}

func parseGrokChatPayload(raw []byte) (string, []grokCitation, error) {
	var parsed grokChatPayload
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", nil, NewResponseError(grokProviderName, "decode Grok chat payload: "+err.Error(), err)
	}
	var answerText string
	var cites []grokCitation
	if len(parsed.Choices) > 0 {
		msg := parsed.Choices[0].Message
		answerText = strings.TrimSpace(msg.Content)
		for _, ann := range msg.Annotations {
			if ann.URLCitation != nil && strings.TrimSpace(ann.URLCitation.URL) != "" {
				cites = append(cites, grokCitation{
					Title: strings.TrimSpace(ann.URLCitation.Title),
					URL:   strings.TrimSpace(ann.URLCitation.URL),
				})
				continue
			}
			if u := strings.TrimSpace(ann.URL); u != "" {
				cites = append(cites, grokCitation{Title: strings.TrimSpace(ann.Title), URL: u})
			}
		}
	}
	for _, src := range parsed.SearchSources {
		if u := strings.TrimSpace(src.URL); u != "" {
			cites = append(cites, grokCitation{
				Title:   strings.TrimSpace(src.Title),
				URL:     u,
				Snippet: strings.TrimSpace(src.Snippet),
			})
		}
	}
	for _, u := range parsed.Citations {
		if u = strings.TrimSpace(u); u != "" {
			cites = append(cites, grokCitation{URL: u})
		}
	}
	return answerText, cites, nil
}

func buildGrokSearchResults(req SearchRequest, answerText string, structured []grokCitation, count int) []SearchResult {
	merged := make([]grokCitation, 0, len(structured)+8)
	seen := make(map[string]int, len(structured)+8)

	add := func(c grokCitation) {
		clean := cleanExtractedURL(c.URL)
		if clean == "" {
			return
		}
		if idx, exists := seen[clean]; exists {
			if merged[idx].Title == "" && c.Title != "" {
				merged[idx].Title = c.Title
			}
			if merged[idx].Snippet == "" && c.Snippet != "" {
				merged[idx].Snippet = c.Snippet
			}
			return
		}
		c.URL = clean
		seen[clean] = len(merged)
		merged = append(merged, c)
	}

	for _, c := range structured {
		add(c)
	}
	for _, m := range grokMarkdownLinkRe.FindAllStringSubmatch(answerText, -1) {
		title := strings.TrimSpace(m[1])
		if isNumericCitationLabel(title) {
			title = ""
		}
		add(grokCitation{Title: title, URL: m[2]})
	}
	for _, rawU := range grokBareURLRe.FindAllString(answerText, -1) {
		add(grokCitation{URL: rawU})
	}

	results := make([]SearchResult, 0, count)
	for _, c := range merged {
		if !grokMatchesDomainFilters(c.URL, req.AllowedDomains, req.BlockedDomains) {
			continue
		}
		title := strings.TrimSpace(c.Title)
		if title == "" {
			title = grokFallbackTitle(c.URL)
		}
		snippet := strings.TrimSpace(c.Snippet)
		if snippet == "" && len(results) == 0 && strings.TrimSpace(answerText) != "" {
			snippet = strings.TrimSpace(answerText)
		}
		meta := "Grok 实时检索"
		if isXTwitterURL(c.URL) {
			meta = "Grok X/Twitter 实时检索"
		}
		results = append(results, SearchResult{
			Title:   title,
			URL:     c.URL,
			Snippet: snippet,
			Meta:    meta,
		})
		if len(results) >= count {
			break
		}
	}

	// If Grok returned a factual synthesis without extractable URLs (e.g. a relay
	// that stripped citations), return it as a single labeled synthesis entry unless
	// domain filters explicitly restricted output to specific hosts.
	if len(results) == 0 && strings.TrimSpace(answerText) != "" && len(req.AllowedDomains) == 0 && len(req.BlockedDomains) == 0 {
		results = append(results, SearchResult{
			Title:   "Grok Live Search Summary: " + strings.TrimSpace(req.Query),
			Snippet: strings.TrimSpace(answerText),
			Meta:    "Grok AI 实时总结（上游未附原文链接）",
		})
	}
	return results
}

func cleanExtractedURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, ".,;:!?）)]》」』")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

func isNumericCitationLabel(s string) bool {
	s = strings.Trim(strings.TrimSpace(s), "[]")
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isXTwitterURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "x.com" || strings.HasSuffix(h, ".x.com") || h == "twitter.com" || strings.HasSuffix(h, ".twitter.com")
}

func grokFallbackTitle(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	p := strings.Trim(u.Path, "/")
	if p == "" {
		return u.Host
	}
	if runes := []rune(p); len(runes) > 60 {
		p = string(runes[:60]) + "..."
	}
	return u.Host + "/" + p
}

func grokMatchesDomainFilters(rawURL string, allowed, blocked []string) bool {
	if len(allowed) == 0 && len(blocked) == 0 {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	matches := func(domain string) bool {
		d := strings.ToLower(strings.TrimSpace(domain))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		if idx := strings.IndexByte(d, '/'); idx >= 0 {
			d = d[:idx]
		}
		d = strings.TrimPrefix(d, "*.")
		if d == "" {
			return false
		}
		return host == d || strings.HasSuffix(host, "."+d)
	}
	for _, b := range blocked {
		if matches(b) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if matches(a) {
			return true
		}
	}
	return false
}
