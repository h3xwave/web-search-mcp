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

func TestDoubaoSearchContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer db-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["Query"] != "go" || body["SearchType"] != "web" {
			t.Fatalf("body = %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"Result\":{\"WebResults\":[{\"Title\":\"Go\",\"Url\":\"https://go.dev\",\"Summary\":\"docs\"}]}}"))
	}))
	defer server.Close()
	p := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-test"}, BaseURL: server.URL}, server.Client(), time.Minute)
	resp, err := p.Search(context.Background(), SearchRequest{Query: "go", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://go.dev" {
		t.Fatalf("results = %+v", resp.Results)
	}
}

func TestDoubaoRejectsEmptyQuery(t *testing.T) {
	p := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-test"}}, http.DefaultClient, time.Minute)
	if _, err := p.Search(context.Background(), SearchRequest{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestDoubaoTimeRangeLeavesUnconstrainedQueriesUnfiltered(t *testing.T) {
	if got := doubaoTimeRange(SearchRequest{Query: "go"}); got != "" {
		t.Fatalf("unconstrained query got time range %q", got)
	}
	cases := []struct {
		req  SearchRequest
		want string
	}{
		{SearchRequest{RecencyDays: 1}, "OneDay"},
		{SearchRequest{RecencyDays: 7}, "OneWeek"},
		{SearchRequest{RecencyDays: 31}, "OneMonth"},
		{SearchRequest{RecencyDays: 32}, "OneYear"},
		{SearchRequest{TimeRange: "week"}, "OneWeek"},
	}
	for _, tc := range cases {
		if got := doubaoTimeRange(tc.req); got != tc.want {
			t.Errorf("request %+v got %q want %q", tc.req, got, tc.want)
		}
	}
}

func TestDoubaoTimeRangePrefersExplicitRange(t *testing.T) {
	if got := doubaoTimeRange(SearchRequest{TimeRange: "week"}); got != "OneWeek" {
		t.Fatalf("time range = %q", got)
	}
	if got := doubaoTimeRange(SearchRequest{TimeRange: "month"}); got != "OneMonth" {
		t.Fatalf("time range = %q", got)
	}
	if got := doubaoTimeRange(SearchRequest{}); got != "" {
		t.Fatalf("unrestricted time range = %q", got)
	}
}

func TestDoubaoRequestErrorDoesNotRotateKeys(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ResponseMetadata":{"Error":{"CodeN":10400,"Code":"InvalidParameter","Message":"bad parameter"}}}`))
	}))
	defer server.Close()
	p := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-one", "db-two"}, BaseURL: server.URL}, server.Client(), time.Minute)
	_, err := p.Search(context.Background(), SearchRequest{Query: "go"})
	if err == nil || !strings.Contains(err.Error(), "10400") {
		t.Fatalf("expected coded request error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("request error should not rotate keys, calls=%d", calls)
	}
	healthy, total, _ := p.Headroom()
	if healthy != 2 || total != 2 {
		t.Fatalf("request error cooled a key: healthy=%d total=%d", healthy, total)
	}
}
