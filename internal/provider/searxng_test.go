package provider

import (
    "context"
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "testing"

    "github.com/h3xwave/web-search-mcp/internal/config"
)

func TestSearXNGSearchAndFilters(t *testing.T) {
    server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
            {"title": "Docs", "url": "https://docs.example.com/a", "content": "A", "engine": "google"},
            {"title": "Blocked", "url": "https://other.example.com/b", "content": "B"},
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
    if len(resp.Results) != 1 || resp.Results[0].URL != "https://docs.example.com/a" {
        t.Fatalf("results = %+v", resp.Results)
    }
    if len(resp.Results[0].Sources) != 2 || resp.Results[0].Sources[1] != "google" {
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
    p := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: "not a URL"}, http.DefaultClient)
    if p.Configured() {
        t.Fatal("invalid URL should not be configured")
    }
}
