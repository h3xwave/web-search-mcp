package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	firecrawlProviderName     = "firecrawl"
	firecrawlMaxResponseBytes = 8 << 20
)

// Firecrawl implements Searcher, Fetcher, and ImageSearcher against Firecrawl v2 Search and Scrape.
type Firecrawl struct {
	cfg    config.FirecrawlConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher      = (*Firecrawl)(nil)
	_ Fetcher       = (*Firecrawl)(nil)
	_ ImageSearcher = (*Firecrawl)(nil)
	_ PoolAware     = (*Firecrawl)(nil)
)

// NewFirecrawl constructs a Firecrawl provider with a multi-key pool.
func NewFirecrawl(cfg config.FirecrawlConfig, client *http.Client, maxCooldown time.Duration) *Firecrawl {
	return &Firecrawl{
		cfg:    cfg,
		pool:   keypool.NewWithOptions(firecrawlProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (f *Firecrawl) Name() string { return firecrawlProviderName }

func (f *Firecrawl) Configured() bool {
	return f.cfg.Enabled && f.pool.Len() > 0
}

func (f *Firecrawl) Headroom() (int, int, float64) { return f.pool.Headroom() }

func (f *Firecrawl) ExportKeyState() map[string]state.KeySnapshot {
	return f.pool.ExportState()
}

func (f *Firecrawl) ImportKeyState(saved map[string]state.KeySnapshot) {
	f.pool.ImportState(saved)
}

func (f *Firecrawl) SetOnKeyStateChange(fn func()) { f.pool.SetOnChange(fn) }

func (f *Firecrawl) Status() ProviderStatus {
	healthy, total, ratio := f.Headroom()
	return ProviderStatus{
		Name:        firecrawlProviderName,
		Enabled:     f.cfg.Enabled,
		Configured:  f.Configured(),
		Supports:    []string{"search", "fetch", "image_search"},
		BaseURL:     f.baseURL(),
		KeyStrategy: f.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        f.pool.Snapshot(),
	}
}

func (f *Firecrawl) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(f.cfg.BaseURL), "/")
	if base == "" {
		return "https://api.firecrawl.dev/v2"
	}
	return base
}

type firecrawlSearchBody struct {
	Query          string   `json:"query"`
	Limit          int      `json:"limit,omitempty"`
	IncludeDomains []string `json:"includeDomains,omitempty"`
	ExcludeDomains []string `json:"excludeDomains,omitempty"`
	TBS            string   `json:"tbs,omitempty"`
}

type firecrawlImageSearchBody struct {
	Query   string   `json:"query"`
	Limit   int      `json:"limit,omitempty"`
	Sources []string `json:"sources"`
}

type firecrawlImageItem struct {
	Title       string `json:"title"`
	ImageURL    string `json:"imageUrl"`
	ImageWidth  int    `json:"imageWidth"`
	ImageHeight int    `json:"imageHeight"`
	URL         string `json:"url"`
}

// firecrawlText accepts the string or string-array title shapes returned by
// Firecrawl metadata. A malformed optional title must not discard the document.
type firecrawlText string

func (v *firecrawlText) UnmarshalJSON(raw []byte) error {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		*v = firecrawlText(single)
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		*v = firecrawlText(strings.Join(many, " | "))
		return nil
	}
	return errors.New("firecrawl metadata title must be a string or string array")
}

type firecrawlSearchItem struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Description   string `json:"description"`
	Markdown      string `json:"markdown"`
	PublishedDate string `json:"publishedDate"`
	Metadata      struct {
		Title         firecrawlText `json:"title"`
		SourceURL     string        `json:"sourceURL"`
		PublishedTime string        `json:"publishedTime"`
	} `json:"metadata"`
}

type firecrawlSearchData struct {
	Web    []firecrawlSearchItem `json:"web"`
	Images []firecrawlImageItem  `json:"images"`
}

type firecrawlSearchResponse struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
}

type firecrawlScrapeBody struct {
	URL             string   `json:"url"`
	Formats         []string `json:"formats"`
	OnlyMainContent bool     `json:"onlyMainContent,omitempty"`
}

type firecrawlScrapeData struct {
	Markdown string `json:"markdown"`
	Metadata struct {
		Title      firecrawlText `json:"title"`
		SourceURL  string        `json:"sourceURL"`
		URL        string        `json:"url"`
		StatusCode int           `json:"statusCode"`
		Error      string        `json:"error"`
	} `json:"metadata"`
}

type firecrawlScrapeResponse struct {
	Success bool                `json:"success"`
	Data    firecrawlScrapeData `json:"data"`
	Error   string              `json:"error"`
}

// Search executes Firecrawl's v2 web search with key rotation.
func (f *Firecrawl) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !f.Configured() {
		return nil, errors.New("firecrawl is not configured (set FIRECRAWL_API_KEY or providers.firecrawl.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(firecrawlProviderName, "query is required")
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	body := firecrawlSearchBody{
		Query:          q,
		Limit:          count,
		IncludeDomains: cleanSearchValues(req.AllowedDomains),
		ExcludeDomains: cleanSearchValues(req.BlockedDomains),
	}
	if days := searchRecencyDays(req); days > 0 {
		body.TBS = firecrawlTBS(days)
	}
	return runKeyedPool(ctx, f.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := f.doSearch(ctx, cand.Key, cand.Masked, body)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func firecrawlTBS(days int) string {
	switch {
	case days <= 1:
		return "qdr:d"
	case days <= 7:
		return "qdr:w"
	case days <= 31:
		return "qdr:m"
	default:
		return "qdr:y"
	}
}

func (f *Firecrawl) doSearch(ctx context.Context, apiKey, keyHint string, body firecrawlSearchBody) (*SearchResponse, error) {
	start := time.Now()
	raw, err := f.postJSON(ctx, "/search", apiKey, body)
	if err != nil {
		return nil, err
	}
	var envelope firecrawlSearchResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "decode search response: "+err.Error(), err)
	}
	if !envelope.Success {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, errorMessage(envelope.Error, "search response was not successful"), nil)
	}
	items, err := parseFirecrawlSearchData(envelope.Data)
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(items))
	for _, item := range items {
		title := strings.TrimSpace(item.Title)
		if title == "" {
			title = strings.TrimSpace(string(item.Metadata.Title))
		}
		snippet := strings.TrimSpace(item.Description)
		if snippet == "" {
			snippet = strings.TrimSpace(item.Markdown)
		}
		published := strings.TrimSpace(item.PublishedDate)
		if published == "" {
			published = strings.TrimSpace(item.Metadata.PublishedTime)
		}
		results = append(results, SearchResult{
			Title: title, URL: strings.TrimSpace(item.URL), Snippet: snippet,
			PublishedAt: published, Sources: []string{firecrawlProviderName},
		})
	}
	results = filterResultsByDomains(results, body.IncludeDomains, body.ExcludeDomains)
	return &SearchResponse{
		Provider: firecrawlProviderName, KeyHint: keyHint, Query: strings.TrimSpace(body.Query),
		Results: results, Elapsed: time.Since(start),
	}, nil
}

func parseFirecrawlSearchData(raw json.RawMessage) ([]firecrawlSearchItem, error) {
	var grouped firecrawlSearchData
	if err := json.Unmarshal(raw, &grouped); err == nil && grouped.Web != nil {
		return grouped.Web, nil
	}
	var direct []firecrawlSearchItem
	if err := json.Unmarshal(raw, &direct); err == nil {
		return direct, nil
	}
	return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "search response data has no web results", nil)
}

// SearchImages executes Firecrawl's v2 image search (`sources: ["images"]`) with key rotation.
func (f *Firecrawl) SearchImages(ctx context.Context, req ImageSearchRequest) (*ImageSearchResponse, error) {
	if !f.Configured() {
		return nil, errors.New("firecrawl is not configured (set FIRECRAWL_API_KEY or providers.firecrawl.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(firecrawlProviderName, "image query is required")
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	body := firecrawlImageSearchBody{
		Query:   q,
		Limit:   count,
		Sources: []string{"images"},
	}
	return runKeyedPool(ctx, f.pool, func(cand keypool.Candidate) (*ImageSearchResponse, time.Duration, error) {
		resp, err := f.doImageSearch(ctx, cand.Key, cand.Masked, body, count)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (f *Firecrawl) doImageSearch(ctx context.Context, apiKey, keyHint string, body firecrawlImageSearchBody, limit int) (*ImageSearchResponse, error) {
	start := time.Now()
	raw, err := f.postJSON(ctx, "/search", apiKey, body)
	if err != nil {
		return nil, err
	}
	var envelope firecrawlSearchResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "decode image search response: "+err.Error(), err)
	}
	if !envelope.Success {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, errorMessage(envelope.Error, "image search response was not successful"), nil)
	}
	items, err := parseFirecrawlImageData(envelope.Data)
	if err != nil {
		return nil, err
	}
	results := make([]ImageResult, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		imgURL := strings.TrimSpace(item.ImageURL)
		if imgURL == "" {
			continue
		}
		if _, dup := seen[imgURL]; dup {
			continue
		}
		seen[imgURL] = struct{}{}
		results = append(results, ImageResult{
			Title:     strings.TrimSpace(item.Title),
			ImageURL:  imgURL,
			SourceURL: strings.TrimSpace(item.URL),
			Width:     item.ImageWidth,
			Height:    item.ImageHeight,
		})
		if limit > 0 && len(results) >= limit {
			break
		}
	}
	elapsed := time.Since(start)
	return &ImageSearchResponse{
		Provider:  firecrawlProviderName,
		KeyHint:   keyHint,
		Query:     strings.TrimSpace(body.Query),
		Results:   results,
		Elapsed:   elapsed,
		ElapsedMs: elapsed.Milliseconds(),
	}, nil
}

func parseFirecrawlImageData(raw json.RawMessage) ([]firecrawlImageItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var grouped firecrawlSearchData
	if err := json.Unmarshal(trimmed, &grouped); err == nil {
		return grouped.Images, nil
	}
	var direct []firecrawlImageItem
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return direct, nil
	}
	return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "image search response data has invalid format", nil)
}

func (f *Firecrawl) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if !f.Configured() {
		return nil, errors.New("firecrawl is not configured (set FIRECRAWL_API_KEY or providers.firecrawl.api_keys)")
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		return nil, NewRequestError(firecrawlProviderName, "url is required")
	}
	body := firecrawlScrapeBody{URL: target, Formats: []string{"markdown"}, OnlyMainContent: true}
	return runKeyedPool(ctx, f.pool, func(cand keypool.Candidate) (*FetchResponse, time.Duration, error) {
		resp, err := f.doFetch(ctx, cand.Key, cand.Masked, body, target)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (f *Firecrawl) doFetch(ctx context.Context, apiKey, keyHint string, body firecrawlScrapeBody, fallbackURL string) (*FetchResponse, error) {
	start := time.Now()
	raw, err := f.postJSON(ctx, "/scrape", apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed firecrawlScrapeResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "decode scrape response: "+err.Error(), err)
	}
	if !parsed.Success {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, errorMessage(parsed.Error, "scrape response was not successful"), nil)
	}
	if code := parsed.Data.Metadata.StatusCode; code >= 400 {
		msg := errorMessage(parsed.Data.Metadata.Error, "target page returned HTTP "+http.StatusText(code))
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeTarget, false, code, 0, msg, nil)
	}
	content := strings.TrimSpace(parsed.Data.Markdown)
	if content == "" {
		return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "scrape response has empty markdown", nil)
	}
	urlValue := strings.TrimSpace(parsed.Data.Metadata.URL)
	if urlValue == "" {
		urlValue = strings.TrimSpace(parsed.Data.Metadata.SourceURL)
	}
	if urlValue == "" {
		urlValue = fallbackURL
	}
	return &FetchResponse{
		Provider: firecrawlProviderName, KeyHint: keyHint, URL: urlValue,
		Title: strings.TrimSpace(string(parsed.Data.Metadata.Title)), Content: content,
		Elapsed: time.Since(start),
	}, nil
}

func (f *Firecrawl) postJSON(ctx context.Context, path, apiKey string, payload any) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError(firecrawlProviderName, "marshal request body", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.baseURL()+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(firecrawlProviderName, "create request", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, NewTransportError(firecrawlProviderName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, firecrawlMaxResponseBytes+1))
	if err != nil {
		return nil, NewTransportError(firecrawlProviderName, err)
	}
	if len(raw) > firecrawlMaxResponseBytes {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractErrorMessage(raw, resp.Status)
		if resp.StatusCode == http.StatusForbidden && firecrawlErrorCode(raw) == "UNSUPPORTED_SITE" {
			return nil, NewAPIErrorWithPolicy(firecrawlProviderName, ErrorScopeTarget, false, resp.StatusCode, 0, msg, nil)
		}
		return nil, NewAPIError(
			firecrawlProviderName, resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			msg,
		)
	}
	return raw, nil
}

func firecrawlErrorCode(raw []byte) string {
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	return strings.TrimSpace(body.Code)
}

func errorMessage(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}
