package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	yuanbaoProviderName     = "yuanbao"
	yuanbaoMaxResponseBytes = 8 << 20
)

var yuanbaoTextReplacer = strings.NewReplacer("\uff64", "、", "\uff61", "。")

type Yuanbao struct {
	cfg    config.YuanbaoConfig
	pool   *keypool.Pool
	client *http.Client
}

var (
	_ Searcher  = (*Yuanbao)(nil)
	_ PoolAware = (*Yuanbao)(nil)
)

func NewYuanbao(cfg config.YuanbaoConfig, client *http.Client, maxCooldown time.Duration) *Yuanbao {
	pool := keypool.NewWithOptions(yuanbaoProviderName, cfg.APIKeys, cfg.KeyStrategy, maxCooldown, time.Now)
	pool.ConfigureMonthlyLimit(cfg.MonthlyLimit, keypool.BeijingLocation)
	return &Yuanbao{
		cfg:    cfg,
		pool:   pool,
		client: client,
	}
}

func (y *Yuanbao) Name() string { return yuanbaoProviderName }

func (y *Yuanbao) Configured() bool { return y.cfg.Enabled && y.pool.Len() > 0 }

func (y *Yuanbao) Headroom() (int, int, float64) { return y.pool.Headroom() }

func (y *Yuanbao) ExportKeyState() map[string]state.KeySnapshot { return y.pool.ExportState() }

func (y *Yuanbao) ImportKeyState(saved map[string]state.KeySnapshot) { y.pool.ImportState(saved) }

func (y *Yuanbao) SetOnKeyStateChange(fn func()) { y.pool.SetOnChange(fn) }

func (y *Yuanbao) Status() ProviderStatus {
	healthy, total, ratio := y.Headroom()
	return ProviderStatus{
		Name: y.Name(), Enabled: y.cfg.Enabled, Configured: y.Configured(),
		Supports: []string{"search"}, BaseURL: y.baseURL(), KeyStrategy: y.pool.Strategy(),
		HealthyKeys: healthy, TotalKeys: total, QuotaRatio: math.Round(ratio*1000) / 1000,
		Keys: y.pool.Snapshot(),
	}
}

func (y *Yuanbao) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(y.cfg.BaseURL), "/")
	if base == "" {
		return "https://api.wsa.cloud.tencent.com"
	}
	return base
}

type yuanbaoSearchBody struct {
	Query       string `json:"Query"`
	Mode        int    `json:"Mode,omitempty"`
	Site        string `json:"Site,omitempty"`
	Cnt         int    `json:"Cnt,omitempty"`
	Freshness   string `json:"Freshness,omitempty"`
	NeedContent bool   `json:"NeedContent,omitempty"`
	VersionID   string `json:"VersionID,omitempty"`
	Switch      string `json:"Switch,omitempty"`
}

type yuanbaoResponse struct {
	Pages    []json.RawMessage `json:"Pages"`
	Query    string            `json:"Query"`
	Response *struct {
		Pages []json.RawMessage `json:"Pages"`
		Query string            `json:"Query"`
		Msg   string            `json:"Msg"`
		Error *struct {
			Code    string `json:"Code"`
			Message string `json:"Message"`
		} `json:"Error"`
	} `json:"Response"`
}

type yuanbaoPage struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Passage string `json:"passage"`
	Content string `json:"content"`
	Date    string `json:"date"`
	Site    string `json:"site"`
}

func (y *Yuanbao) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !y.Configured() {
		return nil, errors.New("yuanbao is not configured (set YUANBAO_API_KEY or providers.yuanbao.api_keys)")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, NewRequestError(yuanbaoProviderName, "query is required")
	}
	resultLimit := req.Count
	if resultLimit <= 0 {
		resultLimit = 10
	}
	if resultLimit > 50 {
		resultLimit = 50
	}
	allowedDomains := cleanSearchValues(req.AllowedDomains)
	blockedDomains := cleanSearchValues(req.BlockedDomains)
	if len(allowedDomains) > 20 || len(blockedDomains) > 20 {
		return nil, NewRequestError(yuanbaoProviderName, "Yuanbao supports at most 20 allowed or blocked domains")
	}
	body := yuanbaoSearchBody{Query: query, Cnt: yuanbaoCount(resultLimit), VersionID: y.cfg.VersionID, Switch: y.cfg.Switch}
	if len(allowedDomains) > 0 {
		body.Site = strings.Join(allowedDomains, "|")
	} else if len(blockedDomains) > 0 {
		body.Site = "exclude:" + strings.Join(blockedDomains, "|")
	}
	body.Freshness = yuanbaoFreshness(req)
	return runKeyedPool(ctx, y.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := y.doSearch(ctx, cand.Key, cand.Masked, body, resultLimit, allowedDomains, blockedDomains)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func yuanbaoCount(count int) int {
	switch {
	case count <= 10:
		return 10
	case count <= 20:
		return 20
	case count <= 30:
		return 30
	case count <= 40:
		return 40
	default:
		return 50
	}
}

func yuanbaoFreshness(req SearchRequest) string {
	days := searchRecencyDays(req)
	if days <= 0 {
		return ""
	}
	if days <= 30 {
		return "d" + strconv.Itoa(days)
	}
	months := (days + 29) / 30
	if months <= 12 {
		return "m" + strconv.Itoa(months)
	}
	years := (days + 364) / 365
	if years > 5 {
		years = 5
	}
	return "y" + strconv.Itoa(years)
}

func yuanbaoErrorPolicy(code string) (ErrorScope, bool, int) {
	switch {
	case strings.Contains(code, "RequestLimitExceeded"):
		return ErrorScopeProvider, true, http.StatusTooManyRequests
	case strings.Contains(code, "UnauthorizedOperation"):
		return ErrorScopeProvider, true, http.StatusUnauthorized
	case strings.Contains(code, "InvalidParameter"):
		return ErrorScopeRequest, false, http.StatusBadRequest
	case strings.Contains(code, "ResourceNotFound"):
		return ErrorScopeProvider, true, http.StatusForbidden
	case strings.Contains(code, "InternalError"), strings.Contains(code, "Unavailable"):
		return ErrorScopeProvider, true, http.StatusBadGateway
	default:
		return ErrorScopeProvider, true, http.StatusBadGateway
	}
}

func (y *Yuanbao) doSearch(ctx context.Context, apiKey, keyHint string, body yuanbaoSearchBody, resultLimit int, allowedDomains, blockedDomains []string) (*SearchResponse, error) {
	start := time.Now()
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, NewRequestError(yuanbaoProviderName, "marshal request body", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, y.baseURL()+"/SearchPro", bytes.NewReader(encoded))
	if err != nil {
		return nil, NewRequestError(yuanbaoProviderName, "create request", err)
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := y.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(yuanbaoProviderName, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, yuanbaoMaxResponseBytes+1))
	if err != nil {
		return nil, NewTransportError(yuanbaoProviderName, err)
	}
	if len(raw) > yuanbaoMaxResponseBytes {
		return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
	}
	retryAfter := keypool.ParseRetryAfter(response.Header.Get("Retry-After"), time.Now())
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope yuanbaoResponse
		if json.Unmarshal(raw, &envelope) == nil && envelope.Response != nil && envelope.Response.Error != nil && (envelope.Response.Error.Code != "" || envelope.Response.Error.Message != "") {
			code := envelope.Response.Error.Code
			message := envelope.Response.Error.Message
			if code != "" {
				message = code + ": " + message
			}
			scope, retryable, status := yuanbaoErrorPolicy(code)
			return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, scope, retryable, status, retryAfter, message, nil)
		}
		return nil, NewAPIError(yuanbaoProviderName, response.StatusCode, retryAfter, extractErrorMessage(raw, response.Status))
	}
	var parsed yuanbaoResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "decode search response: "+err.Error(), err)
	}
	pages := parsed.Pages
	if parsed.Response != nil {
		if parsed.Response.Error != nil && (parsed.Response.Error.Code != "" || parsed.Response.Error.Message != "") {
			code := parsed.Response.Error.Code
			message := parsed.Response.Error.Message
			if code != "" {
				message = code + ": " + message
			}
			scope, retryable, status := yuanbaoErrorPolicy(code)
			return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, scope, retryable, status, retryAfter, message, nil)
		}
		if strings.TrimSpace(parsed.Response.Msg) != "" && len(parsed.Response.Pages) == 0 && len(pages) == 0 {
			msg := strings.TrimSpace(parsed.Response.Msg)
			if isYuanbaoNoResultsMessage(msg) {
				return &SearchResponse{Provider: yuanbaoProviderName, KeyHint: keyHint, Query: body.Query, Results: []SearchResult{}, Elapsed: time.Since(start)}, nil
			}
			if isYuanbaoRequestMessage(msg) {
				return nil, NewRequestError(yuanbaoProviderName, "Yuanbao response: "+msg)
			}
			if isYuanbaoRetryableMessage(msg) {
				status := http.StatusServiceUnavailable
				if isYuanbaoRateLimitMessage(msg) {
					status = http.StatusTooManyRequests
				}
				return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, ErrorScopeProvider, true, status, retryAfter, "Yuanbao response: "+msg, nil)
			}
			// An unrecognised human-readable message has no stable retry semantics.
			// Do not cool the current API key or rotate to another key based only on
			// an opaque Msg; keep the response as a non-retryable provider error.
			return nil, NewResponseError(yuanbaoProviderName, "Yuanbao response: "+msg, nil)
		}
		if len(pages) == 0 {
			pages = parsed.Response.Pages
		}
	}
	if len(pages) == 0 {
		return &SearchResponse{Provider: yuanbaoProviderName, KeyHint: keyHint, Query: body.Query, Results: []SearchResult{}, Elapsed: time.Since(start)}, nil
	}
	results := make([]SearchResult, 0, len(pages))
	for _, rawPage := range pages {
		var page yuanbaoPage
		if err := json.Unmarshal(rawPage, &page); err != nil {
			var text string
			if json.Unmarshal(rawPage, &text) == nil {
				_ = json.Unmarshal([]byte(text), &page)
			}
		}
		if strings.TrimSpace(page.URL) == "" {
			continue
		}
		snippet := strings.TrimSpace(page.Passage)
		if snippet == "" {
			snippet = strings.TrimSpace(page.Content)
		}
		results = append(results, SearchResult{
			Title:       normalizeYuanbaoText(page.Title),
			URL:         strings.TrimSpace(page.URL),
			Snippet:     normalizeYuanbaoText(snippet),
			PublishedAt: strings.TrimSpace(page.Date),
			Sources:     []string{yuanbaoProviderName},
		})
	}
	if len(results) == 0 {
		return nil, NewAPIErrorWithPolicy(yuanbaoProviderName, ErrorScopeProvider, false, http.StatusBadGateway, 0, "Yuanbao response has no parseable pages", nil)
	}
	results = filterResultsByDomains(results, allowedDomains, blockedDomains)
	if resultLimit > 0 && len(results) > resultLimit {
		results = results[:resultLimit]
	}
	return &SearchResponse{Provider: yuanbaoProviderName, KeyHint: keyHint, Query: body.Query, Results: results, Elapsed: time.Since(start)}, nil
}

func isYuanbaoNoResultsMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{"no result", "no results", "未找到", "无结果", "没有找到", "暂无结果", "未检索到"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isYuanbaoRequestMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{"black", "sensitive", "invalid", "not allowed", "无权", "权限", "禁止", "不允许", "非法", "敏感", "违规", "参数错误", "请求错误"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isYuanbaoRetryableMessage(message string) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{
		"服务繁忙", "系统繁忙", "稍后再试", "稍后重试", "限流",
		"too many requests", "rate limit", "temporarily unavailable",
		"service unavailable", "internal server error", "request timeout",
		"gateway timeout", "upstream timeout", "timed out", "超时，请", "超时重试",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func isYuanbaoRateLimitMessage(message string) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{"限流", "too many requests", "rate limit"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// normalizeYuanbaoText fixes Tencent Yuanbao upstream halfwidth CJK punctuation
// (U+FF64 ､ -> U+3001 、, U+FF61 ｡ -> U+3002 。) without altering regular text.
func normalizeYuanbaoText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return yuanbaoTextReplacer.Replace(s)
}
