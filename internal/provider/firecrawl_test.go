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
				t.Fatalf("decode search: %v", err)
			}
			if body.Query != "go firecrawl" || body.Limit != 2 {
				t.Fatalf("search body = %+v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"web":[{"title":"Firecrawl","url":"https://firecrawl.dev","description":"API docs","metadata":{"publishedTime":"2026-01-01"}}]}}`))
		case "/v2/scrape":
			var body struct {
				URL     string   `json:"url"`
				Formats []string `json:"formats"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode scrape: %v", err)
			}
			if body.URL != "https://example.com" || len(body.Formats) != 1 || body.Formats[0] != "markdown" {
				t.Fatalf("scrape body = %+v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# Example\\n\\ncontent","metadata":{"title":"Example","sourceURL":"https://example.com"}}}`))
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
	if fetched.Title != "Example" || !strings.Contains(fetched.Content, "content") {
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
		name  string
		body  string
		fetch bool
	}{
		{name: "malformed search json", body: "{", fetch: false},
		{name: "empty scrape markdown", body: `{"success":true,"data":{"markdown":"","metadata":{}}}`, fetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			p := NewFirecrawl(config.FirecrawlConfig{
				Enabled: true, APIKeys: []string{"fc-one", "fc-two"}, BaseURL: server.URL, KeyStrategy: "ordered",
			}, server.Client(), time.Minute)
			if tc.fetch {
				_, _ = p.Fetch(context.Background(), FetchRequest{URL: "https://example.com"})
			} else {
				_, _ = p.Search(context.Background(), SearchRequest{Query: "firecrawl"})
			}
			server.Close()
			if calls.Load() != 1 {
				t.Fatalf("invalid successful response should not rotate keys, calls=%d", calls.Load())
			}
			healthy, total, _ := p.Headroom()
			if total != 2 || healthy != 2 {
				t.Fatalf("invalid successful response cooled a key: healthy=%d total=%d", healthy, total)
			}
		})
	}
}
