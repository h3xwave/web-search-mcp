package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestExaSearchParsesHighlightsAndFailsOverKeys(t *testing.T) {
	fixedNow := time.Unix(1767000000, 0)
	wantStart := fixedNow.Add(-7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/search" {
			t.Errorf("unexpected Exa request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got == "Bearer exa-bad-1111" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid api key"})
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer exa-good-2222" {
			t.Errorf("Authorization = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode Exa request: %v", err)
		}
		if body["query"] != "exa query" || body["type"] != "auto" {
			t.Errorf("unexpected Exa query/type: %v", body)
		}
		if got, ok := body["numResults"].(float64); !ok || got != 7 {
			t.Errorf("numResults = %v, want 7", body["numResults"])
		}
		if got := fmt.Sprint(body["includeDomains"]); got != "[example.com]" {
			t.Errorf("includeDomains = %v", body["includeDomains"])
		}
		if got := fmt.Sprint(body["excludeDomains"]); got != "[bad.example]" {
			t.Errorf("excludeDomains = %v", body["excludeDomains"])
		}
		if body["startPublishedDate"] != wantStart {
			t.Errorf("startPublishedDate = %v, want %s", body["startPublishedDate"], wantStart)
		}
		contents, _ := body["contents"].(map[string]any)
		if contents["highlights"] != true {
			t.Errorf("contents.highlights = %v, want true", contents["highlights"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{
				"title":         "Exa Result",
				"url":           "https://example.com/a",
				"publishedDate": "2026-12-01T00:00:00.000Z",
				"highlights":    []string{"first highlight", "second highlight"},
			}},
		})
	}))
	defer srv.Close()

	exa := NewExa(config.ExaConfig{
		Enabled:     true,
		APIKeys:     []string{"exa-bad-1111", "exa-good-2222"},
		KeyStrategy: "ordered",
		BaseURL:     srv.URL,
		SearchType:  "auto",
	}, srv.Client(), time.Hour)
	exa.now = func() time.Time { return fixedNow }

	resp, err := exa.Search(context.Background(), SearchRequest{
		Query:          "exa query",
		Count:          7,
		AllowedDomains: []string{"example.com"},
		BlockedDomains: []string{"bad.example"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("Exa search failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected bad-key failover then success, got %d calls", calls.Load())
	}
	if resp.Provider != "exa" || resp.KeyHint != config.MaskKey("exa-good-2222") {
		t.Fatalf("unexpected Exa response metadata: %+v", resp)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("unexpected Exa results: %+v", resp.Results)
	}
	item := resp.Results[0]
	if item.Title != "Exa Result" || item.URL != "https://example.com/a" ||
		item.Snippet != "first highlight\nsecond highlight" ||
		item.PublishedAt != "2026-12-01T00:00:00.000Z" {
		t.Fatalf("unexpected Exa item: %+v", item)
	}
	if len(item.Sources) != 1 || item.Sources[0] != "exa" {
		t.Errorf("sources = %v, want [exa]", item.Sources)
	}
	st := exa.Status()
	if len(st.Keys) != 2 || st.Keys[0].State != "cooling" || st.Keys[1].State != "healthy" {
		t.Fatalf("unexpected Exa key states: %+v", st.Keys)
	}
}

func TestExaCanceledRequestDoesNotCoolKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	exa := NewExa(config.ExaConfig{
		Enabled:     true,
		APIKeys:     []string{"exa-key-1111"},
		KeyStrategy: "ordered",
		BaseURL:     srv.URL,
		SearchType:  "auto",
	}, srv.Client(), time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := exa.Search(ctx, SearchRequest{Query: "q", Count: 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline, got %T: %v", err, err)
	}
	st := exa.Status()
	if len(st.Keys) != 1 || st.Keys[0].Failures != 0 || st.Keys[0].State != "healthy" {
		t.Fatalf("caller cancellation must not penalize the key: %+v", st.Keys)
	}
}

func TestYouSearchFiltersDomainsAndRotatesKeys(t *testing.T) {
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/search" {
			t.Errorf("unexpected You.com request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("X-API-Key"); got == "you-bad-1111" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"detail": "bad api key"})
			return
		}
		if got := r.Header.Get("X-API-Key"); got != "you-good-2222" {
			t.Errorf("X-API-Key = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode You.com request: %v", err)
		}
		if body["query"] != "you query" || body["freshness"] != "week" {
			t.Errorf("unexpected You.com query/freshness: %v", body)
		}
		if got, ok := body["count"].(float64); !ok || got != 8 {
			t.Errorf("count = %v, want 8", body["count"])
		}
		if body["country"] != "US" || body["language"] != "ZH-HANS" || body["safesearch"] != "moderate" {
			t.Errorf("unexpected You.com locale/safesearch: %v", body)
		}
		if got := fmt.Sprint(body["include_domains"]); got != "[example.com news.example.com]" {
			t.Errorf("include_domains = %v", body["include_domains"])
		}
		if _, ok := body["exclude_domains"]; ok {
			t.Errorf("include_domains and exclude_domains must not be sent together: %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": map[string]any{
				"web": []map[string]any{
					{"url": "https://blocked.example/x", "title": "Blocked", "description": "blocked"},
					{
						"url":      "https://example.com/a",
						"title":    "You Result",
						"snippets": []string{"snip1", "snip2"},
						"page_age": "2 days ago",
					},
					{
						"url":         "https://news.example.com/b",
						"title":       "News Result",
						"description": "desc",
						"page_age":    "1 day ago",
					},
				},
			},
		})
	}))
	defer srv.Close()

	you := NewYou(config.YouConfig{
		Enabled:     true,
		APIKeys:     []string{"you-bad-1111", "you-good-2222"},
		KeyStrategy: "ordered",
		BaseURL:     srv.URL,
		Country:     "us",
		Language:    "zh-hans",
		SafeSearch:  "moderate",
	}, srv.Client(), time.Hour)

	resp, err := you.Search(context.Background(), SearchRequest{
		Query:          "you query",
		Count:          8,
		AllowedDomains: []string{"example.com", "news.example.com"},
		BlockedDomains: []string{"blocked.example"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("You.com search failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected bad-key failover then success, got %d calls", calls.Load())
	}
	if resp.Provider != "you" || resp.KeyHint != config.MaskKey("you-good-2222") {
		t.Fatalf("unexpected You.com response metadata: %+v", resp)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected blocked result removed locally, got %+v", resp.Results)
	}
	first := resp.Results[0]
	if first.Title != "You Result" || first.URL != "https://example.com/a" ||
		first.Snippet != "snip1\nsnip2" || first.PublishedAt != "2 days ago" {
		t.Fatalf("unexpected first You.com result: %+v", first)
	}
	second := resp.Results[1]
	if second.Title != "News Result" || second.Snippet != "desc" {
		t.Fatalf("unexpected second You.com result: %+v", second)
	}
	st := you.Status()
	if len(st.Keys) != 2 || st.Keys[0].State != "cooling" || st.Keys[1].State != "healthy" {
		t.Fatalf("unexpected You.com key states: %+v", st.Keys)
	}
}

func TestDuckSearchParsesHTMLFiltersAndDecodesRedirects(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected Duck request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		q := r.URL.Query()
		if q.Get("q") != "test query -site:bad.com" {
			t.Errorf("Duck q = %q", q.Get("q"))
		}
		if q.Get("kl") != "us-en" || q.Get("kp") != "-1" || q.Get("df") != "w" {
			t.Errorf("unexpected Duck params: kl=%q kp=%q df=%q", q.Get("kl"), q.Get("kp"), q.Get("df"))
		}
		if got := r.Header.Get("User-Agent"); got != "duck-test-agent" {
			t.Errorf("User-Agent = %q", got)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>
<div class="result result--ad"><a class="result__a" href="https://duckduckgo.com/y.js?ad=1">Ad</a><div class="result__snippet">buy</div></div>
<div class="result results_links"><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com%2Farticle%3Fa%3D1%26b%3D2&amp;rut=abc">First <b>Result</b></a><a class="result__snippet" href="#">Snippet <b>one</b></a></div>
<div class="result"><a class="result__a" href="https://second.example/page">Second Result</a><div class="result__snippet">Snippet two</div></div>
</body></html>`))
	}))
	defer srv.Close()

	duck := NewDuck(config.DuckConfig{
		Enabled:    true,
		BaseURL:    srv.URL,
		Region:     "us-en",
		SafeSearch: "moderate",
		UserAgent:  "duck-test-agent",
	}, srv.Client())
	resp, err := duck.Search(context.Background(), SearchRequest{
		Query:          "test query",
		Count:          5,
		AllowedDomains: []string{"example.com", "second.example"},
		BlockedDomains: []string{"bad.com"},
		RecencyDays:    7,
	})
	if err != nil {
		t.Fatalf("Duck search failed: %v", err)
	}
	if gotQuery == "" {
		t.Fatalf("duck request was not sent")
	}
	if resp.Provider != "duck" || resp.Query != "test query" {
		t.Fatalf("unexpected Duck response metadata: %+v", resp)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 organic Duck results, got %+v", resp.Results)
	}
	first := resp.Results[0]
	if first.Title != "First Result" || first.URL != "https://example.com/article?a=1&b=2" || first.Snippet != "Snippet one" {
		t.Fatalf("unexpected first Duck result: %+v", first)
	}
	if second := resp.Results[1]; second.Title != "Second Result" || second.Snippet != "Snippet two" {
		t.Fatalf("unexpected second Duck result: %+v", second)
	}
	if len(first.Sources) != 1 || first.Sources[0] != "duck" {
		t.Errorf("sources = %v, want [duck]", first.Sources)
	}
}

func TestDuckChallengeAndNoResults(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantErr   bool
		wantCount int
	}{
		{
			name:    "anti-bot challenge",
			body:    `<html><body><div class="anomaly-modal">DuckDuckGo bots use an anomaly check</div></body></html>`,
			wantErr: true,
		},
		{
			name:      "no results",
			body:      `<html><body><div class="no-results">No results.</div></body></html>`,
			wantCount: 0,
		},
		{
			name:    "unparseable page",
			body:    `<html><body><div>something else</div></body></html>`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			duck := NewDuck(config.DuckConfig{Enabled: true, BaseURL: srv.URL, SafeSearch: "moderate"}, srv.Client())
			resp, err := duck.Search(context.Background(), SearchRequest{Query: "q", Count: 5})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got response %+v", resp)
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("expected APIError, got %T: %v", err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(resp.Results) != tc.wantCount {
				t.Fatalf("results = %d, want %d", len(resp.Results), tc.wantCount)
			}
		})
	}
}

func TestNewSearchProviderNotConfigured(t *testing.T) {
	if NewExa(config.ExaConfig{Enabled: true}, http.DefaultClient, time.Hour).Configured() {
		t.Errorf("Exa without keys must not be configured")
	}
	if NewYou(config.YouConfig{Enabled: true}, http.DefaultClient, time.Hour).Configured() {
		t.Errorf("You.com without keys must not be configured")
	}
	if !NewDuck(config.DuckConfig{Enabled: true}, http.DefaultClient).Configured() {
		t.Errorf("Duck should be configured without keys")
	}
	if strings.TrimSpace((&Duck{cfg: config.DuckConfig{Enabled: true}}).Status().Name) != "duck" {
		t.Errorf("unexpected Duck status")
	}
}

func TestNewSearchProvidersRejectOversizedResponses(t *testing.T) {
	cases := []struct {
		name string
		path string
		body []byte
		call func(*testing.T, *httptest.Server)
	}{
		{
			name: "exa",
			path: "/search",
			body: make([]byte, exaMaxResponseBytes+1),
			call: func(t *testing.T, srv *httptest.Server) {
				e := NewExa(config.ExaConfig{
					Enabled:     true,
					APIKeys:     []string{"exa-test-key"},
					KeyStrategy: "ordered",
					BaseURL:     srv.URL,
					SearchType:  "auto",
				}, srv.Client(), time.Hour)
				_, err := e.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
				assertOversizedResponseError(t, err, exaProviderName)
			},
		},
		{
			name: "you",
			path: "/v1/search",
			body: make([]byte, youMaxResponseBytes+1),
			call: func(t *testing.T, srv *httptest.Server) {
				y := NewYou(config.YouConfig{
					Enabled:     true,
					APIKeys:     []string{"you-test-key"},
					KeyStrategy: "ordered",
					BaseURL:     srv.URL,
				}, srv.Client(), time.Hour)
				_, err := y.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
				assertOversizedResponseError(t, err, youProviderName)
			},
		},
		{
			name: "duck",
			path: "/",
			body: make([]byte, duckMaxResponseBytes+1),
			call: func(t *testing.T, srv *httptest.Server) {
				d := NewDuck(config.DuckConfig{Enabled: true, BaseURL: srv.URL}, srv.Client())
				_, err := d.Search(context.Background(), SearchRequest{Query: "q", Count: 1})
				assertOversizedResponseError(t, err, duckProviderName)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Fatalf("request path = %q, want %q", r.URL.Path, tc.path)
				}
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			tc.call(t, srv)
		})
	}
}

func assertOversizedResponseError(t *testing.T, err error, providerName string) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("%s oversized response error = %T: %v, want *APIError", providerName, err, err)
	}
	if apiErr.Provider != providerName || apiErr.StatusCode != http.StatusBadGateway || !strings.Contains(apiErr.Message, "maximum size") {
		t.Fatalf("%s oversized response error = %+v", providerName, apiErr)
	}
}

func TestTavilyImageSearchObjectsAndStrings(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "Bearer tvly-bad-1111" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"detail": "invalid key"})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode Tavily image request: %v", err)
		}
		if body["include_images"] != true || body["include_image_descriptions"] != true {
			t.Errorf("expected include_images & include_image_descriptions true, got %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query": "gopher",
			"images": []any{
				map[string]any{"url": "https://img.example/1.png", "description": "Blue gopher"},
				"https://img.example/2.jpg",
				map[string]any{"url": "https://img.example/1.png", "description": "Duplicate"},
				"https://img.example/3.webp",
			},
		})
	}))
	defer srv.Close()

	tv := NewTavily(config.TavilyConfig{
		Enabled:     true,
		APIKeys:     []string{"tvly-bad-1111", "tvly-good-2222"},
		KeyStrategy: "ordered",
		BaseURL:     srv.URL,
		SearchDepth: "basic",
	}, srv.Client())

	resp, err := tv.SearchImages(context.Background(), ImageSearchRequest{
		Query: "gopher",
		Count: 2,
	})
	if err != nil {
		t.Fatalf("Tavily SearchImages failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected key failover (2 calls), got %d", calls.Load())
	}
	if resp.Provider != "tavily" || resp.KeyHint != config.MaskKey("tvly-good-2222") {
		t.Fatalf("unexpected metadata: %+v", resp)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 deduplicated capped results, got %+v", resp.Results)
	}
	if resp.Results[0].ImageURL != "https://img.example/1.png" || resp.Results[0].Title != "Blue gopher" {
		t.Fatalf("unexpected first image: %+v", resp.Results[0])
	}
	if resp.Results[1].ImageURL != "https://img.example/2.jpg" || resp.Results[1].Title != "" {
		t.Fatalf("unexpected second image: %+v", resp.Results[1])
	}
}

func TestDuckImageSearchParsesVQDAndNormalizesHost(t *testing.T) {
	initBase, apiURL, err := duckImageEndpoints("https://html.duckduckgo.com/html/")
	if err != nil {
		t.Fatalf("duckImageEndpoints error: %v", err)
	}
	if initBase != "https://duckduckgo.com" || apiURL != "https://duckduckgo.com/i.js" {
		t.Fatalf("duckImageEndpoints normalized = (%q, %q)", initBase, apiURL)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			if r.URL.Query().Get("iax") != "images" || r.URL.Query().Get("ia") != "images" {
				t.Errorf("missing image bootstrap params: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`<html><script>vqd='4-987654321';</script></html>`))
		case "/i.js":
			q := r.URL.Query()
			if q.Get("vqd") != "4-987654321" || q.Get("o") != "json" || q.Get("l") != "jp-jp" || q.Get("p") != "-1" {
				t.Errorf("unexpected /i.js query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"title":     "Mount Fuji",
						"image":     "https://img.example/fuji.jpg",
						"thumbnail": "https://thumb.example/fuji.jpg",
						"url":       "https://src.example/fuji",
						"width":     1200,
						"height":    800,
					},
					{"title": "Empty", "image": ""},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	duck := NewDuck(config.DuckConfig{
		Enabled:    true,
		BaseURL:    srv.URL,
		Region:     "jp-jp",
		SafeSearch: "moderate",
	}, srv.Client())

	resp, err := duck.SearchImages(context.Background(), ImageSearchRequest{Query: "mount fuji", Count: 5})
	if err != nil {
		t.Fatalf("Duck SearchImages failed: %v", err)
	}
	if resp.Provider != "duck" || len(resp.Results) != 1 {
		t.Fatalf("unexpected Duck image response: %+v", resp)
	}
	got := resp.Results[0]
	if got.Title != "Mount Fuji" || got.ImageURL != "https://img.example/fuji.jpg" || got.SourceURL != "https://src.example/fuji" || got.Width != 1200 {
		t.Fatalf("unexpected Duck image item: %+v", got)
	}

	challengeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><div class="anomaly-modal">bots use duckduckgo</div></html>`))
	}))
	defer challengeSrv.Close()

	blockedDuck := NewDuck(config.DuckConfig{Enabled: true, BaseURL: challengeSrv.URL}, challengeSrv.Client())
	_, err = blockedDuck.SearchImages(context.Background(), ImageSearchRequest{Query: "fuji"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 APIError on Duck image challenge, got %T: %v", err, err)
	}
}
