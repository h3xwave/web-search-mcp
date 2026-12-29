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
	"sync"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

// Tavily implements Searcher, Fetcher, PoolAware, and QuotaSyncer against Tavily's APIs.
type Tavily struct {
	cfg    config.TavilyConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher    = (*Tavily)(nil)
	_ Fetcher     = (*Tavily)(nil)
	_ PoolAware   = (*Tavily)(nil)
	_ QuotaSyncer = (*Tavily)(nil)
)

// NewTavily constructs a Tavily provider with its own multi-key rotation pool.
func NewTavily(cfg config.TavilyConfig, client *http.Client) *Tavily {
	return NewTavilyWithCooldown(cfg, client, 60*time.Minute)
}

// NewTavilyWithCooldown constructs a Tavily provider with a custom backoff ceiling.
func NewTavilyWithCooldown(cfg config.TavilyConfig, client *http.Client, maxCooldown time.Duration) *Tavily {
	return &Tavily{
		cfg:    cfg,
		pool:   keypool.NewWithOptions("tavily", cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (t *Tavily) Name() string { return "tavily" }

func (t *Tavily) Configured() bool {
	return t.cfg.Enabled && t.pool.Len() > 0
}

func (t *Tavily) Headroom() (int, int, float64) {
	return t.pool.Headroom()
}

func (t *Tavily) ExportKeyState() map[string]state.KeySnapshot {
	return t.pool.ExportState()
}

func (t *Tavily) ImportKeyState(saved map[string]state.KeySnapshot) {
	t.pool.ImportState(saved)
}

func (t *Tavily) SetOnKeyStateChange(fn func()) {
	t.pool.SetOnChange(fn)
}

func (t *Tavily) Status() ProviderStatus {
	healthy, total, ratio := t.Headroom()
	return ProviderStatus{
		Name:        "tavily",
		Enabled:     t.cfg.Enabled,
		Configured:  t.Configured(),
		Supports:    []string{"search", "fetch"},
		BaseURL:     t.cfg.BaseURL,
		KeyStrategy: t.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        t.pool.Snapshot(),
	}
}

// SyncQuota calls Tavily's free read-only GET /usage endpoint concurrently for every
// configured key so smart/least_used pools automatically drain lower-used keys first
// and skip exhausted keys before hitting HTTP 432.
func (t *Tavily) SyncQuota(ctx context.Context) error {
	keys := t.pool.KeysForSync()
	if len(keys) == 0 {
		return nil
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		firstEr error
	)
	sem := make(chan struct{}, 5)

	for _, c := range keys {
		wg.Add(1)
		go func(cand keypool.Candidate) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			q, err := t.fetchUsage(ctx, cand.Key)
			if err != nil {
				mu.Lock()
				if firstEr == nil {
					firstEr = err
				}
				mu.Unlock()
				return
			}
			t.pool.UpdateQuota(cand.Index, q)
		}(c)
	}
	wg.Wait()
	return firstEr
}

type tavilyUsageResp struct {
	Key struct {
		Usage int64  `json:"usage"`
		Limit *int64 `json:"limit"`
	} `json:"key"`
	Account struct {
		CurrentPlan string `json:"current_plan"`
		PlanUsage   int64  `json:"plan_usage"`
		PlanLimit   int64  `json:"plan_limit"`
	} `json:"account"`
}

func (t *Tavily) fetchUsage(ctx context.Context, apiKey string) (keypool.QuotaInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.cfg.BaseURL+"/usage", nil)
	if err != nil {
		return keypool.QuotaInfo{}, NewRequestError("tavily", "create usage request", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := t.client.Do(req)
	if err != nil {
		return keypool.QuotaInfo{}, NewTransportError("tavily", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return keypool.QuotaInfo{}, NewTransportError("tavily", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return keypool.QuotaInfo{}, NewAPIError("tavily", resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(raw, resp.Status))
	}
	var parsed tavilyUsageResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return keypool.QuotaInfo{}, &APIError{Provider: "tavily", Scope: ErrorScopeProvider, Message: "decode usage response: " + err.Error(), Cause: err}
	}

	used := parsed.Account.PlanUsage
	limit := parsed.Account.PlanLimit
	if parsed.Key.Limit != nil && *parsed.Key.Limit > 0 {
		// Use whichever remaining allowance is tighter between per-key cap and account plan cap.
		keyRem := *parsed.Key.Limit - parsed.Key.Usage
		planRem := parsed.Account.PlanLimit - parsed.Account.PlanUsage
		if limit <= 0 || keyRem < planRem {
			used = parsed.Key.Usage
			limit = *parsed.Key.Limit
		}
	} else if limit <= 0 && parsed.Key.Usage > 0 {
		used = parsed.Key.Usage
	}

	return keypool.QuotaInfo{
		Used:       used,
		Limit:      limit,
		QuotaKnown: limit > 0,
		Plan:       parsed.Account.CurrentPlan,
		SyncedAt:   time.Now(),
	}, nil
}

type tavilySearchBody struct {
	Query                string   `json:"query"`
	SearchDepth          string   `json:"search_depth,omitempty"`
	AutoParameters       bool     `json:"auto_parameters,omitempty"`
	MaxResults           int      `json:"max_results,omitempty"`
	IncludeDomains       []string `json:"include_domains,omitempty"`
	ExcludeDomains       []string `json:"exclude_domains,omitempty"`
	TimeRange            string   `json:"time_range,omitempty"`
	IncludePublishedDate bool     `json:"include_published_date,omitempty"`
}

type tavilySearchResp struct {
	Query   string `json:"query"`
	Results []struct {
		Title         string  `json:"title"`
		URL           string  `json:"url"`
		Content       string  `json:"content"`
		Score         float64 `json:"score"`
		PublishedDate string  `json:"published_date"`
	} `json:"results"`
}

type tavilyExtractBody struct {
	URLs            []string `json:"urls"`
	Query           string   `json:"query,omitempty"`
	ChunksPerSource int      `json:"chunks_per_source,omitempty"`
	ExtractDepth    string   `json:"extract_depth,omitempty"`
	Format          string   `json:"format,omitempty"`
}

type tavilyExtractResp struct {
	Results []struct {
		URL        string `json:"url"`
		Title      string `json:"title"`
		RawContent string `json:"raw_content"`
	} `json:"results"`
	FailedResults []struct {
		URL   string `json:"url"`
		Error string `json:"error"`
	} `json:"failed_results"`
}

func (t *Tavily) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !t.Configured() {
		return nil, errors.New("tavily is not configured (set TAVILY_API_KEY or providers.tavily.api_keys)")
	}

	candidates, err := t.pool.PickOrder()
	if err != nil {
		return nil, err
	}

	body := buildTavilySearchBody(req, t.cfg.SearchDepth)

	var lastErr error
	attempted := 0
	defer func() { t.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := t.doSearch(ctx, cand.Key, cand.Masked, body)
		if err == nil {
			t.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			retryable := t.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			if !retryable {
				return nil, err
			}
			continue
		}
		if ctx.Err() != nil {
			t.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		t.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (t *Tavily) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if !t.Configured() {
		return nil, errors.New("tavily is not configured (set TAVILY_API_KEY or providers.tavily.api_keys)")
	}

	candidates, err := t.pool.PickOrder()
	if err != nil {
		return nil, err
	}

	depth := strings.ToLower(strings.TrimSpace(req.ExtractDepth))
	if depth == "" {
		depth = t.cfg.ExtractDepth
	}
	body := tavilyExtractBody{
		URLs:         []string{req.URL},
		ExtractDepth: depth,
		Format:       "markdown",
	}
	if q := strings.TrimSpace(req.Prompt); q != "" {
		body.Query = q
		body.ChunksPerSource = 5
	}

	var lastErr error
	attempted := 0
	defer func() { t.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := t.doExtract(ctx, cand.Key, cand.Masked, req.URL, body)
		if err == nil {
			t.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			retryable := t.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			if !retryable {
				return nil, err
			}
			continue
		}
		if ctx.Err() != nil {
			t.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		t.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (t *Tavily) doSearch(ctx context.Context, apiKey, keyHint string, body tavilySearchBody) (*SearchResponse, error) {
	start := time.Now()
	raw, err := t.postJSON(ctx, t.cfg.BaseURL+"/search", apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed tavilySearchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &APIError{Provider: "tavily", Scope: ErrorScopeProvider, Message: "decode search response: " + err.Error(), Cause: err}
	}
	results := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		results = append(results, SearchResult{
			Title:       strings.TrimSpace(r.Title),
			URL:         strings.TrimSpace(r.URL),
			Snippet:     strings.TrimSpace(r.Content),
			PublishedAt: strings.TrimSpace(r.PublishedDate),
			Sources:     []string{"tavily"},
		})
	}
	return &SearchResponse{
		Provider: "tavily",
		KeyHint:  keyHint,
		Query:    body.Query,
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func (t *Tavily) doExtract(ctx context.Context, apiKey, keyHint, targetURL string, body tavilyExtractBody) (*FetchResponse, error) {
	start := time.Now()
	raw, err := t.postJSON(ctx, t.cfg.BaseURL+"/extract", apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed tavilyExtractResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &APIError{Provider: "tavily", Scope: ErrorScopeProvider, Message: "decode extract response: " + err.Error(), Cause: err}
	}
	if len(parsed.Results) == 0 {
		msg := "no extracted content returned"
		if len(parsed.FailedResults) > 0 && parsed.FailedResults[0].Error != "" {
			msg = parsed.FailedResults[0].Error
		}
		return nil, &APIError{Provider: "tavily", StatusCode: http.StatusBadRequest, Message: msg}
	}
	item := parsed.Results[0]
	content := strings.TrimSpace(item.RawContent)
	if content == "" {
		return nil, &APIError{Provider: "tavily", StatusCode: http.StatusBadRequest, Message: "extracted content was empty"}
	}
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = ExtractMarkdownTitle(content)
	}
	finalURL := strings.TrimSpace(item.URL)
	if finalURL == "" {
		finalURL = targetURL
	}
	return &FetchResponse{
		Provider: "tavily",
		KeyHint:  keyHint,
		URL:      finalURL,
		Title:    title,
		Content:  content,
		Elapsed:  time.Since(start),
	}, nil
}

func (t *Tavily) postJSON(ctx context.Context, endpoint, apiKey string, payload any) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError("tavily", "marshal request body: "+err.Error())
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError("tavily", "create request: "+err.Error())
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := t.client.Do(httpReq)
	if err != nil {
		return nil, NewTransportError("tavily", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, NewTransportError("tavily", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	return nil, NewAPIError("tavily", resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(raw, resp.Status))
}

func buildTavilySearchBody(req SearchRequest, defaultDepth string) tavilySearchBody {
	depth := strings.ToLower(strings.TrimSpace(req.SearchDepth))
	if depth == "" {
		depth = defaultDepth
	}
	b := tavilySearchBody{
		Query:                strings.TrimSpace(req.Query),
		MaxResults:           req.Count,
		IncludeDomains:       req.AllowedDomains,
		ExcludeDomains:       req.BlockedDomains,
		IncludePublishedDate: true,
	}
	if depth == "auto" {
		b.AutoParameters = true
	} else {
		b.SearchDepth = depth
	}

	if tr := normalizeTavilyTimeRange(req.TimeRange, req.RecencyDays); tr != "" {
		b.TimeRange = tr
	}
	return b
}

func normalizeTavilyTimeRange(tr string, recencyDays int) string {
	switch strings.ToLower(strings.TrimSpace(tr)) {
	case "day", "d":
		return "day"
	case "week", "w":
		return "week"
	case "month", "m":
		return "month"
	case "year", "y":
		return "year"
	}
	if recencyDays <= 0 {
		return ""
	}
	switch {
	case recencyDays <= 1:
		return "day"
	case recencyDays <= 7:
		return "week"
	case recencyDays <= 31:
		return "month"
	default:
		return "year"
	}
}
