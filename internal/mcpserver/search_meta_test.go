package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/router"
	"github.com/h3xwave/web-search-mcp/internal/stats"
)

func TestFormatSearchResponseRendersMetaLineWhenPresent(t *testing.T) {
	resp := &provider.SearchResponse{
		Provider: "zhihu",
		Results: []provider.SearchResult{
			{
				Title:       "长期使用评测",
				URL:         "https://www.zhihu.com/question/1/answer/2",
				PublishedAt: "2026-12-01",
				Meta:        "知乎回答 · 赞同 3240 · 评论 182 · 作者：张三",
				Snippet:     "四年实测总结。",
			},
			{
				Title:   "站外新闻",
				URL:     "https://www.ithome.com/1",
				Snippet: "正文内容。",
			},
		},
	}
	out := formatSearchResponse(resp, false)
	if !strings.Contains(out, "[知乎回答 · 赞同 3240 · 评论 182 · 作者：张三]\n四年实测总结。") {
		t.Fatalf("expected formatted meta line above snippet, got:\n%s", out)
	}
	if strings.Contains(out, "[]") {
		t.Fatalf("empty Meta should not render brackets:\n%s", out)
	}
}

type stubLargePoolProvider struct {
	name string
	keys []keypool.KeyStatus
}

func (s *stubLargePoolProvider) Name() string     { return s.name }
func (s *stubLargePoolProvider) Configured() bool { return true }
func (s *stubLargePoolProvider) Search(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
	return &provider.SearchResponse{Provider: s.name}, nil
}
func (s *stubLargePoolProvider) Status() provider.ProviderStatus {
	return provider.ProviderStatus{
		Name:        s.name,
		Enabled:     true,
		Configured:  true,
		Supports:    []string{"search"},
		HealthyKeys: len(s.keys) - 1,
		TotalKeys:   len(s.keys),
		Keys:        s.keys,
	}
}

func TestHandleProvidersStatusCompactModeAndProviderFilter(t *testing.T) {
	keys := make([]keypool.KeyStatus, 20)
	for i := range keys {
		st := "healthy"
		if i == 5 {
			st = "half_open"
		}
		keys[i] = keypool.KeyStatus{Index: i, Masked: fmt.Sprintf("jina_…%04d", i), State: st}
	}
	cfg := config.Default()
	cfg.Server.StateFile = ""
	r := router.NewWithProviders(cfg, []provider.Searcher{&stubLargePoolProvider{name: "jina", keys: keys}}, nil)
	s := New(cfg, r)

	// Default compact mode folds 19 healthy keys down to 2 samples + 1 unhealthy, setting omitted_healthy_keys=17.
	res, _, err := s.handleProvidersStatus(context.Background(), nil, providersStatusInput{})
	if err != nil || res.IsError {
		t.Fatalf("compact status err=%v res=%+v", err, res)
	}
	var report router.StatusReport
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &report); err != nil {
		t.Fatalf("unmarshal compact status: %v", err)
	}
	if len(report.Providers) != 1 || len(report.Providers[0].Keys) != 3 || report.Providers[0].OmittedHealthyKeys != 17 {
		t.Fatalf("unexpected compact provider keys: len=%d omitted=%d", len(report.Providers[0].Keys), report.Providers[0].OmittedHealthyKeys)
	}

	// Filtering by provider="jina" returns the full 20-key detail with omitted_healthy_keys=0.
	resFull, _, err := s.handleProvidersStatus(context.Background(), nil, providersStatusInput{Provider: "jina"})
	if err != nil || resFull.IsError {
		t.Fatalf("provider filter status err=%v res=%+v", err, resFull)
	}
	var fullReport router.StatusReport
	if err := json.Unmarshal([]byte(resFull.Content[0].(*mcp.TextContent).Text), &fullReport); err != nil {
		t.Fatalf("unmarshal filtered status: %v", err)
	}
	if len(fullReport.Providers) != 1 || len(fullReport.Providers[0].Keys) != 20 || fullReport.Providers[0].OmittedHealthyKeys != 0 {
		t.Fatalf("unexpected filtered provider keys: len=%d omitted=%d", len(fullReport.Providers[0].Keys), fullReport.Providers[0].OmittedHealthyKeys)
	}
}

func TestHandleProvidersStatusVerboseUnknownAndUnhealthyCap(t *testing.T) {
	keys := make([]keypool.KeyStatus, 20)
	for i := range keys {
		keys[i] = keypool.KeyStatus{Index: i, Masked: fmt.Sprintf("jina_…%04d", i), State: "half_open"}
	}
	cfg := config.Default()
	cfg.Server.StateFile = ""
	r := router.NewWithProviders(cfg, []provider.Searcher{&stubLargePoolProvider{name: "jina", keys: keys}}, nil)
	s := New(cfg, r)
	res, _, err := s.handleProvidersStatus(context.Background(), nil, providersStatusInput{})
	if err != nil || res.IsError {
		t.Fatalf("compact unhealthy status err=%v res=%+v", err, res)
	}
	var report router.StatusReport
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Providers) != 1 || len(report.Providers[0].Keys) != 10 || report.Providers[0].OmittedUnhealthyKeys != 10 {
		t.Fatalf("unexpected unhealthy cap: keys=%d omitted=%d", len(report.Providers[0].Keys), report.Providers[0].OmittedUnhealthyKeys)
	}
	resVerbose, _, err := s.handleProvidersStatus(context.Background(), nil, providersStatusInput{Verbose: true})
	if err != nil || resVerbose.IsError {
		t.Fatalf("verbose status err=%v res=%+v", err, resVerbose)
	}
	var verbose router.StatusReport
	if err := json.Unmarshal([]byte(resVerbose.Content[0].(*mcp.TextContent).Text), &verbose); err != nil {
		t.Fatal(err)
	}
	if len(verbose.Providers[0].Keys) != 20 {
		t.Fatalf("verbose status should keep all keys, got %d", len(verbose.Providers[0].Keys))
	}
	unknown, _, err := s.handleProvidersStatus(context.Background(), nil, providersStatusInput{Provider: "missing"})
	if err != nil || unknown == nil || !unknown.IsError {
		t.Fatalf("unknown provider should return an error result: err=%v res=%+v", err, unknown)
	}
	filtered := compactStatusReport(router.StatusReport{
		Providers:  []provider.ProviderStatus{{Name: "jina"}},
		SyncErrors: map[string]string{"jina": "jina error", "tavily": "tavily error"},
	}, "jina", false)
	if len(filtered.Providers) != 1 || len(filtered.SyncErrors) != 1 || filtered.SyncErrors["jina"] != "jina error" {
		t.Fatalf("provider filter leaked sync errors or providers: %+v", filtered)
	}
	empty := compactStatusReport(router.StatusReport{Providers: []provider.ProviderStatus{{Name: "jina"}}}, "missing", false)
	if empty.Providers == nil || len(empty.Providers) != 0 {
		t.Fatalf("missing filter should produce an empty non-nil provider list: %#v", empty.Providers)
	}
}

func TestFilterStatsMapKeepsConsecutiveFailures(t *testing.T) {
	got := filterStatsMap(map[string]stats.Summary{
		"keenable": {ConsecutiveFailures: 1},
	}, "", false)
	if len(got) != 1 {
		t.Fatalf("zero-traffic stat with consecutive failures was dropped: %+v", got)
	}
}
