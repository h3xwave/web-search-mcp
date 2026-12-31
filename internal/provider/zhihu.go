package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	zhihuSiteProviderName   = "zhihu"
	zhihuGlobalProviderName = "zhihu_global"
	zhihuSiteSearchPath     = "/api/v1/content/zhihu_search"
	zhihuGlobalSearchPath   = "/api/v1/content/global_search"
	zhihuQuotaPath          = "/api/v1/quota"
	zhihuSiteMaxResults     = 10
	zhihuGlobalMaxResults   = 20
	zhihuMaxResponseBytes   = 8 << 20
)

var zhihuHighlightTag = regexp.MustCompile(`(?i)</?em>`)

type zhihuScope int

const (
	zhihuScopeSite zhihuScope = iota
	zhihuScopeGlobal
)

// Zhihu implements Searcher, PoolAware, and QuotaSyncer against the Zhihu open platform.
// Two instances share one config: "zhihu" uses zhihu_search (site content) and
// "zhihu_global" uses global_search (web-wide content).
type Zhihu struct {
	cfg    config.ZhihuConfig
	scope  zhihuScope
	pool   *keypool.Pool
	client *http.Client
	now    func() time.Time
}

var (
	_ Searcher    = (*Zhihu)(nil)
	_ PoolAware   = (*Zhihu)(nil)
	_ QuotaSyncer = (*Zhihu)(nil)
)

// NewZhihu constructs the Zhihu site-search provider (zhihu_search).
func NewZhihu(cfg config.ZhihuConfig, client *http.Client, maxCooldown time.Duration) *Zhihu {
	return newZhihu(cfg, client, maxCooldown, zhihuScopeSite)
}

// NewZhihuGlobal constructs the Zhihu web-wide search provider (global_search).
func NewZhihuGlobal(cfg config.ZhihuConfig, client *http.Client, maxCooldown time.Duration) *Zhihu {
	return newZhihu(cfg, client, maxCooldown, zhihuScopeGlobal)
}

func newZhihu(cfg config.ZhihuConfig, client *http.Client, maxCooldown time.Duration, scope zhihuScope) *Zhihu {
	name := zhihuSiteProviderName
	if scope == zhihuScopeGlobal {
		name = zhihuGlobalProviderName
	}
	z := &Zhihu{
		cfg:    cfg,
		scope:  scope,
		client: client,
		now:    time.Now,
	}
	z.pool = keypool.NewWithOptions(name, cfg.Secrets(), cfg.KeyStrategy, maxCooldown, func() time.Time {
		return z.now()
	})
	return z
}

func (z *Zhihu) Name() string {
	if z.scope == zhihuScopeGlobal {
		return zhihuGlobalProviderName
	}
	return zhihuSiteProviderName
}

func (z *Zhihu) Configured() bool {
	return z.cfg.Enabled && z.pool.Len() > 0
}

func (z *Zhihu) Headroom() (int, int, float64) {
	return z.pool.Headroom()
}

func (z *Zhihu) ExportKeyState() map[string]state.KeySnapshot {
	return z.pool.ExportState()
}

func (z *Zhihu) ImportKeyState(saved map[string]state.KeySnapshot) {
	z.pool.ImportState(saved)
}

func (z *Zhihu) SetOnKeyStateChange(fn func()) {
	z.pool.SetOnChange(fn)
}

func (z *Zhihu) Status() ProviderStatus {
	healthy, total, ratio := z.Headroom()
	return ProviderStatus{
		Name:        z.Name(),
		Enabled:     z.cfg.Enabled,
		Configured:  z.Configured(),
		Supports:    []string{"search"},
		BaseURL:     z.cfg.BaseURL,
		KeyStrategy: z.pool.Strategy(),
		HealthyKeys: healthy,
		TotalKeys:   total,
		QuotaRatio:  math.Round(ratio*1000) / 1000,
		Keys:        z.pool.Snapshot(),
	}
}

func (z *Zhihu) apiID() string {
	if z.scope == zhihuScopeGlobal {
		return "global_search"
	}
	return "zhihu_search"
}

func (z *Zhihu) searchPath() string {
	if z.scope == zhihuScopeGlobal {
		return zhihuGlobalSearchPath
	}
	return zhihuSiteSearchPath
}

// SyncQuota calls the free read-only GET /api/v1/quota endpoint per Access Secret and
// stores the daily quota for this provider's API ID on each key slot.
func (z *Zhihu) SyncQuota(ctx context.Context) error {
	keys := z.pool.KeysForSync()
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

			q, err := z.fetchQuota(ctx, cand.Key)
			if err != nil {
				mu.Lock()
				if firstEr == nil {
					firstEr = err
				}
				mu.Unlock()
				return
			}
			z.pool.UpdateQuota(cand.Index, q)
		}(c)
	}
	wg.Wait()
	return firstEr
}

type zhihuQuotaResponse struct {
	Code    int    `json:"Code"`
	Message string `json:"Message"`
	Data    []struct {
		APIID          string `json:"APIID"`
		APIName        string `json:"APIName"`
		TotalQuota     int64  `json:"TotalQuota"`
		TotalUsed      int64  `json:"TotalUsed"`
		RemainingQuota int64  `json:"RemainingQuota"`
	} `json:"Data"`
}

func (z *Zhihu) fetchQuota(ctx context.Context, accessSecret string) (keypool.QuotaInfo, error) {
	params := url.Values{}
	params.Set("APIIDs", z.apiID())
	raw, err := z.getJSON(ctx, zhihuQuotaPath, params, accessSecret)
	if err != nil {
		return keypool.QuotaInfo{}, err
	}
	var parsed zhihuQuotaResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return keypool.QuotaInfo{}, fmt.Errorf("zhihu decode quota response: %w", err)
	}
	if parsed.Code != 0 {
		return keypool.QuotaInfo{}, zhihuAPIError(z.Name(), parsed.Code, parsed.Message)
	}
	for _, item := range parsed.Data {
		if item.APIID != z.apiID() {
			continue
		}
		return keypool.QuotaInfo{
			Used:       item.TotalUsed,
			Limit:      item.TotalQuota,
			QuotaKnown: true,
			// This endpoint exposes the daily free allowance only; paid balance may
			// still be usable after it reaches zero, so do not hard-exhaust the key.
			Soft:     true,
			SyncedAt: z.now(),
		}, nil
	}
	// A successful quota response may omit an APIID when that API is not
	// configured for the account. Treat it as an unknown quota, not a provider
	// sync failure, so status refresh remains usable without stale assumptions.
	return keypool.QuotaInfo{
		QuotaReset: true,
		SyncedAt:   z.now(),
	}, nil
}

type zhihuSearchResponse struct {
	Code    int    `json:"Code"`
	Message string `json:"Message"`
	Data    *struct {
		HasMore      bool              `json:"HasMore"`
		SearchHashID string            `json:"SearchHashId"`
		EmptyReason  string            `json:"EmptyReason"`
		Items        []zhihuSearchItem `json:"Items"`
	} `json:"Data"`
}

type zhihuSearchItem struct {
	Title           string `json:"Title"`
	ContentType     string `json:"ContentType"`
	ContentID       string `json:"ContentID"`
	ContentText     string `json:"ContentText"`
	URL             string `json:"Url"`
	CreateTime      int64  `json:"CreateTime"`
	EditTime        int64  `json:"EditTime"`
	VoteUpCount     int64  `json:"VoteUpCount"`
	CommentCount    int64  `json:"CommentCount"`
	AuthorName      string `json:"AuthorName"`
	AuthorBadgeText string `json:"AuthorBadgeText"`
}

// Search runs zhihu_search (site scope) or global_search (global scope), trying keys in
// the pool order and rotating past retryable API/key failures.
func (z *Zhihu) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !z.Configured() {
		return nil, errors.New("zhihu is not configured (set ZHIHU_ACCESS_SECRET or providers.zhihu.access_secret / access_secrets)")
	}
	if z.scope == zhihuScopeGlobal && zhihuGlobalDomainFilterUnsupported(req) {
		return nil, &APIError{
			Provider:   z.Name(),
			StatusCode: http.StatusBadRequest,
			Message:    `host filters for zhihu.com are not supported by global_search; use provider "zhihu"`,
		}
	}

	params := z.buildSearchParams(req)

	return runKeyedPool(ctx, z.pool, func(cand keypool.Candidate) (*SearchResponse, time.Duration, error) {
		resp, err := z.doSearch(ctx, cand.Key, cand.Masked, req, params)
		if err != nil {
			return nil, 0, err
		}
		return resp, resp.Elapsed, nil
	})
}

func (z *Zhihu) doSearch(ctx context.Context, accessSecret, keyHint string, req SearchRequest, params url.Values) (*SearchResponse, error) {
	start := time.Now()
	raw, err := z.getJSON(ctx, z.searchPath(), params, accessSecret)
	if err != nil {
		return nil, err
	}
	var parsed zhihuSearchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewResponseError(z.Name(), "zhihu decode search response: "+err.Error(), err)
	}
	if parsed.Code != 0 {
		return nil, zhihuAPIError(z.Name(), parsed.Code, parsed.Message)
	}
	if parsed.Data == nil {
		return nil, &APIError{
			Provider:   z.Name(),
			StatusCode: http.StatusBadGateway,
			Message:    "search response missing Data",
		}
	}

	type rankedZhihu struct {
		result       SearchResult
		origIdx      int
		isZhihu      bool
		isArticle    bool
		voteUp       int64
		commentCount int64
		hasPromo     bool
	}
	ranked := make([]rankedZhihu, 0, len(parsed.Data.Items))
	hasZhihuItem := false
	hasPromoItem := false
	for _, item := range parsed.Data.Items {
		// zhihu_search does not accept domain/recency filters, so apply them locally.
		if z.scope == zhihuScopeSite && !zhihuItemMatchesFilters(item, req, z.now()) {
			continue
		}
		ts := zhihuItemTimestamp(item)
		title := cleanZhihuText(item.Title)
		snippet := cleanZhihuText(item.ContentText)
		hasPromo := hasZhihuPromoSignals(title, snippet)
		meta := formatZhihuMeta(item, hasPromo)
		ct := strings.ToLower(strings.TrimSpace(item.ContentType))
		isZh := isZhihuContentURL(item.URL)
		if isZh {
			hasZhihuItem = true
		}
		if hasPromo {
			hasPromoItem = true
		}
		ranked = append(ranked, rankedZhihu{
			result: SearchResult{
				Title:       title,
				URL:         strings.TrimSpace(item.URL),
				Snippet:     snippet,
				PublishedAt: zhihuTimestamp(ts),
				Meta:        meta,
				Sources:     []string{z.Name()},
			},
			origIdx:      len(ranked),
			isZhihu:      isZh,
			isArticle:    isZh && ct == "article",
			voteUp:       item.VoteUpCount,
			commentCount: item.CommentCount,
			hasPromo:     hasPromo,
		})
	}
	if (hasZhihuItem || hasPromoItem) && len(ranked) > 1 {
		scoreOf := func(r rankedZhihu) float64 {
			base := 1.0 / (1.0 + 0.18*float64(r.origIdx))
			if r.isZhihu {
				if z.scope == zhihuScopeSite {
					if r.voteUp > 0 {
						base += 0.12 * math.Log1p(float64(r.voteUp))
					}
					if r.commentCount > 0 {
						base += 0.03 * math.Log1p(float64(r.commentCount))
					}
				}
				if r.isArticle && r.voteUp <= 2 {
					base -= 0.18
				}
			}
			if r.hasPromo {
				base -= 0.22
			}
			return base
		}
		sort.SliceStable(ranked, func(i, j int) bool {
			si, sj := scoreOf(ranked[i]), scoreOf(ranked[j])
			if math.Abs(si-sj) > 1e-6 {
				return si > sj
			}
			return ranked[i].origIdx < ranked[j].origIdx
		})
	}
	results := make([]SearchResult, len(ranked))
	for i, r := range ranked {
		results[i] = r.result
	}
	return &SearchResponse{
		Provider: z.Name(),
		KeyHint:  keyHint,
		Query:    strings.TrimSpace(req.Query),
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func zhihuItemTimestamp(item zhihuSearchItem) int64 {
	if item.EditTime > 0 {
		return item.EditTime
	}
	return item.CreateTime
}

func isZhihuContentURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "zhihu.com" || strings.HasSuffix(host, ".zhihu.com")
}

func hasZhihuPromoSignals(title, snippet string) bool {
	combined := title + "\n" + snippet
	for _, cue := range []string{
		"产品资料库",
		"【产品描述】",
		"推文价",
		"戳图加购",
		"领券下单",
		"团购价",
	} {
		if strings.Contains(combined, cue) {
			return true
		}
	}
	if strings.Contains(combined, "建议零售价") && containsAnyPromoSignal(combined, "下单", "抢购", "到手价", "优惠", "折扣", "领券", "折起", "折后") {
		return true
	}
	if strings.Contains(combined, "官旗") && containsAnyPromoSignal(combined, "折扣", "折起", "折后", "优惠", "领券", "券") {
		return true
	}
	if strings.Contains(combined, "0.00001%") && containsAnyPromoSignal(combined, "提升", "除菌", "抑菌", "净化") {
		return true
	}
	if strings.Contains(combined, "颗芯片") && containsAnyPromoSignal(combined, "产品", "电机", "性能", "宫菱") {
		return true
	}
	return false
}

func containsAnyPromoSignal(text string, cues ...string) bool {
	for _, cue := range cues {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return false
}

// formatZhihuMeta surfaces engagement and author quality signals for Zhihu items
// while keeping external web pages returned by global_search free of meaningless zero counts.
func formatZhihuMeta(item zhihuSearchItem, hasPromo bool) string {
	ct := strings.TrimSpace(item.ContentType)
	isZhihu := isZhihuContentURL(item.URL)
	if !isZhihu {
		if hasPromo {
			return "含推广/导购词"
		}
		return ""
	}
	var parts []string
	switch strings.ToLower(ct) {
	case "answer":
		parts = append(parts, "知乎回答")
	case "article":
		parts = append(parts, "知乎专栏")
	default:
		if ct != "" {
			parts = append(parts, ct)
		}
	}
	parts = append(parts, fmt.Sprintf("赞同 %d", item.VoteUpCount), fmt.Sprintf("评论 %d", item.CommentCount))
	if author := cleanZhihuText(item.AuthorName); author != "" {
		if badge := cleanZhihuText(item.AuthorBadgeText); badge != "" {
			parts = append(parts, fmt.Sprintf("作者：%s（%s）", author, badge))
		} else {
			parts = append(parts, fmt.Sprintf("作者：%s", author))
		}
	}
	// Highlight long-lived answers or SEO-refreshed old articles when EditTime is >180d after CreateTime.
	if item.CreateTime > 0 && item.EditTime > 0 && item.EditTime-item.CreateTime > 180*86400 {
		parts = append(parts, "初发："+time.Unix(item.CreateTime, 0).UTC().Format("2006-01-02"))
	}
	if hasPromo {
		parts = append(parts, "含推广/导购词")
	}
	return strings.Join(parts, " · ")
}

func zhihuGlobalDomainFilterUnsupported(req SearchRequest) bool {
	for _, domain := range req.AllowedDomains {
		d := strings.ToLower(strings.TrimSpace(domain))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		d = strings.TrimPrefix(d, "www.")
		d = strings.TrimPrefix(d, ".")
		d = strings.TrimRight(d, "/")
		if d == "zhihu.com" || strings.HasSuffix(d, ".zhihu.com") {
			return true
		}
	}
	return false
}

func (z *Zhihu) buildSearchParams(req SearchRequest) url.Values {
	params := url.Values{}
	params.Set("Query", strings.TrimSpace(req.Query))

	count := req.Count
	if count <= 0 {
		count = 10
	}
	maxCount := zhihuSiteMaxResults
	if z.scope == zhihuScopeGlobal {
		maxCount = zhihuGlobalMaxResults
	}
	if count > maxCount {
		count = maxCount
	}
	params.Set("Count", strconv.Itoa(count))

	if z.scope == zhihuScopeGlobal {
		if filter := buildZhihuFilter(req, z.now()); filter != "" {
			params.Set("Filter", filter)
		}
		searchDB := strings.ToLower(strings.TrimSpace(z.cfg.SearchDB))
		if searchDB == "" {
			searchDB = "all"
		}
		params.Set("SearchDB", searchDB)
	}
	return params
}

func buildZhihuFilter(req SearchRequest, now time.Time) string {
	var parts []string

	var allowed []string
	for _, d := range req.AllowedDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		allowed = append(allowed, "host=="+strconv.Quote(d))
	}
	if len(allowed) == 1 {
		parts = append(parts, allowed[0])
	} else if len(allowed) > 1 {
		parts = append(parts, "("+strings.Join(allowed, " OR ")+")")
	}

	for _, d := range req.BlockedDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		parts = append(parts, "host!="+strconv.Quote(d))
	}

	if cutoff := zhihuPublishedAfterUnix(req, now); cutoff > 0 {
		parts = append(parts, "publish_time>="+strconv.FormatInt(cutoff, 10))
	}
	return strings.Join(parts, " AND ")
}

func zhihuPublishedAfterUnix(req SearchRequest, now time.Time) int64 {
	days := req.RecencyDays
	if days <= 0 {
		switch strings.ToLower(strings.TrimSpace(req.TimeRange)) {
		case "day", "d":
			days = 1
		case "week", "w":
			days = 7
		case "month", "m":
			days = 30
		case "year", "y":
			days = 365
		}
	}
	if days <= 0 {
		return 0
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour).Unix()
}

// zhihuItemMatchesFilters applies SearchRequest domain/recency filters that the
// zhihu_search endpoint does not support natively.
func zhihuItemMatchesFilters(item zhihuSearchItem, req SearchRequest, now time.Time) bool {
	if len(req.AllowedDomains) > 0 || len(req.BlockedDomains) > 0 {
		host := zhihuURLHost(item.URL)
		if len(req.AllowedDomains) > 0 {
			allowed := false
			for _, d := range req.AllowedDomains {
				if zhihuDomainMatches(host, d) {
					allowed = true
					break
				}
			}
			if !allowed {
				return false
			}
		}
		for _, d := range req.BlockedDomains {
			if zhihuDomainMatches(host, d) {
				return false
			}
		}
	}
	if cutoff := zhihuPublishedAfterUnix(req, now); cutoff > 0 {
		ts := zhihuItemTimestamp(item)
		if ts > 0 && ts < cutoff {
			return false
		}
	}
	return true
}

func zhihuURLHost(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parsed.Hostname()))
}

func zhihuDomainMatches(host, domain string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	domain = strings.ToLower(strings.TrimSpace(domain))
	domain = strings.TrimPrefix(domain, ".")
	if host == "" || domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func cleanZhihuText(s string) string {
	s = zhihuHighlightTag.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

func zhihuTimestamp(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func (z *Zhihu) getJSON(ctx context.Context, path string, params url.Values, accessSecret string) ([]byte, error) {
	endpoint := strings.TrimRight(z.cfg.BaseURL, "/") + path
	if encoded := params.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessSecret)
	req.Header.Set("X-Request-Timestamp", strconv.FormatInt(z.now().Unix(), 10))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := z.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, zhihuMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > zhihuMaxResponseBytes {
		return nil, NewAPIErrorWithPolicy(z.Name(), ErrorScopeProvider, false, http.StatusBadGateway, 0, "response exceeds maximum size", nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   z.Name(),
			StatusCode: resp.StatusCode,
			RetryAfter: keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), z.now()),
			Message:    zhihuErrorMessage(raw, resp.Status),
		}
	}
	return raw, nil
}

func zhihuAPIError(providerName string, code int, message string) *APIError {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "unknown error"
	}
	return &APIError{
		Provider:   providerName,
		StatusCode: zhihuStatusForCode(code),
		Message:    fmt.Sprintf("code %d: %s", code, msg),
	}
}

func zhihuStatusForCode(code int) int {
	switch code {
	case 10001:
		return http.StatusBadRequest
	case 20001:
		return http.StatusUnauthorized
	case 30001:
		return http.StatusTooManyRequests
	case 30002:
		return http.StatusPaymentRequired
	case 90001:
		return http.StatusInternalServerError
	default:
		return http.StatusBadGateway
	}
}

func zhihuErrorMessage(raw []byte, fallback string) string {
	var parsed struct {
		Code    int    `json:"Code"`
		Message string `json:"Message"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && strings.TrimSpace(parsed.Message) != "" {
		if parsed.Code != 0 {
			return fmt.Sprintf("code %d: %s", parsed.Code, parsed.Message)
		}
		return parsed.Message
	}
	return extractErrorMessage(raw, fallback)
}
