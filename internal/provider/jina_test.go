package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	}, srv.Client())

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
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key"}, http.DefaultClient)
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
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key"}, http.DefaultClient)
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
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client())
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
	j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client())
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
		j := NewJina(config.JinaConfig{Enabled: true, APIKey: "jina-test-key", SearchBaseURL: srv.URL, ReaderBaseURL: srv.URL}, srv.Client())
		_, err := j.Search(context.Background(), SearchRequest{Query: "error response"})
		srv.Close()
		if err == nil || !IsProviderFault(err) {
			t.Errorf("body %q should be a provider fault, got %v", body, err)
		}
	}
}
