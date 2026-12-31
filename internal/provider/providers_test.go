package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestKeenableMultiKeyRotationFetchAndBillingSync(t *testing.T) {
	var searchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Keenable-Title") != "web-search-mcp" {
			t.Errorf("missing X-Keenable-Title header")
		}
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/billing":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "billing",
				"account": map[string]any{
					"balance": map[string]any{
						"available": map[string]any{"amount": 12.34, "currency": "usd"},
					},
				},
			})
		case "/v1/search":
			searchCalls.Add(1)
			if auth == "Bearer keen_bad_key_1111" {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limit"}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"query": body["query"],
				"mode":  "pro",
				"results": []map[string]any{
					{
						"title":        "Keenable Docs",
						"url":          "https://docs.keenable.ai/",
						"snippet":      "Web search and fetch API.",
						"published_at": "2026-12-01T00:00:00Z",
					},
				},
			})
		case "/v1/fetch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok",
				"results": []map[string]any{
					{
						"url":     "https://docs.keenable.ai/",
						"title":   "Keenable Docs",
						"content": "# Keenable\n\nClean markdown body.",
						"status":  "ok",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	k := NewKeenable(config.KeenableConfig{
		Enabled:     true,
		APIKeys:     []string{"keen_bad_key_1111", "keen_good_key_2222"},
		KeyStrategy: "round_robin",
		BaseURL:     srv.URL,
		AppTitle:    "web-search-mcp",
		SearchMode:  "pro",
	}, srv.Client())

	if err := k.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Keenable.SyncQuota failed: %v", err)
	}
	if st := k.Status(); !st.Keys[0].BalanceKnown || st.Keys[0].BalanceUSD != 12.34 {
		t.Fatalf("expected synced balance $12.34, got %+v", st.Keys[0])
	}

	sResp, err := k.Search(context.Background(), SearchRequest{
		Query:          "keenable api",
		Count:          3,
		AllowedDomains: []string{"docs.keenable.ai"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("Keenable.Search failed: %v", err)
	}
	if searchCalls.Load() != 2 {
		t.Errorf("expected 2 calls (failover to 2nd key), got %d", searchCalls.Load())
	}
	if len(sResp.Results) != 1 || sResp.Results[0].Title != "Keenable Docs" {
		t.Fatalf("unexpected search response: %+v", sResp)
	}

	fResp, err := k.Fetch(context.Background(), FetchRequest{URL: "https://docs.keenable.ai/"})
	if err != nil {
		t.Fatalf("Keenable.Fetch failed: %v", err)
	}
	if !strings.Contains(fResp.Content, "Clean markdown body") {
		t.Errorf("unexpected fetch content: %q", fResp.Content)
	}
}

func TestTavilyMultiKeyFailoverQuotaSyncAndExtract(t *testing.T) {
	var extractCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/usage":
			if auth == "Bearer tvly-exhausted-1111" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"key":     map[string]any{"usage": 680, "limit": nil},
					"account": map[string]any{"current_plan": "Researcher", "plan_usage": 680, "plan_limit": 1000},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     map[string]any{"usage": 41, "limit": nil},
				"account": map[string]any{"current_plan": "Researcher", "plan_usage": 41, "plan_limit": 1000},
			})
		case "/search":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["auto_parameters"] != true {
				t.Errorf("expected auto_parameters=true when depth=auto, got %v", body["auto_parameters"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"query": body["query"],
				"results": []map[string]any{
					{"title": "Tavily Result", "url": "https://docs.tavily.com/", "content": "Tavily snippet"},
				},
			})
		case "/extract":
			extractCalls.Add(1)
			if auth == "Bearer tvly-exhausted-1111" {
				w.WriteHeader(432)
				_, _ = w.Write([]byte(`{"detail":{"error":"plan limit exceeded"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"url":         "https://example.com/post",
						"raw_content": "# Hello World\n\nExtracted by Tavily.",
					},
				},
				"failed_results": []any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tv := NewTavily(config.TavilyConfig{
		Enabled:      true,
		APIKeys:      []string{"tvly-exhausted-1111", "tvly-healthy-2222"},
		KeyStrategy:  "smart",
		BaseURL:      srv.URL,
		SearchDepth:  "auto",
		ExtractDepth: "basic",
	}, srv.Client())

	// Sync live usage -> key #2 (41/1000) beats key #1 (680/1000) immediately under smart strategy!
	if err := tv.SyncQuota(context.Background()); err != nil {
		t.Fatalf("Tavily.SyncQuota failed: %v", err)
	}
	st := tv.Status()
	if st.Keys[0].QuotaUsed != 680 || st.Keys[1].QuotaUsed != 41 || st.Keys[1].QuotaRemaining != 959 {
		t.Fatalf("unexpected synced tavily quotas: %+v", st.Keys)
	}

	// Smart strategy picks key #2 on the very first call (zero 432 wasted!).
	fResp, err := tv.Fetch(context.Background(), FetchRequest{URL: "https://example.com/post"})
	if err != nil {
		t.Fatalf("Tavily.Fetch failed: %v", err)
	}
	if extractCalls.Load() != 1 {
		t.Errorf("expected smart strategy to pick freshest key #2 directly in 1 call, got %d", extractCalls.Load())
	}
	if fResp.Title != "Hello World" {
		t.Errorf("expected extracted markdown title 'Hello World', got %q", fResp.Title)
	}

	sResp, err := tv.Search(context.Background(), SearchRequest{Query: "test", Count: 5})
	if err != nil {
		t.Fatalf("Tavily.Search failed: %v", err)
	}
	if len(sResp.Results) != 1 || sResp.Results[0].Title != "Tavily Result" {
		t.Fatalf("unexpected tavily search response: %+v", sResp)
	}
}

func TestLocalFetcherHTMLAndPlainText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Sample Page</title></head><body><nav>Menu</nav><article><h1>Main Heading</h1><p>This is a detailed article paragraph with plenty of readable text for Readability extraction to recognize properly as the main body content of the page.</p><p>Second paragraph confirms clean Markdown output.</p></article></body></html>`))
		case "/raw.md":
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Raw README\n\nDirect markdown content."))
		case "/utf8-long":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("a", 1500) + "中文"))
		case "/gbk-meta":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte{0x3c, 0x68, 0x74, 0x6d, 0x6c, 0x3e, 0x3c, 0x6d, 0x65, 0x74, 0x61, 0x20, 0x63, 0x68, 0x61, 0x72, 0x73, 0x65, 0x74, 0x3d, 0x67, 0x62, 0x6b, 0x3e, 0x3c, 0x61, 0x72, 0x74, 0x69, 0x63, 0x6c, 0x65, 0x3e, 0x3c, 0x70, 0x3e, 0xc4, 0xe3, 0xba, 0xc3, 0x3c, 0x2f, 0x70, 0x3e, 0x3c, 0x2f, 0x61, 0x72, 0x74, 0x69, 0x63, 0x6c, 0x65, 0x3e, 0x3c, 0x2f, 0x68, 0x74, 0x6d, 0x6c, 0x3e})
		case "/gbk-meta-tab-late":
			w.Header().Set("Content-Type", "text/html")
			prefix := append([]byte(strings.Repeat(" ", 1200)), []byte("<meta charset\t=\tgbk><article><p>")...)
			prefix = append(prefix, []byte{0xc4, 0xe3, 0xba, 0xc3}...)
			prefix = append(prefix, []byte("</p></article>")...)
			_, _ = w.Write(prefix)
		case "/utf8-html-late":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(strings.Repeat(" ", 1200) + "<script>charset=gbk</script><article><p>中文页面</p></article>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, srv.Client())

	htmlResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/article"})
	if err != nil {
		t.Fatalf("local HTML fetch failed: %v", err)
	}
	if !strings.Contains(htmlResp.Content, "Second paragraph confirms clean Markdown output") {
		t.Errorf("unexpected extracted HTML markdown: %q", htmlResp.Content)
	}

	rawResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/raw.md"})
	if err != nil {
		t.Fatalf("local markdown fetch failed: %v", err)
	}
	if rawResp.Title != "Raw README" || !strings.Contains(rawResp.Content, "Direct markdown content") {
		t.Errorf("unexpected raw markdown response: %+v", rawResp)
	}

	utf8Resp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/utf8-long"})
	if err != nil {
		t.Fatalf("local UTF-8 fetch failed: %v", err)
	}
	if !strings.HasSuffix(utf8Resp.Content, "中文") {
		t.Fatalf("undeclared UTF-8 content was recoded: %q", utf8Resp.Content[len(utf8Resp.Content)-16:])
	}
	gbkResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/gbk-meta"})
	if err != nil {
		t.Fatalf("local GBK meta fetch failed: %v", err)
	}
	if !strings.Contains(gbkResp.Content, "你好") {
		t.Fatalf("meta charset GBK was not decoded: %q", gbkResp.Content)
	}
	lateResp, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/gbk-meta-tab-late"})
	if err != nil || !strings.Contains(lateResp.Content, "你好") {
		t.Fatalf("late/tab meta charset GBK was not decoded: err=%v content=%q", err, lateResp.Content)
	}
	utf8HTML, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/utf8-html-late"})
	if err != nil || !strings.Contains(utf8HTML.Content, "中文页面") {
		t.Fatalf("late undeclared UTF-8 HTML was recoded: err=%v content=%q", err, utf8HTML.Content)
	}
}

func TestAPIErrorCarriesScopeAndRetryMetadata(t *testing.T) {
	rateLimited := NewAPIError("keenable", http.StatusTooManyRequests, 20*time.Second, "rate limited")
	if rateLimited.EffectiveScope() != ErrorScopeProvider || !rateLimited.IsRetryable() {
		t.Fatalf("expected retryable provider error, got %+v", rateLimited)
	}
	if rateLimited.StatusCode != http.StatusTooManyRequests || rateLimited.RetryAfter != 20*time.Second {
		t.Fatalf("expected status/retry-after metadata, got %+v", rateLimited)
	}

	requestErr := NewRequestError("local", "invalid URL")
	if requestErr.EffectiveScope() != ErrorScopeRequest || requestErr.IsRetryable() {
		t.Fatalf("expected non-retryable request error, got %+v", requestErr)
	}

	transportCause := errors.New("connection reset")
	transportErr := NewTransportError("tavily", transportCause)
	if transportErr.EffectiveScope() != ErrorScopeTransport || !transportErr.IsRetryable() {
		t.Fatalf("expected retryable transport error, got %+v", transportErr)
	}
	if !errors.Is(transportErr, transportCause) {
		t.Fatalf("expected transport cause to be unwrap-able")
	}
}

func TestAPIErrorStatusMatrixAndRetryAfter(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		retryable bool
		scope     ErrorScope
	}{
		{name: "bad_request", status: http.StatusBadRequest, retryable: false, scope: ErrorScopeRequest},
		{name: "not_found", status: http.StatusNotFound, retryable: false, scope: ErrorScopeTarget},
		{name: "gone", status: http.StatusGone, retryable: false, scope: ErrorScopeTarget},
		{name: "method_not_allowed", status: http.StatusMethodNotAllowed, retryable: false, scope: ErrorScopeRequest},
		{name: "request_timeout", status: http.StatusRequestTimeout, retryable: true, scope: ErrorScopeProvider},
		{name: "conflict", status: http.StatusConflict, retryable: false, scope: ErrorScopeRequest},
		{name: "precondition_failed", status: http.StatusPreconditionFailed, retryable: true, scope: ErrorScopeProvider},
		{name: "payload_too_large", status: http.StatusRequestEntityTooLarge, retryable: false, scope: ErrorScopeRequest},
		{name: "range_not_satisfiable", status: http.StatusRequestedRangeNotSatisfiable, retryable: true, scope: ErrorScopeProvider},
		{name: "too_early", status: http.StatusTooEarly, retryable: false, scope: ErrorScopeRequest},
		{name: "upgrade_required", status: http.StatusUpgradeRequired, retryable: true, scope: ErrorScopeProvider},
		{name: "precondition_required", status: http.StatusPreconditionRequired, retryable: false, scope: ErrorScopeRequest},
		{name: "header_too_large", status: http.StatusRequestHeaderFieldsTooLarge, retryable: false, scope: ErrorScopeRequest},
		{name: "unsupported_media", status: http.StatusUnsupportedMediaType, retryable: false, scope: ErrorScopeRequest},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, retryable: false, scope: ErrorScopeRequest},
		{name: "rate_limited", status: http.StatusTooManyRequests, retryable: true, scope: ErrorScopeProvider},
		{name: "server_error", status: http.StatusInternalServerError, retryable: true, scope: ErrorScopeProvider},
		{name: "gateway_error", status: http.StatusBadGateway, retryable: true, scope: ErrorScopeProvider},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := NewAPIError("keenable", tc.status, 0, tc.name)
			if err.IsRetryable() != tc.retryable {
				t.Fatalf("status %d retryable=%v, want %v", tc.status, err.IsRetryable(), tc.retryable)
			}
			if IsProviderFault(err) != tc.retryable {
				t.Fatalf("status %d provider fault=%v, want %v", tc.status, IsProviderFault(err), tc.retryable)
			}
			if err.EffectiveScope() != tc.scope {
				t.Fatalf("status %d scope=%q, want %q", tc.status, err.EffectiveScope(), tc.scope)
			}
		})
	}

	err := NewAPIError("tavily", http.StatusTooManyRequests, 17*time.Second, "retry later")
	if err.RetryAfter != 17*time.Second || !err.IsRetryable() {
		t.Fatalf("Retry-After metadata was not preserved: %+v", err)
	}
}

func TestAPIErrorExplicitFalseAndCauseSemantics(t *testing.T) {
	cause := &url.Error{Op: "parse", URL: "://bad", Err: errors.New("invalid URL")}
	err := NewRequestError("local", "create request", cause)
	if err.IsRetryable() {
		t.Fatalf("explicit request retryable=false was inferred as true: %+v", err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("request cause was not preserved")
	}
	var parsed *url.Error
	if !errors.As(err, &parsed) {
		t.Fatalf("request cause was not discoverable with errors.As: %v", err)
	}

	nilTransport := NewTransportError("keenable", nil)
	if nilTransport == nil || nilTransport.Message == "" || !nilTransport.IsRetryable() {
		t.Fatalf("nil transport cause should be safe and retryable: %+v", nilTransport)
	}
}

func TestProviderRequestAndDecodeErrorPaths(t *testing.T) {
	invalidBaseURL := "://invalid-url"
	k := NewKeenable(config.KeenableConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: invalidBaseURL}, http.DefaultClient)
	if _, err := k.fetchBilling(context.Background(), "key"); !assertTypedScope(t, err, ErrorScopeRequest) {
		t.Fatalf("Keenable billing request should return typed request error: %v", err)
	}
	tv := NewTavily(config.TavilyConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: invalidBaseURL}, http.DefaultClient)
	if _, err := tv.fetchUsage(context.Background(), "key"); !assertTypedScope(t, err, ErrorScopeRequest) {
		t.Fatalf("Tavily usage request should return typed request error: %v", err)
	}
	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, http.DefaultClient)
	if _, err := lf.Fetch(context.Background(), FetchRequest{URL: invalidBaseURL}); !assertTypedScope(t, err, ErrorScopeRequest) {
		t.Fatalf("local request should return typed request error: %v", err)
	}

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{not-json"))
	}))
	defer badJSON.Close()
	k = NewKeenable(config.KeenableConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: badJSON.URL}, badJSON.Client())
	if _, err := k.fetchBilling(context.Background(), "key"); !assertTypedScope(t, err, ErrorScopeProvider) {
		t.Fatalf("Keenable billing decode should return typed provider error: %v", err)
	}
	tv = NewTavily(config.TavilyConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: badJSON.URL}, badJSON.Client())
	if _, err := tv.fetchUsage(context.Background(), "key"); !assertTypedScope(t, err, ErrorScopeProvider) {
		t.Fatalf("Tavily usage decode should return typed provider error: %v", err)
	}
}

func TestQuotaSyncErrorPathsReturnTypedErrors(t *testing.T) {
	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{broken"))
	}))
	defer badJSON.Close()

	k := NewKeenable(config.KeenableConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: badJSON.URL}, badJSON.Client())
	if err := k.SyncQuota(context.Background()); err == nil || !assertTypedScope(t, err, ErrorScopeProvider) {
		t.Fatalf("Keenable quota sync should return typed decode error: %v", err)
	}
	tv := NewTavily(config.TavilyConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: badJSON.URL}, badJSON.Client())
	if err := tv.SyncQuota(context.Background()); err == nil || !assertTypedScope(t, err, ErrorScopeProvider) {
		t.Fatalf("Tavily quota sync should return typed decode error: %v", err)
	}
}

func assertTypedScope(t *testing.T, err error, want ErrorScope) bool {
	t.Helper()
	if err == nil {
		t.Errorf("expected typed APIError with scope %q, got nil", want)
		return false
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Errorf("expected APIError, got %T: %v", err, err)
		return false
	}
	if apiErr.EffectiveScope() != want {
		t.Errorf("got scope %q, want %q", apiErr.EffectiveScope(), want)
		return false
	}
	return true
}

func TestProviderHTTPResponsesExposeRetryAfterAndFaultMetadata(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	k := NewKeenable(config.KeenableConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: srv.URL}, srv.Client())
	if _, err := k.Search(context.Background(), SearchRequest{Query: "q"}); !assertHTTPMetadata(t, err, "keenable") {
		t.Fatalf("unexpected Keenable error: %v", err)
	}
	tv := NewTavily(config.TavilyConfig{Enabled: true, APIKeys: []string{"key"}, BaseURL: srv.URL}, srv.Client())
	if _, err := tv.Search(context.Background(), SearchRequest{Query: "q"}); !assertHTTPMetadata(t, err, "tavily") {
		t.Fatalf("unexpected Tavily error: %v", err)
	}
	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, srv.Client())
	if _, err := lf.Fetch(context.Background(), FetchRequest{URL: srv.URL + "/target"}); !assertHTTPMetadata(t, err, "local") {
		t.Fatalf("unexpected local error: %v", err)
	}
}

func assertHTTPMetadata(t *testing.T, err error, providerName string) bool {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Errorf("%s error is not APIError: %T %v", providerName, err, err)
		return false
	}
	if apiErr.StatusCode != http.StatusTooManyRequests {
		t.Errorf("%s status=%d, want %d", providerName, apiErr.StatusCode, http.StatusTooManyRequests)
		return false
	}
	if apiErr.EffectiveScope() != ErrorScopeProvider || !apiErr.IsRetryable() || !IsProviderFault(apiErr) {
		t.Errorf("%s metadata inconsistent: %+v scope=%q retryable=%v fault=%v", providerName, apiErr, apiErr.EffectiveScope(), apiErr.IsRetryable(), IsProviderFault(apiErr))
		return false
	}
	if apiErr.RetryAfter < 16*time.Second || apiErr.RetryAfter > 18*time.Second {
		t.Errorf("%s Retry-After=%s, want ~17s", providerName, apiErr.RetryAfter)
		return false
	}
	return true
}

func TestNilAPIErrorReceiverIsSafe(t *testing.T) {
	var err *APIError
	if err.Error() != "<nil provider error>" || err.EffectiveScope() != ErrorScopeProvider || err.IsRetryable() || err.Unwrap() != nil {
		t.Fatalf("nil APIError receiver was not safe")
	}
}

func TestLocalFetcherRejectsOversizedBodyAndRedactsURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxLocalFetchBytes+1))
	}))
	defer srv.Close()

	secretURL := srv.URL + "/large?token=secret-value"
	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, srv.Client())
	_, err := lf.Fetch(context.Background(), FetchRequest{URL: secretURL})
	if err == nil || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected oversized response error, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "?token=") {
		t.Fatalf("oversized response error leaked URL query: %v", err)
	}
}

func TestLocalFetcherMalformedURLErrorRedactsURL(t *testing.T) {
	lf := NewLocalFetcherWithClient(config.FetchConfig{AllowPrivateURLs: true}, http.DefaultClient)
	_, err := lf.Fetch(context.Background(), FetchRequest{URL: "://bad-host?token=secret-value"})
	if err == nil {
		t.Fatal("expected malformed URL error")
	}
	if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "?token=") {
		t.Fatalf("malformed URL error leaked URL query: %v", err)
	}
}
