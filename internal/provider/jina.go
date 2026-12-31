package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	jinaProviderName     = "jina"
	jinaMaxResponseBytes = 8 << 20
)

var (
	jinaURLPattern              = regexp.MustCompile("https?://[^\\s<>\"')]+")
	jinaTargetErrorPattern      = regexp.MustCompile(`(?im)^Warning:\s*Target URL returned error\s+(\d{3})\b[^\r\n]*`)
	jinaWarningFieldErrorRegexp = regexp.MustCompile(`(?im)^(?:Warning:\s*)?Target URL returned error\s+(\d{3})\b[^\r\n]*`)
)

// Jina implements Searcher, Fetcher, and PoolAware using Jina's Search and Reader APIs.
type Jina struct {
	cfg    config.JinaConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher  = (*Jina)(nil)
	_ Fetcher   = (*Jina)(nil)
	_ PoolAware = (*Jina)(nil)
)

// NewJina constructs a Jina provider with a multi-key pool.
func NewJina(cfg config.JinaConfig, client *http.Client, maxCooldown time.Duration) *Jina {
	return &Jina{
		cfg:    cfg,
		pool:   keypool.NewWithOptions(jinaProviderName, cfg.Keys(), cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (j *Jina) Name() string { return jinaProviderName }

func (j *Jina) Configured() bool {
	return j.cfg.Enabled && j.pool.Len() > 0
}

func (j *Jina) Headroom() (int, int, float64) { return j.pool.Headroom() }

func (j *Jina) ExportKeyState() map[string]state.KeySnapshot {
	return j.pool.ExportState()
}

func (j *Jina) ImportKeyState(saved map[string]state.KeySnapshot) {
	j.pool.ImportState(saved)
}

func (j *Jina) SetOnKeyStateChange(fn func()) { j.pool.SetOnChange(fn) }

func (j *Jina) Status() ProviderStatus {
	healthy, total, ratio := j.Headroom()
	return ProviderStatus{
		Name:        jinaProviderName,
		Enabled:     j.cfg.Enabled,
		Configured:  j.Configured(),
		Supports:    []string{"search", "fetch"},
		BaseURL:     j.searchBaseURL(),
		KeyStrategy: j.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        j.pool.Snapshot(),
	}
}

func (j *Jina) searchBaseURL() string {
	base := strings.TrimRight(strings.TrimSpace(j.cfg.SearchBaseURL), "/")
	if base == "" {
		return "https://s.jina.ai"
	}
	return base
}

func (j *Jina) readerBaseURL() string {
	base := strings.TrimRight(strings.TrimSpace(j.cfg.ReaderBaseURL), "/")
	if base == "" {
		return "https://r.jina.ai"
	}
	return base
}

type jinaSearchBody struct {
	Query string `json:"q"`
	Count int    `json:"num,omitempty"`
	Page  int    `json:"page,omitempty"`
}

type jinaReaderBody struct {
	URL string `json:"url"`
}

type jinaReaderResponse struct {
	Data struct {
		Content string `json:"content"`
		Title   string `json:"title"`
		URL     string `json:"url"`
		Warning string `json:"warning"`
	} `json:"data"`
}

// Search searches the web through s.jina.ai with key rotation and normalizes the plain-text result list.
func (j *Jina) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !j.Configured() {
		return nil, errors.New("jina is not configured (set JINA_API_KEY, JINA_API_KEYS, or providers.jina.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(jinaProviderName, "query is required")
	}
	if err := validateJinaSearchConstraints(req); err != nil {
		return nil, err
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	body := jinaSearchBody{Query: q, Count: count}
	return runKeyedPool(ctx, j.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := j.doSearch(ctx, cand.Key, cand.Masked, body, count)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (j *Jina) doSearch(ctx context.Context, apiKey, keyHint string, body jinaSearchBody, count int) (*SearchResponse, error) {
	start := time.Now()
	raw, err := j.postJSON(ctx, j.searchBaseURL()+"/search", apiKey, body, "text/plain")
	if err != nil {
		return nil, err
	}
	if jinaSearchBodyLooksLikeError(raw) {
		return nil, NewAPIErrorWithPolicy(jinaProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "Jina search returned an HTML or JSON error response", nil)
	}
	results := parseJinaSearchText(string(raw), count)
	return &SearchResponse{
		Provider: jinaProviderName,
		KeyHint:  keyHint,
		Query:    body.Query,
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func jinaSearchBodyLooksLikeError(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	trimmed = bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte{0xef, 0xbb, 0xbf}))
	if len(trimmed) == 0 || strings.EqualFold(string(trimmed), "no results") {
		return false
	}
	lower := strings.ToLower(string(trimmed))
	if strings.HasPrefix(lower, "<!doctype") || strings.HasPrefix(lower, "<html") {
		return true
	}
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return false
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(trimmed, &envelope) != nil {
		return false
	}
	for _, key := range []string{"error", "errors", "detail"} {
		if rawValue, ok := envelope[key]; ok && len(bytes.TrimSpace(rawValue)) > 0 && string(bytes.TrimSpace(rawValue)) != "null" {
			return true
		}
	}
	_, hasCode := envelope["code"]
	_, hasStatus := envelope["status"]
	_, hasMessage := envelope["message"]
	return hasMessage && (hasCode || hasStatus)
}

func validateJinaSearchConstraints(req SearchRequest) error {
	unsupported := make([]string, 0, 6)
	if len(req.AllowedDomains) > 0 {
		unsupported = append(unsupported, "allowed_domains")
	}
	if len(req.BlockedDomains) > 0 {
		unsupported = append(unsupported, "blocked_domains")
	}
	if req.RecencyDays > 0 {
		unsupported = append(unsupported, "recency_days")
	}
	if strings.TrimSpace(req.TimeRange) != "" {
		unsupported = append(unsupported, "time_range")
	}
	if strings.TrimSpace(req.SearchDepth) != "" {
		unsupported = append(unsupported, "search_depth")
	}
	if strings.TrimSpace(req.Mode) != "" {
		unsupported = append(unsupported, "mode")
	}
	if len(unsupported) > 0 {
		return NewRequestError(jinaProviderName, "unsupported search options for Jina provider: "+strings.Join(unsupported, ", "))
	}
	return nil
}

// Fetch reads a URL as LLM-friendly Markdown through r.jina.ai with key rotation.
func (j *Jina) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if !j.Configured() {
		return nil, errors.New("jina is not configured (set JINA_API_KEY, JINA_API_KEYS, or providers.jina.api_keys)")
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		return nil, NewRequestError(jinaProviderName, "url is required")
	}
	body := jinaReaderBody{URL: target}
	return runKeyedPool(ctx, j.pool, func(cand keypool.Candidate) (*FetchResponse, time.Duration, error) {
		resp, err := j.doFetch(ctx, cand.Key, cand.Masked, body, target)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (j *Jina) doFetch(ctx context.Context, apiKey, keyHint string, body jinaReaderBody, fallbackURL string) (*FetchResponse, error) {
	start := time.Now()
	raw, err := j.postJSON(ctx, j.readerBaseURL()+"/", apiKey, body, "application/json")
	if err != nil {
		return nil, err
	}
	var parsed jinaReaderResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewResponseError(jinaProviderName, "decode Jina Reader response: "+err.Error(), err)
	}
	content := parsed.Data.Content
	if status, warnMsg, ok := detectJinaTargetError(parsed.Data.Warning, content); ok {
		return nil, NewAPIErrorWithPolicy(jinaProviderName, ErrorScopeTarget, false, status, 0, warnMsg, nil)
	}
	if strings.TrimSpace(content) == "" {
		return nil, NewAPIErrorWithPolicy(jinaProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "Jina Reader returned empty content", nil)
	}
	title := strings.TrimSpace(parsed.Data.Title)
	target := fallbackURL
	if parsed.Data.URL != "" {
		target = parsed.Data.URL
	}
	if title == "" {
		title = ExtractMarkdownTitle(content)
	}
	return &FetchResponse{
		Provider: jinaProviderName,
		KeyHint:  keyHint,
		URL:      target,
		Title:    title,
		Content:  content,
		Elapsed:  time.Since(start),
	}, nil
}

// detectJinaTargetError identifies HTTP 200 responses where r.jina.ai reports
// an upstream target HTTP error (401/403/404/410/429/451/5xx) in data.warning
// or the leading lines of data.content.
func detectJinaTargetError(warning, content string) (int, string, bool) {
	type check struct {
		sample string
		re     *regexp.Regexp
	}
	checks := make([]check, 0, 2)
	if w := strings.TrimSpace(warning); w != "" {
		checks = append(checks, check{sample: w, re: jinaWarningFieldErrorRegexp})
	}
	trimmed := strings.TrimSpace(content)
	if trimmed != "" {
		checks = append(checks, check{sample: leadingRunes(trimmed, 600), re: jinaTargetErrorPattern})
	}
	for _, c := range checks {
		m := c.re.FindStringSubmatch(c.sample)
		if len(m) < 2 {
			continue
		}
		code, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if code == http.StatusUnauthorized ||
			code == http.StatusForbidden ||
			code == http.StatusNotFound ||
			code == http.StatusGone ||
			code == http.StatusTooManyRequests ||
			code == http.StatusUnavailableForLegalReasons ||
			(code >= 500 && code <= 599) {
			return code, strings.TrimSpace(m[0]), true
		}
	}
	return 0, "", false
}

func leadingRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func (j *Jina) postJSON(ctx context.Context, endpoint, apiKey string, payload any, accept string) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError(jinaProviderName, "marshal request body", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(jinaProviderName, "create request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if endpoint == j.searchBaseURL()+"/search" {
		req.Header.Set("X-Respond-With", "no-content")
	}
	resp, err := j.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(jinaProviderName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, jinaMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(jinaProviderName, err)
	}
	if len(raw) > jinaMaxResponseBytes && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil, NewResponseError(jinaProviderName, "response exceeds maximum size", ErrResponseTooLarge)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError(
			jinaProviderName,
			resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			extractErrorMessage(raw, resp.Status),
		)
	}
	return raw, nil
}

func parseJinaNumberedField(line string) (string, string, bool) {
	if !strings.HasPrefix(line, "[") {
		return "", "", false
	}
	close := strings.IndexByte(line, ']')
	if close <= 1 || close+1 >= len(line) {
		return "", "", false
	}
	for _, r := range line[1:close] {
		if r < '0' || r > '9' {
			return "", "", false
		}
	}
	rest := strings.TrimSpace(line[close+1:])
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		return "", "", false
	}
	field := strings.ToLower(strings.TrimSpace(rest[:colon]))
	value := strings.TrimSpace(rest[colon+1:])
	return field, value, true
}

func parseJinaSearchText(raw string, limit int) []SearchResult {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []SearchResult
	var current SearchResult
	var snippet []string
	flush := func() {
		if current.URL == "" {
			if match := jinaURLPattern.FindString(strings.Join(snippet, " ")); match != "" {
				current.URL = strings.TrimRight(match, ".,;:)]")
			}
		}
		if current.Title == "" && current.URL != "" {
			current.Title = current.URL
		}
		current.Snippet = strings.TrimSpace(strings.Join(snippet, " "))
		if current.URL != "" {
			current.Sources = []string{jinaProviderName}
			out = append(out, current)
		}
		current = SearchResult{}
		snippet = nil
	}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if current.URL != "" {
				flush()
			}
			continue
		}

		// Current Jina text responses prefix each field with a result number,
		// for example "[1] Title:", "[1] URL Source:" and "[1] Description:".
		// Parse the labels before the generic URL fallback so labels never become
		// result titles or snippets.
		if field, value, ok := parseJinaNumberedField(line); ok {
			switch field {
			case "title":
				if current.URL != "" {
					flush()
				}
				current.Title = value
			case "url", "url source":
				current.URL = strings.TrimRight(value, ".,;:)]")
			case "description", "snippet":
				if value != "" {
					snippet = append(snippet, value)
				}
			case "published", "published time", "date":
				current.PublishedAt = value
			default:
				if value != "" {
					snippet = append(snippet, value)
				}
			}
			continue
		}

		if strings.HasPrefix(line, "## ") {
			if current.URL != "" {
				flush()
			}
			current.Title = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "title:") {
			current.Title = strings.TrimSpace(line[len("title:"):])
			continue
		}
		if strings.HasPrefix(lower, "url:") {
			current.URL = strings.TrimSpace(line[len("url:"):])
			continue
		}
		if strings.HasPrefix(lower, "published:") {
			current.PublishedAt = strings.TrimSpace(line[len("published:"):])
			continue
		}
		if match := jinaURLPattern.FindString(line); match != "" && current.URL == "" {
			current.URL = strings.TrimRight(match, ".,;:)]")
			rest := strings.TrimSpace(strings.TrimSuffix(line, match))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "-"))
			if rest != "" && current.Title == "" {
				current.Title = rest
			}
			continue
		}
		if !strings.HasPrefix(line, "### ") {
			snippet = append(snippet, line)
		}
	}
	if current.URL != "" {
		flush()
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
