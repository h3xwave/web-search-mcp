package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestJinaSearchAndReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer jina-test-key" {
			t.Fatalf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/search":
			if got := r.Header.Get("X-Respond-With"); got != "no-content" {
				t.Fatalf("X-Respond-With = %q", got)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["q"] != "golang context" {
				t.Fatalf("query = %#v", body["q"])
			}
			_, _ = w.Write([]byte(`## Go Context
URL: https://go.dev/doc/context
The Go context package docs.

## Another
URL: https://example.com/other
Other result.
`))
		case "/":
			if got := r.Header.Get("Accept"); got != "application/json" {
				t.Fatalf("Accept = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"content": `# Example Page

Rendered Markdown.`,
				"title": "Example Page",
				"url":   "https://example.com/page",
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	j := NewJina(config.JinaConfig{
		Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL,
	}, srv.Client(), time.Hour)

	search, err := j.Search(context.Background(), SearchRequest{Query: "golang context", Count: 2})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(search.Results) != 2 || search.Results[0].URL != "https://go.dev/doc/context" {
		t.Fatalf("unexpected search results: %+v", search.Results)
	}
	if search.Results[0].Title != "Go Context" || !strings.Contains(search.Results[0].Snippet, "context package") {
		t.Fatalf("unexpected first result: %+v", search.Results[0])
	}

	fetch, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if fetch.Title != "Example Page" || fetch.Content != `# Example Page

Rendered Markdown.` {
		t.Fatalf("unexpected fetch response: %+v", fetch)
	}
}

func TestJinaSearchRejectsEmptyQuery(t *testing.T) {
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key"}, http.DefaultClient, time.Hour)
	if _, err := j.Search(context.Background(), SearchRequest{}); err == nil {
		t.Fatal("expected empty-query error")
	}
}

func TestJinaSearchRejectsUnsupportedConstraints(t *testing.T) {
	cases := []SearchRequest{
		{Query: "go", AllowedDomains: []string{"go.dev"}},
		{Query: "go", BlockedDomains: []string{"example.com"}},
		{Query: "go", RecencyDays: 7},
		{Query: "go", TimeRange: "week"},
		{Query: "go", SearchDepth: "advanced"},
		{Query: "go", Mode: "realtime"},
	}
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key"}, http.DefaultClient, time.Hour)
	for _, req := range cases {
		if _, err := j.Search(context.Background(), req); err == nil {
			t.Fatalf("expected unsupported constraint error for %+v", req)
		} else if !strings.Contains(err.Error(), "unsupported search options") {
			t.Fatalf("unexpected error for %+v: %v", req, err)
		}
	}
}

func TestParseJinaSearchNumberedFields(t *testing.T) {
	raw := "[1] Title: Go Context\n[1] URL Source: https://go.dev/doc/context\n[1] Description: Context package docs.\n[1] Published Time: 2025-01-02\n\n[2] Title: Another\n[2] URL Source: https://example.com/other\n[2] Description: Other result.\n"
	got := parseJinaSearchText(raw, 2)
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(got), got)
	}
	if got[0].Title != "Go Context" || got[0].URL != "https://go.dev/doc/context" ||
		!strings.Contains(got[0].Snippet, "Context package docs.") || got[0].PublishedAt != "2025-01-02" {
		t.Fatalf("unexpected first result: %+v", got[0])
	}
	if got[1].Title != "Another" || got[1].URL != "https://example.com/other" ||
		!strings.Contains(got[1].Snippet, "Other result.") {
		t.Fatalf("unexpected second result: %+v", got[1])
	}
}

func TestJinaEmptySearchIsSuccessfulAndEmptyReaderJSONFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search" {
			_, _ = w.Write([]byte("no results"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"content": ""}})
	}))
	defer srv.Close()
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client(), time.Hour)
	got, err := j.Search(context.Background(), SearchRequest{Query: "missing"})
	if err != nil || got == nil || len(got.Results) != 0 {
		t.Fatalf("empty Jina search = %+v, err=%v", got, err)
	}
	if _, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com"}); err == nil {
		t.Fatal("expected empty Jina Reader JSON to fail")
	}
}

func TestJinaReaderRejectsNonJSONSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# raw markdown, not a JSON envelope"))
	}))
	defer srv.Close()
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client(), time.Hour)
	if _, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com"}); err == nil {
		t.Fatal("expected non-JSON Jina Reader 200 to fail")
	}
}

func TestJinaSearchRejectsSuccessfulHTMLAndJSONErrors(t *testing.T) {
	for _, body := range []string{
		"\ufeff <!doctype html><html><title>Just a moment...</title></html>",
		"{\"error\":{\"message\":\"rate limited\"}}",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client(), time.Hour)
		_, err := j.Search(context.Background(), SearchRequest{Query: "error response"})
		srv.Close()
		if err == nil || !IsProviderFault(err) {
			t.Errorf("body %q should be a provider fault, got %v", body, err)
		}
	}
}

func TestJinaMultiKeySearchAndFetchFailover(t *testing.T) {
	const (
		key1 = "jina_primary_key_0001"
		key2 = "jina_backup_key_0002"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/search":
			if auth == "Bearer "+key1 {
				w.Header().Set("Retry-After", "30")
				http.Error(w, `{"message":"rate limited"}`, http.StatusTooManyRequests)
				return
			}
			if auth != "Bearer "+key2 {
				http.Error(w, "unexpected key", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("[1] Title: Go\n[1] URL Source: https://go.dev\n[1] Description: Go docs\n"))
		case "/":
			if auth == "Bearer "+key1 {
				http.Error(w, `{"message":"insufficient balance"}`, http.StatusPaymentRequired)
				return
			}
			if auth != "Bearer "+key2 {
				http.Error(w, "unexpected key", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"title":   "Fetched via Key 2",
				"url":     "https://example.com/ok",
				"content": "# Hello\n\nBody.",
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Search failover on 429 + Retry-After
	js := NewJina(config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{key1, key2},
		KeyStrategy:   "ordered",
		SearchBaseURL: srv.URL,
		ReaderBaseURL: srv.URL,
	}, srv.Client(), time.Hour)

	sResp, err := js.Search(context.Background(), SearchRequest{Query: "golang", Count: 2})
	if err != nil {
		t.Fatalf("Search() failover error = %v", err)
	}
	if len(sResp.Results) != 1 || sResp.KeyHint != config.MaskKey(key2) {
		t.Fatalf("unexpected search failover response: %+v", sResp)
	}
	if healthy, total, _ := js.Headroom(); healthy != 1 || total != 2 {
		t.Fatalf("Search headroom = %d/%d, want 1/2", healthy, total)
	}
	st := js.Status()
	if st.TotalKeys != 2 || st.HealthyKeys != 1 || st.KeyStrategy != "ordered" || len(st.Keys) != 2 {
		t.Fatalf("unexpected Jina status: %+v", st)
	}

	// Fetch failover on 402
	jf := NewJina(config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{key1, key2},
		KeyStrategy:   "ordered",
		SearchBaseURL: srv.URL,
		ReaderBaseURL: srv.URL,
	}, srv.Client(), time.Hour)

	fResp, err := jf.Fetch(context.Background(), FetchRequest{URL: "https://example.com/ok"})
	if err != nil {
		t.Fatalf("Fetch() failover error = %v", err)
	}
	if fResp.Title != "Fetched via Key 2" || fResp.KeyHint != config.MaskKey(key2) {
		t.Fatalf("unexpected fetch failover response: %+v", fResp)
	}
	if healthy, total, _ := jf.Headroom(); healthy != 1 || total != 2 {
		t.Fatalf("Fetch headroom = %d/%d, want 1/2", healthy, total)
	}
}

func TestJinaCancelDoesNotCoolKeys(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	j := NewJina(config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{"jina_cancel_key_0001", "jina_cancel_key_0002"},
		KeyStrategy:   "ordered",
		SearchBaseURL: srv.URL,
		ReaderBaseURL: srv.URL,
	}, srv.Client(), time.Hour)

	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel1()
	if _, err := j.Search(ctx1, SearchRequest{Query: "slow"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Search() err = %v, want DeadlineExceeded", err)
	}
	if healthy, total, _ := j.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("Search timeout cooled keys: headroom = %d/%d, want 2/2", healthy, total)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := j.Fetch(ctx2, FetchRequest{URL: "https://example.com"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch() err = %v, want DeadlineExceeded", err)
	}
	if healthy, total, _ := j.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("Fetch timeout cooled keys: headroom = %d/%d, want 2/2", healthy, total)
	}
}

func TestJinaNonRetryableErrorsDoNotCoolOrRotateKeys(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/search":
			_, _ = w.Write([]byte("<!doctype html><html><title>Error</title></html>"))
		case "/":
			var body jinaReaderBody
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.URL == "https://example.com/422" {
				http.Error(w, `{"message":"unprocessable target"}`, http.StatusUnprocessableEntity)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"content": ""}})
		}
	}))
	defer srv.Close()

	j := NewJina(config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{"jina_nr_key_0001", "jina_nr_key_0002"},
		KeyStrategy:   "ordered",
		SearchBaseURL: srv.URL,
		ReaderBaseURL: srv.URL,
	}, srv.Client(), time.Hour)

	if _, err := j.Search(context.Background(), SearchRequest{Query: "broken"}); err == nil {
		t.Fatal("expected HTML search error")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("non-retryable HTML search rotated across keys: hits=%d, want 1", got)
	}
	if healthy, total, _ := j.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("non-retryable search cooled keys: headroom=%d/%d, want 2/2", healthy, total)
	}

	hits.Store(0)
	if _, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com"}); err == nil {
		t.Fatal("expected empty Reader error")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("non-retryable empty Reader rotated across keys: hits=%d, want 1", got)
	}
	if healthy, total, _ := j.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("non-retryable empty Reader cooled keys: headroom=%d/%d, want 2/2", healthy, total)
	}

	hits.Store(0)
	if _, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com/422"}); err == nil {
		t.Fatal("expected 422 Reader error")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("non-retryable 422 Reader rotated across keys: hits=%d, want 1", got)
	}
	if healthy, total, _ := j.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("non-retryable 422 Reader cooled keys: headroom=%d/%d, want 2/2", healthy, total)
	}
}

func TestJinaPoolStateExportImport(t *testing.T) {
	const (
		key1 = "jina_state_key_0001"
		key2 = "jina_state_key_0002"
	)
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		seen = append(seen, auth)
		if auth == "Bearer "+key1 {
			http.Error(w, "invalid key", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("[1] Title: OK\n[1] URL Source: https://go.dev\n[1] Description: ok\n"))
	}))
	defer srv.Close()

	cfg := config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{key1, key2},
		KeyStrategy:   "ordered",
		SearchBaseURL: srv.URL,
		ReaderBaseURL: srv.URL,
	}
	j1 := NewJina(cfg, srv.Client(), time.Hour)
	if _, err := j1.Search(context.Background(), SearchRequest{Query: "test"}); err != nil {
		t.Fatalf("j1.Search() error = %v", err)
	}
	exported := j1.ExportKeyState()

	seen = nil
	j2 := NewJina(cfg, srv.Client(), time.Hour)
	j2.ImportKeyState(exported)
	if healthy, total, _ := j2.Headroom(); healthy != 1 || total != 2 {
		t.Fatalf("j2 imported headroom = %d/%d, want 1/2", healthy, total)
	}
	resp, err := j2.Search(context.Background(), SearchRequest{Query: "test"})
	if err != nil {
		t.Fatalf("j2.Search() error = %v", err)
	}
	if len(seen) != 1 || seen[0] != "Bearer "+key2 || resp.KeyHint != config.MaskKey(key2) {
		t.Fatalf("j2 should skip cooled key1 immediately; seen=%v hint=%q", seen, resp.KeyHint)
	}
}
