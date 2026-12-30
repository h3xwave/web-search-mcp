package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	doubaoProviderName     = "doubao"
	doubaoMaxResponseBytes = 8 << 20
)

type Doubao struct {
	cfg    config.DoubaoConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher      = (*Doubao)(nil)
	_ ImageSearcher = (*Doubao)(nil)
	_ PoolAware     = (*Doubao)(nil)
)

func NewDoubao(cfg config.DoubaoConfig, client *http.Client, maxCooldown time.Duration) *Doubao {
	pool := keypool.NewWithOptions(doubaoProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now)
	pool.ConfigureMonthlyLimit(cfg.MonthlyLimit, keypool.BeijingLocation)
	return &Doubao{cfg: cfg, pool: pool, client: client}
}

func (d *Doubao) Name() string                                      { return doubaoProviderName }
func (d *Doubao) Configured() bool                                  { return d.cfg.Enabled && d.pool.Len() > 0 }
func (d *Doubao) Headroom() (int, int, float64)                     { return d.pool.Headroom() }
func (d *Doubao) ExportKeyState() map[string]state.KeySnapshot      { return d.pool.ExportState() }
func (d *Doubao) ImportKeyState(saved map[string]state.KeySnapshot) { d.pool.ImportState(saved) }
func (d *Doubao) SetOnKeyStateChange(fn func())                     { d.pool.SetOnChange(fn) }

func (d *Doubao) Status() ProviderStatus {
	healthy, total, ratio := d.Headroom()
	return ProviderStatus{Name: d.Name(), Enabled: d.cfg.Enabled, Configured: d.Configured(), Supports: []string{"search", "image_search"}, BaseURL: d.baseURL(), KeyStrategy: d.pool.Strategy(), HealthyKeys: healthy, TotalKeys: total, QuotaRatio: ratio, Keys: d.pool.Snapshot()}
}

func (d *Doubao) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(d.cfg.BaseURL), "/")
	if base == "" {
		return "https://open.feedcoopapi.com/search_api/web_search"
	}
	return base
}

type doubaoSearchBody struct {
	Query      string `json:"Query"`
	SearchType string `json:"SearchType"`
	Count      int    `json:"Count,omitempty"`
	Filter     struct {
		NeedContent bool   `json:"NeedContent"`
		NeedURL     bool   `json:"NeedUrl"`
		Sites       string `json:"Sites,omitempty"`
		BlockHosts  string `json:"BlockHosts,omitempty"`
		TimeRange   string `json:"TimeRange,omitempty"`
	} `json:"Filter,omitempty"`
	QueryControl struct {
		QueryRewrite bool `json:"QueryRewrite"`
	} `json:"QueryControl,omitempty"`
}

type doubaoImageSearchBody struct {
	Query      string `json:"Query"`
	SearchType string `json:"SearchType"`
	Count      int    `json:"Count,omitempty"`
}

type doubaoResponse struct {
	Result *struct {
		WebResults []struct {
			Title       string `json:"Title"`
			URL         string `json:"Url"`
			Snippet     string `json:"Snippet"`
			Summary     string `json:"Summary"`
			Content     string `json:"Content"`
			PublishTime string `json:"PublishTime"`
		} `json:"WebResults"`
		ImageResults []struct {
			Title    string `json:"Title"`
			SiteName string `json:"SiteName"`
			URL      string `json:"Url"`
			Image    *struct {
				URL      string `json:"Url"`
				Width    int    `json:"Width"`
				Height   int    `json:"Height"`
				Features *struct {
					Description string `json:"Description"`
				} `json:"Features"`
			} `json:"Image"`
		} `json:"ImageResults"`
	} `json:"Result"`
	Response *struct {
		Error *struct {
			CodeN   json.RawMessage `json:"CodeN"`
			Code    string          `json:"Code"`
			Message string          `json:"Message"`
		} `json:"Error"`
	} `json:"ResponseMetadata"`
}

func (d *Doubao) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !d.Configured() {
		return nil, errors.New("doubao is not configured (set DOUBAO_API_KEY or providers.doubao.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(doubaoProviderName, "query is required")
	}
	if len([]rune(q)) > 100 {
		return nil, NewRequestError(doubaoProviderName, "query accepts at most 100 characters")
	}
	sites := cleanSearchValues(req.AllowedDomains)
	blocked := cleanSearchValues(req.BlockedDomains)
	if len(sites) > 20 {
		return nil, NewRequestError(doubaoProviderName, "allowed_domains accepts at most 20 entries")
	}
	if len(blocked) > 5 {
		return nil, NewRequestError(doubaoProviderName, "blocked_domains accepts at most 5 entries")
	}
	body := doubaoSearchBody{Query: q, SearchType: "web", Count: doubaoCount(req.Count)}
	body.Filter.NeedURL = true
	body.Filter.Sites = strings.Join(sites, "|")
	body.Filter.BlockHosts = strings.Join(blocked, "|")
	body.Filter.TimeRange = doubaoTimeRange(req)
	return runKeyedPool(ctx, d.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := d.doSearch(ctx, cand.Key, cand.Masked, body, sites, blocked)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func doubaoCount(n int) int {
	if n <= 0 {
		return 10
	}
	if n > 50 {
		return 50
	}
	return n
}
func doubaoTimeRange(req SearchRequest) string {
	switch strings.ToLower(strings.TrimSpace(req.TimeRange)) {
	case "day":
		return "OneDay"
	case "week":
		return "OneWeek"
	case "month":
		return "OneMonth"
	case "year":
		return "OneYear"
	}
	days := searchRecencyDays(req)
	switch {
	case days <= 0:
		return ""
	case days <= 1:
		return "OneDay"
	case days <= 7:
		return "OneWeek"
	case days <= 31:
		return "OneMonth"
	default:
		return "OneYear"
	}
}

func doubaoErrorCode(codeN json.RawMessage, code string) string {
	var n int
	if err := json.Unmarshal(codeN, &n); err == nil && n != 0 {
		return strconv.Itoa(n)
	}
	var s string
	if err := json.Unmarshal(codeN, &s); err == nil && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(code)
}

func doubaoErrorPolicy(code string) (ErrorScope, bool, int) {
	switch code {
	case "10400", "10402":
		return ErrorScopeRequest, false, http.StatusBadRequest
	case "10403", "700901":
		return ErrorScopeProvider, true, http.StatusUnauthorized
	case "10406", "10408", "10409", "10412":
		return ErrorScopeProvider, true, http.StatusPaymentRequired
	case "700429":
		return ErrorScopeProvider, true, http.StatusTooManyRequests
	case "10500", "10501":
		return ErrorScopeProvider, true, http.StatusBadGateway
	default:
		return ErrorScopeProvider, true, http.StatusBadGateway
	}
}

func (d *Doubao) doSearch(ctx context.Context, key, hint string, body doubaoSearchBody, sites, blocked []string) (*SearchResponse, error) {
	start := time.Now()
	parsed, err := d.doRequest(ctx, key, body)
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(parsed.Result.WebResults))
	for _, item := range parsed.Result.WebResults {
		snip := strings.TrimSpace(item.Summary)
		if snip == "" {
			snip = strings.TrimSpace(item.Snippet)
		}
		if snip == "" {
			snip = strings.TrimSpace(item.Content)
		}
		results = append(results, SearchResult{Title: strings.TrimSpace(item.Title), URL: strings.TrimSpace(item.URL), Snippet: snip, PublishedAt: strings.TrimSpace(item.PublishTime), Sources: []string{doubaoProviderName}})
	}
	results = filterResultsByDomains(results, sites, blocked)
	return &SearchResponse{Provider: doubaoProviderName, KeyHint: hint, Query: body.Query, Results: results, Elapsed: time.Since(start)}, nil
}

// SearchImages executes Doubao's SearchType="image" query (count capped at 5 per upstream limits).
func (d *Doubao) SearchImages(ctx context.Context, req ImageSearchRequest) (*ImageSearchResponse, error) {
	if !d.Configured() {
		return nil, errors.New("doubao is not configured (set DOUBAO_API_KEY or providers.doubao.api_keys)")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(doubaoProviderName, "image query is required")
	}
	if len([]rune(q)) > 100 {
		return nil, NewRequestError(doubaoProviderName, "query accepts at most 100 characters")
	}
	count := req.Count
	if count <= 0 || count > 5 {
		count = 5
	}
	body := doubaoImageSearchBody{Query: q, SearchType: "image", Count: count}
	return runKeyedPool(ctx, d.pool, func(cand keypool.Candidate) (*ImageSearchResponse, time.Duration, error) {
		resp, err := d.doImageSearch(ctx, cand.Key, cand.Masked, body, count)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (d *Doubao) doImageSearch(ctx context.Context, key, hint string, body doubaoImageSearchBody, limit int) (*ImageSearchResponse, error) {
	start := time.Now()
	parsed, err := d.doRequest(ctx, key, body)
	if err != nil {
		return nil, err
	}
	results := make([]ImageResult, 0, len(parsed.Result.ImageResults))
	seen := make(map[string]struct{}, len(parsed.Result.ImageResults))
	for _, item := range parsed.Result.ImageResults {
		if item.Image == nil {
			continue
		}
		imgURL := strings.TrimSpace(item.Image.URL)
		if imgURL == "" {
			continue
		}
		if _, dup := seen[imgURL]; dup {
			continue
		}
		seen[imgURL] = struct{}{}
		title := strings.TrimSpace(item.Title)
		if title == "" && item.Image.Features != nil {
			title = strings.TrimSpace(item.Image.Features.Description)
		}
		results = append(results, ImageResult{
			Title:     title,
			ImageURL:  imgURL,
			SourceURL: strings.TrimSpace(item.URL),
			Width:     item.Image.Width,
			Height:    item.Image.Height,
		})
		if limit > 0 && len(results) >= limit {
			break
		}
	}
	elapsed := time.Since(start)
	return &ImageSearchResponse{
		Provider:  doubaoProviderName,
		KeyHint:   hint,
		Query:     body.Query,
		Results:   results,
		Elapsed:   elapsed,
		ElapsedMs: elapsed.Milliseconds(),
	}, nil
}

func (d *Doubao) doRequest(ctx context.Context, key string, body any) (*doubaoResponse, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, NewRequestError(doubaoProviderName, "marshal request body", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL(), bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(doubaoProviderName, "create request", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(doubaoProviderName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(doubaoProviderName, err)
	}
	if len(raw) > doubaoMaxResponseBytes {
		return nil, NewAPIErrorWithPolicy(doubaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
	}
	retryAfter := keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope doubaoResponse
		if json.Unmarshal(raw, &envelope) == nil && envelope.Response != nil && envelope.Response.Error != nil {
			apiErr := envelope.Response.Error
			code := doubaoErrorCode(apiErr.CodeN, apiErr.Code)
			scope, retryable, status := doubaoErrorPolicy(code)
			message := "Doubao API error"
			if apiErr.Message != "" {
				message = apiErr.Message
			}
			if code != "" {
				message = code + ": " + message
			}
			return nil, NewAPIErrorWithPolicy(doubaoProviderName, scope, retryable, status, retryAfter, message, nil)
		}
		return nil, NewAPIError(doubaoProviderName, resp.StatusCode, retryAfter, extractErrorMessage(raw, resp.Status))
	}
	var parsed doubaoResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIErrorWithPolicy(doubaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "decode search response: "+err.Error(), err)
	}
	if parsed.Response != nil && parsed.Response.Error != nil {
		apiErr := parsed.Response.Error
		code := doubaoErrorCode(apiErr.CodeN, apiErr.Code)
		scope, retryable, status := doubaoErrorPolicy(code)
		message := "Doubao API error"
		if apiErr.Message != "" {
			message = apiErr.Message
		}
		if code != "" {
			message = code + ": " + message
		}
		return nil, NewAPIErrorWithPolicy(doubaoProviderName, scope, retryable, status, retryAfter, message, nil)
	}
	if parsed.Result == nil {
		return nil, NewAPIErrorWithPolicy(doubaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "Doubao response missing Result", nil)
	}
	return &parsed, nil
}
