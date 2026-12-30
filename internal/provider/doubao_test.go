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
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if body["Query"] != "go" || body["SearchType"] != "web" {
			t.Errorf("body = %+v", body)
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

func TestDoubaoMissingResultQueryLimitAndCodedErrors(t *testing.T) {
	pLimit := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-one"}}, http.DefaultClient, time.Minute)
	if _, err := pLimit.Search(context.Background(), SearchRequest{Query: strings.Repeat("测", 101)}); err == nil || !strings.Contains(err.Error(), "100") {
		t.Fatalf("expected 100-char query error, got %v", err)
	}

	calls := 0
	srvNil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ResponseMetadata":{}}`))
	}))
	defer srvNil.Close()
	pNil := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-1", "db-2"}, BaseURL: srvNil.URL}, srvNil.Client(), time.Minute)
	if _, err := pNil.Search(context.Background(), SearchRequest{Query: "go"}); err == nil || !strings.Contains(err.Error(), "missing Result") {
		t.Fatalf("expected missing Result error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("missing Result should not rotate keys, calls=%d", calls)
	}
	if healthy, total, _ := pNil.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("missing Result cooled keys: healthy=%d total=%d", healthy, total)
	}

	// Non-2xx coded 700429 rate-limit error rotates to the second key.
	attempt := 0
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt++
		w.Header().Set("Content-Type", "application/json")
		if attempt == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ResponseMetadata":{"Error":{"CodeN":700429,"Message":"rate limited"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"Result":{"WebResults":[{"Title":"Allowed","Url":"https://go.dev/doc","Summary":"ok"},{"Title":"Blocked","Url":"https://spam.example/x","Summary":"skip"}]}}`))
	}))
	defer srv429.Close()
	p429 := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-1", "db-2"}, BaseURL: srv429.URL, KeyStrategy: "ordered"}, srv429.Client(), time.Minute)
	resp, err := p429.Search(context.Background(), SearchRequest{Query: "go", BlockedDomains: []string{"spam.example"}})
	if err != nil {
		t.Fatalf("expected second key to succeed after 700429, got %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://go.dev/doc" {
		t.Fatalf("expected blocked domain filtered locally, got %+v", resp.Results)
	}
	if _, retry, status := doubaoErrorPolicy("10406"); !retry || status != http.StatusPaymentRequired {
		t.Fatalf("10406 policy mismatch: retry=%v status=%d", retry, status)
	}
}
