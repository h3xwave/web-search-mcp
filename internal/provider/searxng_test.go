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

func TestSearXNGSearchAndFilters(t *testing.T) {
	var gotQ string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query().Get("q")
		if got := r.URL.Query().Get("format"); got != "json" {
			t.Errorf("format = %q", got)
		}
		if got := r.URL.Query().Get("time_range"); got != "week" {
			t.Errorf("time_range = %q", got)
		}
		if got := r.URL.Query().Get("categories"); got != "general" {
			t.Errorf("categories = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
			{"title": "Docs", "url": "https://docs.example.com/a", "content": "A", "engines": []string{"google", "bing"}},
			{"title": "Blocked", "url": "https://other.example.com/b", "content": "B"},
			{"title": "BadScheme", "url": "javascript:alert(1)", "content": "C"},
		}})
	}))
	defer server.Close()

	p := NewSearXNG(config.SearXNGConfig{
		Enabled: true, BaseURL: server.URL, Categories: "general", SafeSearch: 1,
	}, server.Client())
	resp, err := p.Search(context.Background(), SearchRequest{
		Query: "golang", Count: 2, RecencyDays: 7,
		AllowedDomains: []string{"example.com"}, BlockedDomains: []string{"other.example.com"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if !strings.Contains(gotQ, "site:example.com") || !strings.Contains(gotQ, "-site:other.example.com") {
		t.Fatalf("expected site:/-site: forwarded in upstream q, got %q", gotQ)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://docs.example.com/a" {
		t.Fatalf("results = %+v", resp.Results)
	}
	if len(resp.Results[0].Sources) != 3 || resp.Results[0].Sources[1] != "google" || resp.Results[0].Sources[2] != "bing" {
		t.Fatalf("sources = %+v", resp.Results[0].Sources)
	}
}

func TestSearXNGRejectsEmptyQuery(t *testing.T) {
	p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: "http://127.0.0.1:8888"}, http.DefaultClient)
	if _, err := p.Search(context.Background(), SearchRequest{}); err == nil {
		t.Fatal("expected empty-query error")
	}
}

func TestSearXNGRequiresValidConfiguredURL(t *testing.T) {
	for _, raw := range []string{"not a URL", "ftp://searxng.local", "file:///etc/passwd"} {
		p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: raw}, http.DefaultClient)
		if p.Configured() {
			t.Fatalf("URL %q should not be configured", raw)
		}
	}
	p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: "https://user:secret@searx.example:8888?token=abc"}, http.DefaultClient)
	if got := p.Status().BaseURL; got != "https://searx.example:8888" {
		t.Fatalf("Status().BaseURL leaked credentials: %q", got)
	}
}

func TestSearXNGUnresponsiveEnginesAnd403Hint(t *testing.T) {
	t.Run("all engines unresponsive fails over", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[],"unresponsive_engines":[["google","CAPTCHA"],["bing","timeout"]]}`))
		}))
		defer srv.Close()
		p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: srv.URL}, srv.Client())
		_, err := p.Search(context.Background(), SearchRequest{Query: "test"})
		if err == nil || !strings.Contains(err.Error(), "google: CAPTCHA") {
			t.Fatalf("expected unresponsive_engines error, got %v", err)
		}
	})

	t.Run("403 returns json format hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "<html>Forbidden</html>", http.StatusForbidden)
		}))
		defer srv.Close()
		p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: srv.URL}, srv.Client())
		_, err := p.Search(context.Background(), SearchRequest{Query: "test"})
		if err == nil || !strings.Contains(err.Error(), "search.formats") {
			t.Fatalf("expected 403 search.formats hint, got %v", err)
		}
	})
}
