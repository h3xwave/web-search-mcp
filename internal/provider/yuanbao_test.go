package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestYuanbaoSearchContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer yb-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if body["Query"] != "go" || body["Site"] != "go.dev" {
			t.Errorf("body = %+v", body)
		}
		if _, hasNeedContent := body["NeedContent"]; hasNeedContent {
			t.Errorf("NeedContent should be omitted by default, got %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"Pages":["{\"title\":\"Go\",\"url\":\"https://go.dev\",\"passage\":\"docs\"}","{\"title\":\"Go2\",\"url\":\"https://go.dev/2\",\"passage\":\"docs2\"}"]}}`))
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
	resp, err := p.Search(context.Background(), SearchRequest{Query: "go", Count: 1, AllowedDomains: []string{"go.dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://go.dev" {
		t.Fatalf("results = %+v", resp.Results)
	}
}

func TestYuanbaoMessageClassification(t *testing.T) {
	for _, message := range []string{"未找到结果", "no results", "暂无结果"} {
		if !isYuanbaoNoResultsMessage(message) {
			t.Errorf("message %q should be treated as an empty result", message)
		}
	}
	for _, message := range []string{"无权访问", "参数错误", "sensitive query"} {
		if !isYuanbaoRequestMessage(message) {
			t.Errorf("message %q should be treated as a request error", message)
		}
	}
}

func TestYuanbaoRejectsEmptyQuery(t *testing.T) {
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}}, http.DefaultClient, time.Minute)
	if _, err := p.Search(context.Background(), SearchRequest{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestYuanbaoSearchNormalizesHalfwidthPunctuation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"Pages": []any{
			map[string]any{
				"title":   "润色\uff64修护",
				"url":     "https://example.com/a",
				"passage": "干唇\uff64敏感肌适用\uff61",
				"date":    "2026-12-30",
			},
		}}})
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
	resp, err := p.Search(context.Background(), SearchRequest{Query: "润唇膏", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("results = %+v", resp.Results)
	}
	got := resp.Results[0]
	if got.Title != "润色、修护" || got.Snippet != "干唇、敏感肌适用。" {
		t.Fatalf("halfwidth punctuation not normalized: title=%q snippet=%q", got.Title, got.Snippet)
	}
	if got.URL != "https://example.com/a" || got.PublishedAt != "2026-12-30" {
		t.Fatalf("non-text fields changed: url=%q date=%q", got.URL, got.PublishedAt)
	}
}

func TestYuanbaoCombinesDomainFiltersLocally(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"Pages": []any{
			map[string]any{"title": "allowed", "url": "https://go.dev/a"},
			map[string]any{"title": "blocked", "url": "https://example.com/b"},
			map[string]any{"title": "other", "url": "https://other.example/c"},
		}}})
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
	resp, err := p.Search(context.Background(), SearchRequest{Query: "go", AllowedDomains: []string{"go.dev"}, BlockedDomains: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://go.dev/a" {
		t.Fatalf("combined domain filters = %+v", resp.Results)
	}
}

func TestYuanbaoFiltersBeforeCountAndRejectsMalformedPages(t *testing.T) {
	t.Run("filter before count", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"Pages": []any{
				map[string]any{"title": "blocked", "url": "https://blocked.example/a"},
				map[string]any{"title": "allowed", "url": "https://go.dev/b"},
			}}})
		}))
		defer server.Close()
		p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
		resp, err := p.Search(context.Background(), SearchRequest{Query: "go", Count: 1, BlockedDomains: []string{"blocked.example"}})
		if err != nil || resp == nil || len(resp.Results) != 1 || resp.Results[0].URL != "https://go.dev/b" {
			t.Fatalf("domain filtering must precede result limit: resp=%+v err=%v", resp, err)
		}
	})

	t.Run("malformed pages fail over", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"Pages": []string{"not-json"}}})
		}))
		defer server.Close()
		p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
		_, err := p.Search(context.Background(), SearchRequest{Query: "malformed"})
		apiErr, ok := err.(*APIError)
		if !ok || apiErr.EffectiveScope() != ErrorScopeProvider {
			t.Fatalf("malformed pages must return provider API error, got %T %v", err, err)
		}
	})
}

func TestYuanbaoPreservesSmallRequestedCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Response": map[string]any{"Pages": []any{
			map[string]any{"title": "1", "url": "https://one.example"},
			map[string]any{"title": "2", "url": "https://two.example"},
			map[string]any{"title": "3", "url": "https://three.example"},
		}}})
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"yb-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
	resp, err := p.Search(context.Background(), SearchRequest{Query: "go", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("want one result, got %d", len(resp.Results))
	}
}

func TestYuanbaoFreshnessOfficialBounds(t *testing.T) {
	cases := []struct {
		days int
		want string
	}{
		{1, "d1"}, {30, "d30"}, {31, "m2"}, {360, "m12"}, {361, "y1"}, {365, "y1"}, {1825, "y5"}, {1826, "y5"},
	}
	for _, tc := range cases {
		if got := yuanbaoFreshness(SearchRequest{RecencyDays: tc.days}); got != tc.want {
			t.Errorf("days=%d got %q want %q", tc.days, got, tc.want)
		}
	}
	if got := yuanbaoFreshness(SearchRequest{TimeRange: "year"}); got != "y1" {
		t.Errorf("year got %q", got)
	}
}

func TestYuanbaoInvalidParameterDoesNotRotateKeys(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"Error":{"Code":"InvalidParameter","Message":"bad"}}}`))
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"y-one", "y-two"}, BaseURL: server.URL}, server.Client(), time.Minute)
	_, err := p.Search(context.Background(), SearchRequest{Query: "go"})
	if err == nil || !strings.Contains(err.Error(), "InvalidParameter") {
		t.Fatalf("expected coded error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("invalid parameter rotated keys, calls=%d", calls)
	}
	healthy, total, _ := p.Headroom()
	if healthy != 2 || total != 2 {
		t.Fatalf("invalid parameter cooled a key: healthy=%d total=%d", healthy, total)
	}
}

func TestYuanbaoBlockedQueryMsgAndErrorPolicies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"Pages":[],"Msg":"hit black query"}}`))
	}))
	defer srv.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"y-one", "y-two"}, BaseURL: srv.URL}, srv.Client(), time.Minute)
	if _, err := p.Search(context.Background(), SearchRequest{Query: "blocked"}); err == nil || !strings.Contains(err.Error(), "hit black query") {
		t.Fatalf("expected hit black query error, got %v", err)
	}
	if healthy, total, _ := p.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("hit black query must not cool down keys: healthy=%d total=%d", healthy, total)
	}

	for _, tc := range []struct {
		code       string
		wantRetry  bool
		wantStatus int
	}{
		{"RequestLimitExceeded", true, http.StatusTooManyRequests},
		{"UnauthorizedOperation", true, http.StatusUnauthorized},
		{"ResourceNotFound", true, http.StatusForbidden},
		{"InvalidParameter.VersionNotEnabled", false, http.StatusBadRequest},
		{"InternalError", true, http.StatusBadGateway},
	} {
		_, retryable, status := yuanbaoErrorPolicy(tc.code)
		if retryable != tc.wantRetry || status != tc.wantStatus {
			t.Errorf("code=%q got (retry=%v, status=%d) want (retry=%v, status=%d)", tc.code, retryable, status, tc.wantRetry, tc.wantStatus)
		}
	}
}

func TestYuanbaoUnknownMessageDoesNotRotateOrCoolKeys(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"Pages":[],"Msg":"session expired; please sign in"}}`))
	}))
	defer server.Close()

	p := NewYuanbao(config.YuanbaoConfig{
		Enabled: true,
		APIKeys: []string{"y-one", "y-two"},
		BaseURL: server.URL,
	}, server.Client(), time.Minute)
	_, err := p.Search(context.Background(), SearchRequest{Query: "go"})
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.IsRetryable() {
		t.Fatalf("unknown message should be a non-retryable provider error, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "session expired") {
		t.Fatalf("unknown message was not preserved: %v", err)
	}
	if healthy, total, _ := p.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("unknown message cooled or rotated keys: healthy=%d total=%d status=%+v", healthy, total, p.Status().Keys)
	}
}

func TestYuanbaoBusyMessageRotatesKeys(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"Pages":[],"Msg":"系统繁忙，请稍后重试"}}`))
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"y-one", "y-two"}, BaseURL: server.URL}, server.Client(), time.Minute)
	_, err := p.Search(context.Background(), SearchRequest{Query: "go"})
	apiErr, ok := err.(*APIError)
	if !ok || !apiErr.IsRetryable() || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("busy message should be retryable 503, got %T %v", err, err)
	}
	if calls != 2 {
		t.Fatalf("busy message should rotate to the next key, calls=%d", calls)
	}
}

func TestYuanbaoRateLimitMessageUses429AndTimeoutParameterStaysNonRetryable(t *testing.T) {
	if isYuanbaoRetryableMessage("timeout must be between 1 and 30") {
		t.Fatal("parameter validation text must not be treated as an upstream timeout")
	}
	if !isYuanbaoRetryableMessage("upstream timeout, please retry") || !isYuanbaoRateLimitMessage("触发限流，请稍后重试") {
		t.Fatal("explicit transient messages were not classified")
	}
	if isYuanbaoRateLimitMessage("service unavailable") {
		t.Fatal("service outage must remain 503 rather than rate-limit 429")
	}
}

func TestYuanbaoRateLimitMessageReturns429AndRetryAfter(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "17")
		_, _ = w.Write([]byte(`{"Response":{"Pages":[],"Msg":"触发限流，请稍后重试"}}`))
	}))
	defer server.Close()
	p := NewYuanbao(config.YuanbaoConfig{Enabled: true, APIKeys: []string{"y-one", "y-two"}, BaseURL: server.URL}, server.Client(), time.Minute)
	_, err := p.Search(context.Background(), SearchRequest{Query: "go"})
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter < 17*time.Second {
		t.Fatalf("rate-limit message policy = %#v, want 429 with Retry-After", err)
	}
	if calls != 2 {
		t.Fatalf("rate-limit message should rotate to the next key, calls=%d", calls)
	}
}
