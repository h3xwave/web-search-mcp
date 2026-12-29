package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestZhihuSiteSearchParseFiltersAndQuota(t *testing.T) {
	fixedNow := time.Unix(1767000000, 0)
	var searchCalls, quotaCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/content/zhihu_search":
			searchCalls.Add(1)
			if r.Method != http.MethodGet {
				t.Errorf("zhihu_search method = %s, want GET", r.Method)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer zhihu-secret-123456" {
				t.Errorf("Authorization = %q", got)
			}
			if got := r.Header.Get("X-Request-Timestamp"); got != strconv.FormatInt(fixedNow.Unix(), 10) {
				t.Errorf("X-Request-Timestamp = %q, want %d", got, fixedNow.Unix())
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
			q := r.URL.Query()
			if got := q.Get("Query"); got != "RAG 评测" {
				t.Errorf("Query = %q", got)
			}
			if got := q.Get("Count"); got != "10" {
				t.Errorf("Count = %q, want clamped 10 for zhihu_search", got)
			}
			if q.Get("Filter") != "" || q.Get("SearchDB") != "" {
				t.Errorf("site search should not send global-only params: %v", q)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code":    0,
				"Message": "success",
				"Data": map[string]any{
					"HasMore":      false,
					"SearchHashId": "hash-1",
					"Items": []map[string]any{
						{
							"Title":       "RAG <em>评测</em> &amp; 实践",
							"ContentType": "Article",
							"ContentID":   "1",
							"ContentText": "本文介绍 <em>RAG</em> &amp; 评测",
							"Url":         "https://www.zhihu.com/question/1/answer/2?utm_medium=openapi_platform",
							"CreateTime":  int64(1710000000),
							"EditTime":    int64(1710000300),
						},
						{
							"Title":       "被屏蔽的专栏",
							"ContentType": "Article",
							"ContentID":   "2",
							"ContentText": "blocked by domain filter",
							"Url":         "https://zhuanlan.zhihu.com/p/3",
							"CreateTime":  int64(1710000000),
						},
					},
				},
			})
		case "/api/v1/quota":
			quotaCall := quotaCalls.Add(1)
			if got := r.URL.Query().Get("APIIDs"); got != "zhihu_search" {
				t.Errorf("quota APIIDs = %q, want zhihu_search", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer zhihu-secret-123456" {
				t.Errorf("quota Authorization = %q", got)
			}
			totalQuota, totalUsed := int64(200), int64(50)
			if quotaCall > 1 {
				totalQuota, totalUsed = 0, 0
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code":    0,
				"Message": "success",
				"Data": []map[string]any{{
					"APIID":          "zhihu_search",
					"APIName":        "知乎搜索",
					"TotalQuota":     totalQuota,
					"TotalUsed":      totalUsed,
					"RemainingQuota": totalQuota - totalUsed,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
		SearchDB:     "all",
	}, srv.Client(), time.Hour)
	z.now = func() time.Time { return fixedNow }

	resp, err := z.Search(context.Background(), SearchRequest{
		Query:          "  RAG 评测  ",
		Count:          30,
		BlockedDomains: []string{"zhuanlan.zhihu.com"},
	})
	if err != nil {
		t.Fatalf("Zhihu site Search failed: %v", err)
	}
	if searchCalls.Load() != 1 {
		t.Fatalf("expected 1 search call, got %d", searchCalls.Load())
	}
	if resp.Provider != "zhihu" || resp.Query != "RAG 评测" {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}
	if resp.KeyHint != config.MaskKey("zhihu-secret-123456") || strings.Contains(resp.KeyHint, "zhihu-secret-123456") {
		t.Fatalf("unexpected key hint: %q", resp.KeyHint)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("expected blocked zhuanlan item to be filtered out, got %+v", resp.Results)
	}
	item := resp.Results[0]
	if item.Title != "RAG 评测 & 实践" {
		t.Errorf("title not cleaned: %q", item.Title)
	}
	if item.Snippet != "本文介绍 RAG & 评测" {
		t.Errorf("snippet not cleaned: %q", item.Snippet)
	}
	wantPublished := time.Unix(1710000300, 0).UTC().Format(time.RFC3339)
	if item.PublishedAt != wantPublished {
		t.Errorf("published_at = %q, want %q", item.PublishedAt, wantPublished)
	}
	if item.URL != "https://www.zhihu.com/question/1/answer/2?utm_medium=openapi_platform" {
		t.Errorf("url = %q", item.URL)
	}
	if len(item.Sources) != 1 || item.Sources[0] != "zhihu" {
		t.Errorf("sources = %v, want [zhihu]", item.Sources)
	}

	if err := z.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Zhihu site SyncQuota failed: %v", err)
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("expected 1 quota call, got %d", quotaCalls.Load())
	}
	st := z.Status()
	if st.Name != "zhihu" || !st.Configured || len(st.Supports) != 1 || st.Supports[0] != "search" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if len(st.Keys) != 1 || !st.Keys[0].QuotaKnown || st.Keys[0].QuotaUsed != 50 || st.Keys[0].QuotaLimit != 200 || st.Keys[0].QuotaRemaining != 150 {
		t.Fatalf("unexpected quota snapshot: %+v", st.Keys)
	}
	if math.Abs(st.QuotaRatio-0.75) > 1e-9 {
		t.Errorf("quota headroom ratio = %v, want 0.75", st.QuotaRatio)
	}

	if err := z.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Zhihu site second SyncQuota failed: %v", err)
	}
	st = z.Status()
	if len(st.Keys) != 1 || !st.Keys[0].QuotaKnown || st.Keys[0].QuotaLimit != 0 || st.Keys[0].QuotaUsed != 0 || !st.Keys[0].QuotaSoft {
		t.Fatalf("zero quota snapshot was not applied: %+v", st.Keys)
	}
}

func TestZhihuGlobalSearchFiltersAndQuota(t *testing.T) {
	fixedNow := time.Unix(1767000000, 0)
	cutoff := fixedNow.Add(-7 * 24 * time.Hour).Unix()
	wantFilter := fmt.Sprintf(
		`(host=="example.com" OR host=="news.example.com") AND host!="bad.example" AND publish_time>=%d`,
		cutoff,
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/content/global_search":
			if got := r.Header.Get("Authorization"); got != "Bearer global-secret-123456" {
				t.Errorf("Authorization = %q", got)
			}
			if got := r.Header.Get("X-Request-Timestamp"); got != strconv.FormatInt(fixedNow.Unix(), 10) {
				t.Errorf("X-Request-Timestamp = %q", got)
			}
			q := r.URL.Query()
			if got := q.Get("Query"); got != "AI 新闻" {
				t.Errorf("Query = %q", got)
			}
			if got := q.Get("Count"); got != "20" {
				t.Errorf("Count = %q, want clamped 20 for global_search", got)
			}
			if got := q.Get("SearchDB"); got != "realtime" {
				t.Errorf("SearchDB = %q, want realtime", got)
			}
			if got := q.Get("Filter"); got != wantFilter {
				t.Errorf("Filter = %q, want %q", got, wantFilter)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code":    0,
				"Message": "success",
				"Data": map[string]any{
					"HasMore": false,
					"Items": []map[string]any{{
						"Title":       "全网结果",
						"ContentType": "Article",
						"ContentID":   "global-1",
						"ContentText": "摘要 <em>高亮</em>",
						"Url":         "https://example.com/news/1",
						"EditTime":    int64(1766990000),
					}},
				},
			})
		case "/api/v1/quota":
			if got := r.URL.Query().Get("APIIDs"); got != "global_search" {
				t.Errorf("quota APIIDs = %q, want global_search", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code": 0,
				"Data": []map[string]any{{
					"APIID":          "global_search",
					"APIName":        "全网搜索",
					"TotalQuota":     int64(100),
					"TotalUsed":      int64(12),
					"RemainingQuota": int64(88),
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	z := NewZhihuGlobal(config.ZhihuConfig{
		Enabled:       true,
		AccessSecrets: []string{"global-secret-123456"},
		KeyStrategy:   "ordered",
		BaseURL:       srv.URL,
		SearchDB:      "realtime",
	}, srv.Client(), time.Hour)
	z.now = func() time.Time { return fixedNow }

	resp, err := z.Search(context.Background(), SearchRequest{
		Query:          "AI 新闻",
		Count:          99,
		AllowedDomains: []string{"example.com", "news.example.com"},
		BlockedDomains: []string{"bad.example"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("Zhihu global Search failed: %v", err)
	}
	if resp.Provider != "zhihu_global" {
		t.Fatalf("provider = %q, want zhihu_global", resp.Provider)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("unexpected results: %+v", resp.Results)
	}
	if resp.Results[0].Snippet != "摘要 高亮" {
		t.Errorf("snippet not cleaned: %q", resp.Results[0].Snippet)
	}
	wantPublished := time.Unix(1766990000, 0).UTC().Format(time.RFC3339)
	if resp.Results[0].PublishedAt != wantPublished {
		t.Errorf("published_at = %q, want %q", resp.Results[0].PublishedAt, wantPublished)
	}

	if err := z.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Zhihu global SyncQuota failed: %v", err)
	}
	st := z.Status()
	if st.Name != "zhihu_global" || len(st.Keys) != 1 || st.Keys[0].QuotaUsed != 12 || st.Keys[0].QuotaLimit != 100 || st.Keys[0].QuotaRemaining != 88 {
		t.Fatalf("unexpected status/quota: %+v", st)
	}
	if math.Abs(st.QuotaRatio-0.88) > 1e-9 {
		t.Errorf("quota headroom ratio = %v, want 0.88", st.QuotaRatio)
	}
}

func TestZhihuKeyFailoverAndErrorMapping(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer zhihu-bad-1111" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code":    20001,
				"Message": "Access Secret 鉴权失败",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code": 0,
			"Data": map[string]any{
				"Items": []map[string]any{{
					"Title":       "ok",
					"ContentText": "ok",
					"Url":         "https://www.zhihu.com/question/1",
				}},
			},
		})
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:       true,
		AccessSecrets: []string{"zhihu-bad-1111", "zhihu-good-2222"},
		KeyStrategy:   "ordered",
		BaseURL:       srv.URL,
	}, srv.Client(), time.Hour)
	resp, err := z.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
	if err != nil {
		t.Fatalf("Zhihu Search should fail over to healthy key: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (bad key then good key), got %d", calls.Load())
	}
	if resp.KeyHint != config.MaskKey("zhihu-good-2222") {
		t.Errorf("key hint = %q, want healthy key hint %q", resp.KeyHint, config.MaskKey("zhihu-good-2222"))
	}
	st := z.Status()
	if len(st.Keys) != 2 || st.Keys[0].State != "cooling" || st.Keys[1].State != "healthy" {
		t.Fatalf("unexpected key states after failover: %+v", st.Keys)
	}
}

func TestZhihuHTTPErrorAndStatusMapping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"Code":30001,"Message":"请求频率超过限制"}`))
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:       true,
		AccessSecrets: []string{"zhihu-secret-123456"},
		KeyStrategy:   "ordered",
		BaseURL:       srv.URL,
	}, srv.Client(), time.Hour)
	_, err := z.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 60*time.Second {
		t.Errorf("APIError = %+v, want status 429 with 60s retry-after", apiErr)
	}
	if !strings.Contains(apiErr.Message, "code 30001") {
		t.Errorf("APIError message = %q, want provider code included", apiErr.Message)
	}

	cases := []struct {
		code int
		want int
	}{
		{10001, http.StatusBadRequest},
		{20001, http.StatusUnauthorized},
		{30001, http.StatusTooManyRequests},
		{30002, http.StatusPaymentRequired},
		{90001, http.StatusInternalServerError},
		{424242, http.StatusBadGateway},
	}
	for _, tc := range cases {
		if got := zhihuStatusForCode(tc.code); got != tc.want {
			t.Errorf("zhihuStatusForCode(%d) = %d, want %d", tc.code, got, tc.want)
		}
	}
}

func TestZhihuNotConfigured(t *testing.T) {
	z := NewZhihu(config.ZhihuConfig{Enabled: true, BaseURL: "https://example.invalid"}, http.DefaultClient, time.Hour)
	if _, err := z.Search(context.Background(), SearchRequest{Query: "q"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected not configured error, got %v", err)
	}
	disabled := NewZhihu(config.ZhihuConfig{Enabled: false, AccessSecret: "zhihu-secret-123456"}, http.DefaultClient, time.Hour)
	if disabled.Configured() {
		t.Fatalf("disabled provider must not be configured")
	}
}

func TestZhihuSiteFilters(t *testing.T) {
	now := time.Unix(1767000000, 0)
	recent := zhihuSearchItem{
		URL:        "https://www.zhihu.com/question/1",
		CreateTime: now.Add(-2 * 24 * time.Hour).Unix(),
	}
	old := zhihuSearchItem{
		URL:        "https://www.zhihu.com/question/2",
		CreateTime: now.Add(-10 * 24 * time.Hour).Unix(),
	}
	oldByEdit := zhihuSearchItem{
		URL:      "https://zhuanlan.zhihu.com/p/3",
		EditTime: now.Add(-10 * 24 * time.Hour).Unix(),
	}
	updatedRecently := zhihuSearchItem{
		URL:        "https://www.zhihu.com/question/4",
		CreateTime: now.Add(-10 * 24 * time.Hour).Unix(),
		EditTime:   now.Add(-2 * 24 * time.Hour).Unix(),
	}

	cases := []struct {
		name string
		item zhihuSearchItem
		req  SearchRequest
		want bool
	}{
		{name: "no filters", item: recent, req: SearchRequest{}, want: true},
		{name: "allowed parent domain matches subdomain", item: recent, req: SearchRequest{AllowedDomains: []string{"zhihu.com"}}, want: true},
		{name: "allowed domain mismatch", item: recent, req: SearchRequest{AllowedDomains: []string{"example.com"}}, want: false},
		{name: "blocked parent domain matches subdomain", item: recent, req: SearchRequest{BlockedDomains: []string{"zhihu.com"}}, want: false},
		{name: "recent within recency window", item: recent, req: SearchRequest{RecencyDays: 7}, want: true},
		{name: "old outside recency window", item: old, req: SearchRequest{RecencyDays: 7}, want: false},
		{name: "old edit time outside time range", item: oldByEdit, req: SearchRequest{TimeRange: "week"}, want: false},
		{name: "recent edit overrides old create", item: updatedRecently, req: SearchRequest{RecencyDays: 7}, want: true},
	}
	for _, tc := range cases {
		if got := zhihuItemMatchesFilters(tc.item, tc.req, now); got != tc.want {
			t.Errorf("%s: zhihuItemMatchesFilters() = %v, want %v", tc.name, got, tc.want)
		}
	}

	if got := zhihuPublishedAfterUnix(SearchRequest{TimeRange: "month"}, now); got != now.Add(-30*24*time.Hour).Unix() {
		t.Errorf("month cutoff = %d", got)
	}
	if got := zhihuPublishedAfterUnix(SearchRequest{RecencyDays: 3, TimeRange: "year"}, now); got != now.Add(-3*24*time.Hour).Unix() {
		t.Errorf("recency_days should override time_range, got %d", got)
	}
	if got := zhihuPublishedAfterUnix(SearchRequest{}, now); got != 0 {
		t.Errorf("empty filters cutoff = %d, want 0", got)
	}
}

func TestZhihuGlobalRejectsZhihuHostFilter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "global host filter must not be sent", http.StatusInternalServerError)
	}))
	defer srv.Close()

	z := NewZhihuGlobal(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
	}, srv.Client(), time.Hour)

	_, err := z.Search(context.Background(), SearchRequest{
		Query:          "知乎",
		AllowedDomains: []string{"zhihu.com"},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest || !strings.Contains(apiErr.Message, "use provider") {
		t.Fatalf("unexpected unsupported host error: %+v", apiErr)
	}
	if calls.Load() != 0 {
		t.Fatalf("global endpoint was called for unsupported host filter")
	}
}

func TestZhihuSearchRejectsMissingData(t *testing.T) {
	payloads := []string{
		`{}`,
		`{"Code":0}`,
		`{"Code":0,"Data":null}`,
	}
	for _, payload := range payloads {
		t.Run(payload, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(payload))
			}))
			defer srv.Close()

			z := NewZhihu(config.ZhihuConfig{
				Enabled:      true,
				AccessSecret: "zhihu-secret-123456",
				KeyStrategy:  "ordered",
				BaseURL:      srv.URL,
			}, srv.Client(), time.Hour)

			_, err := z.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected APIError, got %T: %v", err, err)
			}
			if apiErr.StatusCode != http.StatusBadGateway || !strings.Contains(apiErr.Message, "missing Data") {
				t.Fatalf("unexpected error: %+v", apiErr)
			}
		})
	}
}

func TestZhihuSearchHonorsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
	}, srv.Client(), time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := z.Search(ctx, SearchRequest{Query: "q", Count: 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline, got %T: %v", err, err)
	}
}

func TestZhihuSearchRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, zhihuMaxResponseBytes+1))
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
	}, srv.Client(), time.Hour)

	_, err := z.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadGateway || !strings.Contains(apiErr.Message, "maximum size") {
		t.Fatalf("unexpected oversized response error: %+v", apiErr)
	}
}

func TestZhihuSyncQuotaHonorsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
	}, srv.Client(), time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := z.SyncQuota(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected quota context deadline, got %T: %v", err, err)
	}
}

func TestZhihuSyncQuotaTreatsMissingAPIIDAsUnknown(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{name: "empty data", payload: `{"Code":0,"Data":[]}`},
		{name: "data omitted", payload: `{"Code":0}`},
		{name: "different api id", payload: `{"Code":0,"Data":[{"APIID":"other_api"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.payload))
			}))
			defer srv.Close()

			z := NewZhihu(config.ZhihuConfig{
				Enabled:      true,
				AccessSecret: "zhihu-secret-123456",
				KeyStrategy:  "ordered",
				BaseURL:      srv.URL,
			}, srv.Client(), time.Hour)

			if err := z.SyncQuota(context.Background()); err != nil {
				t.Fatalf("missing APIID must not fail quota sync: %v", err)
			}
			st := z.Status()
			if len(st.Keys) != 1 || st.Keys[0].QuotaKnown {
				t.Fatalf("missing APIID must leave quota unknown: %+v", st.Keys)
			}
			if st.Keys[0].QuotaSyncedAt == "" {
				t.Fatalf("missing APIID should record successful sync time: %+v", st.Keys[0])
			}
		})
	}
}


func TestZhihuSyncQuotaClearsPreviouslyKnownQuotaWhenAPIIDDisappears(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"Code":0,"Data":[{"APIID":"zhihu_search","TotalQuota":100,"TotalUsed":20}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"Code":0,"Data":[]}`))
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "zhihu-secret-123456",
		KeyStrategy:  "ordered",
		BaseURL:      srv.URL,
	}, srv.Client(), time.Hour)

	if err := z.SyncQuota(context.Background()); err != nil {
		t.Fatalf("initial quota sync failed: %v", err)
	}
	before := z.Status().Keys[0]
	if !before.QuotaKnown || before.QuotaUsed != 20 || before.QuotaLimit != 100 {
		t.Fatalf("expected initial known quota, got %+v", before)
	}

	if err := z.SyncQuota(context.Background()); err != nil {
		t.Fatalf("missing APIID should be an unknown successful sync: %v", err)
	}
	after := z.Status().Keys[0]
	if after.QuotaKnown || after.QuotaUsed != 0 || after.QuotaLimit != 0 || after.QuotaSoft {
		t.Fatalf("missing APIID must clear stale quota state, got %+v", after)
	}
	if after.QuotaSyncedAt == "" {
		t.Fatalf("missing APIID should still record sync time: %+v", after)
	}
}
