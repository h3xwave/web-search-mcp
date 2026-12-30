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
	exaProviderName     = "exa"
	exaMaxResponseBytes = 8 << 20
)

// Exa implements Searcher and PoolAware against the Exa Search API.
type Exa struct {
	cfg    config.ExaConfig
	pool   *keypool.Pool
	client *http.Client
	now    func() time.Time
}

var (
	_ Searcher  = (*Exa)(nil)
	_ PoolAware = (*Exa)(nil)
)

// NewExa constructs an Exa search provider with a multi-key pool.
func NewExa(cfg config.ExaConfig, client *http.Client, maxCooldown time.Duration) *Exa {
	now := time.Now
	return &Exa{
		cfg:    cfg,
		pool:   keypool.NewWithOptions(exaProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, now),
		client: client,
		now:    now,
	}
}

func (e *Exa) Name() string { return exaProviderName }

func (e *Exa) Configured() bool { return e.cfg.Enabled && e.pool.Len() > 0 }

func (e *Exa) Headroom() (int, int, float64) { return e.pool.Headroom() }

func (e *Exa) ExportKeyState() map[string]state.KeySnapshot { return e.pool.ExportState() }

func (e *Exa) ImportKeyState(saved map[string]state.KeySnapshot) { e.pool.ImportState(saved) }

func (e *Exa) SetOnKeyStateChange(fn func()) { e.pool.SetOnChange(fn) }

func (e *Exa) Status() ProviderStatus {
	healthy, total, ratio := e.Headroom()
	return ProviderStatus{
		Name:        exaProviderName,
		Enabled:     e.cfg.Enabled,
		Configured:  e.Configured(),
		Supports:    []string{"search"},
		BaseURL:     e.baseURL(),
		KeyStrategy: e.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        e.pool.Snapshot(),
	}
}

func (e *Exa) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(e.cfg.BaseURL), "/")
	if base == "" {
		return "https://api.exa.ai"
	}
	return base
}

type exaSearchBody struct {
	Query              string            `json:"query"`
	Type               string            `json:"type,omitempty"`
	NumResults         int               `json:"numResults,omitempty"`
	IncludeDomains     []string          `json:"includeDomains,omitempty"`
	ExcludeDomains     []string          `json:"excludeDomains,omitempty"`
	StartPublishedDate string            `json:"startPublishedDate,omitempty"`
	Contents           exaSearchContents `json:"contents"`
}

type exaSearchContents struct {
	Highlights bool `json:"highlights"`
}

type exaSearchResponse struct {
	Results []struct {
		Title         string   `json:"title"`
		URL           string   `json:"url"`
		PublishedDate string   `json:"publishedDate"`
		Author        string   `json:"author"`
		Highlights    []string `json:"highlights"`
		Text          string   `json:"text"`
	} `json:"results"`
}

// Search runs an Exa search, rotating over keys in the pool on retryable failures.
func (e *Exa) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !e.Configured() {
		return nil, errors.New("exa is not configured (set EXA_API_KEY or providers.exa.api_keys)")
	}

	candidates, err := e.pool.PickOrder()
	if err != nil {
		return nil, err
	}
	body := e.buildSearchBody(req)

	var lastErr error
	attempted := 0
	defer func() { e.pool.ReleaseUnused(candidates, attempted) }()

	for _, cand := range candidates {
		attempted++
		resp, err := e.doSearch(ctx, cand.Key, cand.Masked, body)
		if err == nil {
			e.pool.RecordSuccess(cand.Index, resp.Elapsed)
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			e.pool.CancelAttempt(cand.Index)
			return nil, ctx.Err()
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if !apiErr.IsRetryable() {
				e.pool.CancelAttempt(cand.Index)
				return nil, err
			}
			// The typed retry policy is authoritative; RecordFailure may still apply
			// its own status-based cooldown (and returns false for some retryable codes).
			_ = e.pool.RecordFailure(cand.Index, apiErr.StatusCode, apiErr.RetryAfter, apiErr.Message)
			continue
		}
		e.pool.RecordFailure(cand.Index, 0, 0, err.Error())
	}
	return nil, lastErr
}

func (e *Exa) buildSearchBody(req SearchRequest) exaSearchBody {
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 100 {
		count = 100
	}
	typ := strings.ToLower(strings.TrimSpace(e.cfg.SearchType))
	if typ == "" {
		typ = "auto"
	}
	body := exaSearchBody{
		Query:          strings.TrimSpace(req.Query),
		Type:           typ,
		NumResults:     count,
		IncludeDomains: cleanSearchValues(req.AllowedDomains),
		ExcludeDomains: cleanSearchValues(req.BlockedDomains),
		Contents:       exaSearchContents{Highlights: true},
	}
	if days := searchRecencyDays(req); days > 0 {
		body.StartPublishedDate = e.now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
	}
	return body
}

func (e *Exa) doSearch(ctx context.Context, apiKey, keyHint string, body exaSearchBody) (*SearchResponse, error) {
	start := time.Now()
	raw, err := e.postJSON(ctx, apiKey, body)
	if err != nil {
		return nil, err
	}
	var parsed exaSearchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewResponseError(exaProviderName, "decode search response: "+err.Error(), err)
	}
	results := make([]SearchResult, 0, len(parsed.Results))
	for _, item := range parsed.Results {
		snippet := strings.TrimSpace(strings.Join(item.Highlights, "\n"))
		if snippet == "" {
			snippet = strings.TrimSpace(item.Text)
		}
		results = append(results, SearchResult{
			Title:       strings.TrimSpace(item.Title),
			URL:         strings.TrimSpace(item.URL),
			Snippet:     snippet,
			PublishedAt: strings.TrimSpace(item.PublishedDate),
			Sources:     []string{exaProviderName},
		})
	}
	return &SearchResponse{
		Provider: exaProviderName,
		KeyHint:  keyHint,
		Query:    strings.TrimSpace(body.Query),
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func (e *Exa) postJSON(ctx context.Context, apiKey string, payload exaSearchBody) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, NewRequestError(exaProviderName, "marshal request body", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL()+"/search", bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(exaProviderName, "create request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, NewTransportError(exaProviderName, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, exaMaxResponseBytes+1))
	if err != nil {
		return nil, NewTransportError(exaProviderName, err)
	}
	if len(raw) > exaMaxResponseBytes {
		return nil, NewAPIErrorWithPolicy(exaProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError(
			exaProviderName,
			resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			extractErrorMessage(raw, resp.Status),
		)
	}
	return raw, nil
}
