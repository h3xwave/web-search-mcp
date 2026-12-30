package router

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
)

func TestDecisionCandidatesExcludesZhihuSiteOnCodeDocsAndKeepsOnCommunity(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchOrder = []string{"keenable", "exa", "zhihu_global"}

	makeP := func(name string) *stubProvider {
		return &stubProvider{
			name:       name,
			configured: true,
			searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				return &provider.SearchResponse{Provider: name, Query: req.Query}, nil
			},
		}
	}
	r := NewWithProviders(cfg, []provider.Searcher{
		makeP("keenable"),
		makeP("exa"),
		makeP("zhihu_global"),
		makeP("zhihu"),
	}, nil)

	codeHints := query.ParseHints("小米路由器刷机固件开源工具 CLI 怎么用", time.Now())
	if codeHints.Intent != query.IntentCodeDocs {
		t.Fatalf("expected IntentCodeDocs, got %q", codeHints.Intent)
	}
	chain, err := r.resolveSearchChainWithHints("", codeHints)
	if err != nil {
		t.Fatalf("resolveSearchChainWithHints(code) error = %v", err)
	}
	_, codeNames := r.decisionCandidates(chain, codeHints)
	for _, n := range codeNames {
		if n == "zhihu" {
			t.Fatalf("code_docs decisionCandidates should exclude zhihu site search, got %v", codeNames)
		}
	}

	commHints := query.ParseHints("智能门锁 避坑 售后维权怎么样", time.Now())
	chain2, err := r.resolveSearchChainWithHints("", commHints)
	if err != nil {
		t.Fatalf("resolveSearchChainWithHints(community) error = %v", err)
	}
	_, commNames := r.decisionCandidates(chain2, commHints)
	foundZhihu := false
	for _, n := range commNames {
		if n == "zhihu" {
			foundZhihu = true
		}
	}
	if !foundZhihu {
		t.Fatalf("community decisionCandidates should include zhihu site search, got %v", commNames)
	}
}

func TestSearchContextSizeUsesBM25QueryAwareExtraction(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.QueryHints = false
	cfg.Routing.SearchOrder = []string{"stub"}

	fluff := strings.Repeat("这是一段很长的行业背景与市场规模铺垫废话，用于测试不会把真正有用的技术排查结论挤出摘要窗口。", 20)
	useful := "关键避坑结论：这款门锁在零下十度时指纹模块容易失灵，且售后换件周期长达两周。"
	stub := &stubProvider{
		name:       "stub",
		configured: true,
		searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
			return &provider.SearchResponse{
				Provider: "stub",
				Query:    req.Query,
				Results: []provider.SearchResult{{
					Title:   "评测",
					URL:     "https://example.com/review",
					Meta:    "知乎回答 · 赞同 1280 · 评论 95 · 作者：老用户",
					Snippet: fluff + "\n\n" + useful,
				}},
			}, nil
		},
	}

	r := NewWithProviders(cfg, []provider.Searcher{stub}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{
		Query:       "门锁 指纹 售后 避坑",
		ContextSize: "low",
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if !strings.Contains(resp.Results[0].Snippet, "指纹模块容易失灵") {
		t.Fatalf("expected BM25 extraction to preserve relevant passage under low budget, got: %s", resp.Results[0].Snippet)
	}
}
