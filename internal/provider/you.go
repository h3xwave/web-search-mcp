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
	youProviderName     = "you"
	youMaxResponseBytes = 8 << 20
)

// You implements Searcher and PoolAware against the You.com Web Search API.
type You struct {
	cfg    config.YouConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher  = (*You)(nil)
	_ PoolAware = (*You)(nil)
)

// NewYou constructs a You.com search provider with a multi-key pool.
func NewYou(cfg config.YouConfig, client *http.Client, maxCooldown time.Duration) *You {
	return &You{
		cfg:    cfg,
		pool:   keypool.NewWithOptions(youProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now),
		client: client,
	}
}

func (y *You) Name() string { return youProviderName }

func (y *You) Configured() bool { return y.cfg.Enabled && y.pool.Len() > 0 }

func (y *You) Headroom() (int, int, float64) { return y.pool.Headroom() }

func (y *You) ExportKeyState() map[string]state.KeySnapshot { return y.pool.ExportState() }

func (y *You) ImportKeyState(saved map[string]state.KeySnapshot) { y.pool.ImportState(saved) }

func (y *You) SetOnKeyStateChange(fn func()) { y.pool.SetOnChange(fn) }

func (y *You) Status() ProviderStatus {
	healthy, total, ratio := y.Headroom()
	return ProviderStatus{
		Name:        youProviderName,
		Enabled:     y.cfg.Enabled,
		Configured:  y.Configured(),
		Supports:    []string{"search"},
		BaseURL:     y.baseURL(),
		KeyStrategy: y.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        y.pool.Snapshot(),
	}
}

func (y *You) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(y.cfg.BaseURL), "/")
	if base == "" {
		return "https://ydc-index.io"
	}
	return base
}

type youSearchBody struct {
	Query          string   `json:"query"`
	Count          int      `json:"count,omitempty"`
	Freshness      string   `json:"freshness,omitempty"`
	Country        string   `json:"country,omitempty"`
	Language       string   `json:"language,omitempty"`
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	SafeSearch     string   `json:"safesearch,omitempty"`
}

type youSearchResponse struct {
	Results struct {
		Web []struct {
			URL         string   `json:"url"`
			Title       string   `json:"title"`
			Description string   `json:"description"`
			Snippets    []string `json:"snippets"`
			PageAge     string   `json:"page_age"`
			Contents    *struct {
				Highlights []string `json:"highlights"`
			} `json:"contents"`
		} `json:"web"`
	} `json:"results"`
	Metadata struct {
		SearchUUID string `json:"search_uuid"`
		Query      string `json:"query"`
	} `json:"metadata"`
}

// Search runs a You.com search, rotating over keys in the pool on retryable failures.
func (y *You) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !y.Configured() {
		return nil, errors.New("you is not configured (set YOU_API_KEY/YDC_API_KEY or providers.you.api_keys)")
	}

	candidates, err := y.pool.PickOrder()
	if err != nil {
		return nil, err
	}
	body := y.buildSearchBody(req)
	// The You.com API rejects requests that combine include_domains and
	// exclude_domains. When both are present we send the allowlist and apply
	// the denylist locally after the response arrives.
	var localBlocked []string
	if len(body.IncludeDomains) > 0 && len(body.ExcludeDomains) > 0 {
		localBlocked = body.ExcludeDomains
		body.ExcludeDomains = nil
	}

	var lastErr error
	attempted := 0
	defer func() { y.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := y.doSearch(ctx, cand.Key, cand.Masked, body, localBlocked)
		if err == nil {
			y.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			y.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if !apiErr.IsRetryable() {
				y.pool.CancelAttempt(cand.Index)
				return nil, err
			}
			_ = y.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			continue
		}
		y.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (y *You) buildSearchBody(req SearchRequest) youSearchBody {
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 100 {
		count = 100
	}
	body := youSearchBody{
		Query:      strings.TrimSpace(req.Query),
		Count:      count,
		Freshness:  normalizeTavilyTimeRange(req.TimeRange, req.RecencyDays),
		Country:    strings.ToUpper(strings.TrimSpace(y.cfg.Country)),
		Language:   strings.ToUpper(strings.TrimSpace(y.cfg.Language)),
		SafeSearch: strings.ToLower(strings.TrimSpace(y.cfg.SafeSearch)),
	}
	if body.SafeSearch == "" {
		body.SafeSearch = "moderate"
	}
	body.IncludeDomains = cleanSearchValues(req.AllowedDomains)
	body.ExcludeDomains = cleanSearchValues(req.BlockedDomains)
	return body
}

func (y *You) doSearch(ctx context.Context, apiKey, keyHint string, body youSearchBody, localBlocked []string) (*SearchResponse, error) {
	start := time.Now()
	raw, err := y.postJSON(ctx, apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed youSearchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewResponseError(youProviderName, "decode search response: "+err.Error(), err)
	}
	results := make([]SearchResult, 0, len(parsed.Results.Web))
	for _, item := range parsed.Results.Web {
		if len(localBlocked) > 0 && hostMatchesAnyDomain(item.URL, localBlocked) {
			continue
		}
		snippet := strings.TrimSpace(item.Description)
		if snippet == "" {
			snippet = strings.TrimSpace(strings.Join(item.Snippets, "\n"))
		}
		if snippet == "" && item.Contents != nil {
			snippet = strings.TrimSpace(strings.Join(item.Contents.Highlights, "\n"))
		}
		results = append(results, SearchResult{
			Title:       strings.TrimSpace(item.Title),
			URL:         strings.TrimSpace(item.URL),
			Snippet:     snippet,
			PublishedAt: strings.TrimSpace(item.PageAge),
			Sources:     []string{youProviderName},
		})
	}
	return &SearchResponse{
		Provider: youProviderName,
		KeyHint:  keyHint,
		Query:    strings.TrimSpace(body.Query),
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func (y *You) postJSON(ctx context.Context, apiKey string, payload youSearchBody) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError(youProviderName, "marshal request body", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, y.baseURL()+"/v1/search", bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(youProviderName, "create request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", apiKey)

	resp, err := y.client.Do(req)
	if err != nil {
		return nil, NewTransportError(youProviderName, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, youMaxResponseBytes+1))
	if err != nil {
		return nil, NewTransportError(youProviderName, err)
	}
	if len(raw) > youMaxResponseBytes {
		return nil, NewAPIErrorWithPolicy(youProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError(
			youProviderName,
			resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			extractErrorMessage(raw, resp.Status),
		)
	}
	return raw, nil
}
