package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Keenable implements Searcher, Fetcher, PoolAware, and QuotaSyncer against Keenable's v1 APIs.
type Keenable struct {
	cfg    config.KeenableConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher    = (*Keenable)(nil)
	_ Fetcher     = (*Keenable)(nil)
	_ PoolAware   = (*Keenable)(nil)
	_ QuotaSyncer = (*Keenable)(nil)
)

// NewKeenable constructs a Keenable provider with its own multi-key rotation pool.
func NewKeenable(cfg config.KeenableConfig, client *http.Client) *Keenable {
	return NewKeenableWithCooldown(cfg, client, 60*time.Minute)
}

// NewKeenableWithCooldown constructs a Keenable provider with a custom backoff ceiling.
func NewKeenableWithCooldown(cfg config.KeenableConfig, client *http.Client, maxCooldown time.Duration) *Keenable {
	return &Keenable{
		cfg:    cfg,
		pool:   keypool.NewWithOptions("keenable", cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (k *Keenable) Name() string { return "keenable" }

func (k *Keenable) Configured() bool {
	if !k.cfg.Enabled {
		return false
	}
	return k.pool.Len() > 0 || k.cfg.AllowPublic
}

func (k *Keenable) Headroom() (int, int, float64) {
	if k.pool.Len() == 0 && k.cfg.AllowPublic {
		return 1, 1, 0.6
	}
	return k.pool.Headroom()
}

func (k *Keenable) ExportKeyState() map[string]state.KeySnapshot {
	return k.pool.ExportState()
}

func (k *Keenable) ImportKeyState(saved map[string]state.KeySnapshot) {
	k.pool.ImportState(saved)
}

func (k *Keenable) SetOnKeyStateChange(fn func()) {
	k.pool.SetOnChange(fn)
}

func (k *Keenable) Status() ProviderStatus {
	healthy, total, ratio := k.Headroom()
	return ProviderStatus{
		Name:        "keenable",
		Enabled:     k.cfg.Enabled,
		Configured:  k.Configured(),
		Supports:    []string{"search", "fetch"},
		BaseURL:     k.cfg.BaseURL,
		KeyStrategy: k.pool.Strategy(),
		AllowPublic: k.cfg.AllowPublic,
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        k.pool.Snapshot(),
	}
}

// SyncQuota calls Keenable's free read-only GET /v1/billing endpoint per key to refresh
// available USD balance (free allowance + prepaid balance).
func (k *Keenable) SyncQuota(ctx context.Context) error {
	keys := k.pool.KeysForSync()
	if len(keys) == 0 {
		return nil
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		firstEr error
	)
	sem := make(chan struct{}, 4)

	for _, c := range keys {
		wg.Add(1)
		go func(cand keypool.Candidate) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			q, err := k.fetchBilling(ctx, cand.Key)
			if err != nil {
				mu.Lock()
				if firstEr == nil {
					firstEr = err
				}
				mu.Unlock()
				return
			}
			k.pool.UpdateQuota(cand.Index, q)
		}(c)
	}
	wg.Wait()
	return firstEr
}

type keenableBillingResp struct {
	Object  string `json:"object"`
	Account *struct {
		Balance struct {
			Available struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
			} `json:"available"`
		} `json:"balance"`
	} `json:"account"`
}

func (k *Keenable) fetchBilling(ctx context.Context, apiKey string) (keypool.QuotaInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.cfg.BaseURL+"/v1/billing", nil)
	if err != nil {
		return keypool.QuotaInfo{}, NewRequestError("keenable", "create billing request", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Keenable-Title", k.cfg.AppTitle)
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := k.client.Do(req)
	if err != nil {
		return keypool.QuotaInfo{}, NewTransportError("keenable", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return keypool.QuotaInfo{}, NewTransportError("keenable", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return keypool.QuotaInfo{}, NewAPIError("keenable", resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(raw, resp.Status))
	}
	var parsed keenableBillingResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return keypool.QuotaInfo{}, &APIError{Provider: "keenable", Scope: ErrorScopeProvider, Message: "decode billing response: " + err.Error(), Cause: err}
	}
	if parsed.Account == nil {
		return keypool.QuotaInfo{SyncedAt: time.Now()}, nil
	}
	return keypool.QuotaInfo{
		BalanceUSD:   parsed.Account.Balance.Available.Amount,
		BalanceKnown: true,
		SyncedAt:     time.Now(),
	}, nil
}

type keenableSearchBody struct {
	Query          string   `json:"query"`
	Mode           string   `json:"mode,omitempty"`
	Site           string   `json:"site,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	PublishedAfter string   `json:"published_after,omitempty"`
	MaxResults     int      `json:"max_results,omitempty"`
}

type keenableSearchResp struct {
	Query   string `json:"query"`
	Mode    string `json:"mode"`
	Results []struct {
		Title       string `json:"title"`
		URL         string `json:"url"`
		Snippet     string `json:"snippet"`
		Description string `json:"description"`
		PublishedAt string `json:"published_at"`
	} `json:"results"`
}

type keenableFetchBody struct {
	URLs      []string               `json:"urls"`
	Content   *keenableFetchContent  `json:"content,omitempty"`
	Retrieval *keenableFetchRetrieve `json:"retrieval,omitempty"`
}

type keenableFetchContent struct {
	MaxChars int    `json:"max_chars,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
}

type keenableFetchRetrieve struct {
	MaxAgeHours *float64 `json:"max_age_hours,omitempty"`
}

type keenableFetchResp struct {
	Status  string `json:"status"`
	Results []struct {
		URL        string `json:"url"`
		Title      string `json:"title"`
		Content    string `json:"content"`
		Status     string `json:"status"`
		TotalChars int    `json:"total_chars"`
		Truncated  bool   `json:"truncated"`
		Stale      bool   `json:"stale"`
		Error      *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"results"`
}

func (k *Keenable) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !k.Configured() {
		return nil, errors.New("keenable is not configured (set KEENABLE_API_KEY or providers.keenable.api_keys)")
	}

	body := buildKeenableSearchBody(req, k.cfg.SearchMode)

	if k.pool.Len() == 0 && k.cfg.AllowPublic {
		body.Mode = ""
		return k.doSearch(ctx, k.cfg.BaseURL+"/v1/search/public", "", "public", body)
	}

	candidates, err := k.pool.PickOrder()
	if err != nil {
		return nil, err
	}

	var lastErr error
	attempted := 0
	defer func() { k.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := k.doSearch(ctx, k.cfg.BaseURL+"/v1/search", cand.Key, cand.Masked, body)
		if err == nil {
			k.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			retryable := k.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			if !retryable {
				return nil, err
			}
			continue
		}
		if ctx.Err() != nil {
			k.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		k.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (k *Keenable) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if !k.Configured() {
		return nil, errors.New("keenable is not configured (set KEENABLE_API_KEY or providers.keenable.api_keys)")
	}

	body := keenableFetchBody{
		URLs: []string{req.URL},
	}
	if req.MaxChars > 0 || strings.TrimSpace(req.Prompt) != "" {
		body.Content = &keenableFetchContent{
			MaxChars: req.MaxChars,
			Prompt:   strings.TrimSpace(req.Prompt),
		}
	}
	if req.MaxAgeHours != nil {
		body.Retrieval = &keenableFetchRetrieve{MaxAgeHours: req.MaxAgeHours}
	}

	if k.pool.Len() == 0 && k.cfg.AllowPublic {
		return k.doFetch(ctx, k.cfg.BaseURL+"/v1/fetch/public", "", "public", req.URL, body)
	}

	candidates, err := k.pool.PickOrder()
	if err != nil {
		return nil, err
	}

	var lastErr error
	attempted := 0
	defer func() { k.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := k.doFetch(ctx, k.cfg.BaseURL+"/v1/fetch", cand.Key, cand.Masked, req.URL, body)
		if err == nil {
			k.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			retryable := k.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			if !retryable {
				return nil, err
			}
			continue
		}
		if ctx.Err() != nil {
			k.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		k.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (k *Keenable) doSearch(ctx context.Context, endpoint, apiKey, keyHint string, body keenableSearchBody) (*SearchResponse, error) {
	start := time.Now()
	raw, err := k.postJSON(ctx, endpoint, apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed keenableSearchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &APIError{Provider: "keenable", Scope: ErrorScopeProvider, Message: "decode search response: " + err.Error(), Cause: err}
	}
	results := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		snippet := strings.TrimSpace(r.Snippet)
		if snippet == "" {
			snippet = strings.TrimSpace(r.Description)
		}
		results = append(results, SearchResult{
			Title:       strings.TrimSpace(r.Title),
			URL:         strings.TrimSpace(r.URL),
			Snippet:     snippet,
			PublishedAt: strings.TrimSpace(r.PublishedAt),
			Sources:     []string{"keenable"},
		})
	}
	return &SearchResponse{
		Provider: "keenable",
		KeyHint:  keyHint,
		Query:    body.Query,
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func (k *Keenable) doFetch(ctx context.Context, endpoint, apiKey, keyHint, targetURL string, body keenableFetchBody) (*FetchResponse, error) {
	start := time.Now()
	raw, err := k.postJSON(ctx, endpoint, apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed keenableFetchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &APIError{Provider: "keenable", Scope: ErrorScopeProvider, Message: "decode fetch response: " + err.Error(), Cause: err}
	}
	if len(parsed.Results) == 0 {
		return nil, &APIError{Provider: "keenable", StatusCode: http.StatusBadRequest, Message: "empty results array"}
	}
	item := parsed.Results[0]
	if item.Error != nil {
		msg := strings.TrimSpace(item.Error.Message)
		if item.Error.Code != "" {
			msg = item.Error.Code + ": " + msg
		}
		return nil, &APIError{Provider: "keenable", StatusCode: http.StatusBadRequest, Message: msg}
	}
	content := strings.TrimSpace(item.Content)
	if content == "" {
		return nil, &APIError{Provider: "keenable", StatusCode: http.StatusBadRequest, Message: "fetched page returned empty content"}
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
		Provider: "keenable",
		KeyHint:  keyHint,
		URL:      finalURL,
		Title:    title,
		Content:  content,
		Elapsed:  time.Since(start),
	}, nil
}

func (k *Keenable) postJSON(ctx context.Context, endpoint, apiKey string, payload any) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError("keenable", "marshal request body: "+err.Error())
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError("keenable", "create request: "+err.Error())
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-Keenable-Title", k.cfg.AppTitle)
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := k.client.Do(httpReq)
	if err != nil {
		return nil, NewTransportError("keenable", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, NewTransportError("keenable", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	return nil, NewAPIError("keenable", resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(raw, resp.Status))
}

func buildKeenableSearchBody(req SearchRequest, defaultMode string) keenableSearchBody {
	query := strings.TrimSpace(req.Query)
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = defaultMode
	}

	b := keenableSearchBody{
		Query:          query,
		Mode:           mode,
		ExcludeDomains: req.BlockedDomains,
		MaxResults:     req.Count,
	}

	if len(req.AllowedDomains) == 1 {
		b.Site = strings.TrimSpace(req.AllowedDomains[0])
	} else if len(req.AllowedDomains) > 1 {
		ops := make([]string, 0, len(req.AllowedDomains))
		for _, d := range req.AllowedDomains {
			d = strings.TrimSpace(d)
			if d != "" {
				ops = append(ops, "site:"+d)
			}
		}
		if len(ops) > 0 {
			b.Query = query + " (" + strings.Join(ops, " OR ") + ")"
		}
	}

	if req.RecencyDays > 0 {
		b.PublishedAfter = fmt.Sprintf("%dd", req.RecencyDays)
	} else if tr := strings.ToLower(strings.TrimSpace(req.TimeRange)); tr != "" {
		switch tr {
		case "day", "d":
			b.PublishedAfter = "1d"
		case "week", "w":
			b.PublishedAfter = "7d"
		case "month", "m":
			b.PublishedAfter = "30d"
		case "year", "y":
			b.PublishedAfter = "365d"
		}
	}

	return b
}

func extractErrorMessage(body []byte, fallback string) string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
		if msg, ok := parsed["message"].(string); ok && msg != "" {
			return msg
		}
		if msg, ok := parsed["error"].(string); ok && msg != "" {
			return msg
		}
		if detail, ok := parsed["detail"].(map[string]any); ok {
			if msg, ok := detail["error"].(string); ok && msg != "" {
				return msg
			}
		}
		if detail, ok := parsed["detail"].(string); ok && detail != "" {
			return detail
		}
	}
	s := strings.TrimSpace(string(body))
	if s != "" {
		if len(s) > 240 {
			s = s[:240] + "..."
		}
		return s
	}
	return fallback
}
