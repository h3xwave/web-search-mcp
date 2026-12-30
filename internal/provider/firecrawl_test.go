package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestFirecrawlSearchAndFetch(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fc-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/search":
			var body struct {
				Query string `json:"query"`
				Limit int    `json:"limit"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode search: %v", err)
				http.Error(w, "bad search body", http.StatusBadRequest)
				return
			}
			if body.Query != "go firecrawl" || body.Limit != 2 {
				t.Errorf("search body = %+v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"web":[{"title":"Firecrawl","url":"https://firecrawl.dev","description":"API docs","metadata":{"publishedTime":"2026-01-01"}}]}}`))
		case "/v2/scrape":
			var body struct {
				URL     string   `json:"url"`
				Formats []string `json:"formats"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode scrape: %v", err)
				http.Error(w, "bad scrape body", http.StatusBadRequest)
				return
			}
			if body.URL != "https://example.com" || len(body.Formats) != 1 || body.Formats[0] != "markdown" {
				t.Errorf("scrape body = %+v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# Example\\n\\ncontent","metadata":{"title":"Example","sourceURL":"https://example.com","url":"https://example.com/final"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := NewFirecrawl(config.FirecrawlConfig{
		Enabled: true, APIKeys: []string{"fc-test"}, BaseURL: server.URL + "/v2", KeyStrategy: "ordered",
	}, server.Client(), time.Minute)

	search, err := p.Search(context.Background(), SearchRequest{Query: "go firecrawl", Count: 2})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(search.Results) != 1 || search.Results[0].URL != "https://firecrawl.dev" {
		t.Fatalf("search results = %+v", search.Results)
	}
	fetched, err := p.Fetch(context.Background(), FetchRequest{URL: "https://example.com"})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if fetched.Title != "Example" || fetched.URL != "https://example.com/final" || !strings.Contains(fetched.Content, "content") {
		t.Fatalf("fetch response = %+v", fetched)
	}
}

func TestFirecrawlRejectsEmptyInput(t *testing.T) {
	p := NewFirecrawl(config.FirecrawlConfig{Enabled: true, APIKeys: []string{"fc-test"}}, http.DefaultClient, time.Minute)
	if _, err := p.Search(context.Background(), SearchRequest{}); err == nil {
		t.Fatal("empty query should fail")
	}
	if _, err := p.Fetch(context.Background(), FetchRequest{}); err == nil {
		t.Fatal("empty URL should fail")
	}
}

func TestFirecrawlScrapeAcceptsMetadataTitleArray(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# Body","metadata":{"title":["First title","Second title"],"url":"https://example.com/final"}}}`))
	}))
	defer server.Close()
	p := NewFirecrawl(config.FirecrawlConfig{
		Enabled: true, APIKeys: []string{"fc-test"}, BaseURL: server.URL, KeyStrategy: "ordered",
	}, server.Client(), time.Minute)
	got, err := p.Fetch(context.Background(), FetchRequest{URL: "https://example.com"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if got.Title != "First title | Second title" {
		t.Fatalf("title = %q, want joined metadata title", got.Title)
	}
}

func TestFirecrawlInvalidSuccessfulResponsesDoNotCoolKeys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		fetch  bool
	}{
		{name: "malformed search json", status: http.StatusOK, body: "{", fetch: false},
		{name: "unsuccessful search envelope", status: http.StatusOK, body: `{"success":false,"error":"search failed"}`, fetch: false},
		{name: "empty scrape markdown", status: http.StatusOK, body: `{"success":true,"data":{"markdown":"","metadata":{}}}`, fetch: true},
		{name: "target 404 scrape status", status: http.StatusOK, body: `{"success":true,"data":{"markdown":"Not Found","metadata":{"statusCode":404}}}`, fetch: true},
		{name: "unsupported site 403", status: http.StatusForbidden, body: `{"success":false,"code":"UNSUPPORTED_SITE","error":"site not supported"}`, fetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			p := NewFirecrawl(config.FirecrawlConfig{
				Enabled: true, APIKeys: []string{"fc-one", "fc-two"}, BaseURL: server.URL, KeyStrategy: "ordered",
			}, server.Client(), time.Minute)
			var err error
			if tc.fetch {
				_, err = p.Fetch(context.Background(), FetchRequest{URL: "https://example.com"})
			} else {
				_, err = p.Search(context.Background(), SearchRequest{Query: "firecrawl"})
			}
			server.Close()
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if calls.Load() != 1 {
				t.Fatalf("non-retryable response should not rotate keys, calls=%d", calls.Load())
			}
			healthy, total, _ := p.Headroom()
			if total != 2 || healthy != 2 {
				t.Fatalf("non-retryable response cooled a key: healthy=%d total=%d", healthy, total)
			}
		})
	}
}
