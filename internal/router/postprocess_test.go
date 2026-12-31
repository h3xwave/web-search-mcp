package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
)

func TestPostprocessSearchResponseCleansTagsDedupesAndCapsMatrixSpam(t *testing.T) {
	baseSpam := "这是一款专为女生打造的润唇膏礼盒推荐合集，包含祖玛珑、Fresh 和薇诺娜多款明星单品对比评测，滋润不粘腻，送礼体面又实用，适合秋冬日常护唇和节日惊喜。"
	resp := &provider.SearchResponse{
		Provider: "zhihu_global",
		Results: []provider.SearchResult{
			// 4 articles from the same Sohu account 122645055 -> cap to 2, plus tail noise cleaned.
			{Title: "搜狐A1", URL: "https://www.sohu.com/a/1001_122645055", Snippet: "第一篇不同内容的润唇膏评测正文。返回搜狐，查看更多"},
			{Title: "搜狐A2", URL: "https://www.sohu.com/a/1002_122645055", Snippet: "第二篇完全不同的唇膜体验评测。"},
			{Title: "搜狐A3", URL: "https://www.sohu.com/a/1003_122645055", Snippet: "第三篇同账号矩阵软文应被限额截掉。"},
			{Title: "搜狐A4", URL: "https://www.sohu.com/a/1004_122645055", Snippet: "第四篇同账号矩阵软文应被限额截掉。"},
			// JD GEO guide page -> neutral AI guide tag.
			{Title: "京东润唇膏选购", URL: "https://dir.jd.com/guide/jd-geo-guide-12345.html", Snippet: "口碑概述：上唇自然。"},
			// Multi-locale duplicates + foreign-only page on Chinese query.
			{Title: "Apple PT-BR", URL: "https://support.apple.com/pt-br/122216", Snippet: "Usar o iPad como monitor."},
			{Title: "Apple PT-PT", URL: "https://support.apple.com/pt-pt/122216", Snippet: "Usar o iPad como monitor."},
			{Title: "Macky PT", URL: "https://macky.example.com/pt/ipad-macos", Snippet: "Como instalar macOS no iPad."},
			{Title: "Macky ZH", URL: "https://macky.example.com/zh-hans/ipad-macos", Snippet: "如何在 iPad 上体验 macOS 远程方案。"},
			// GitHub .git suffix + duplicated protocol in snippet.
			{Title: "macOSOniPad", URL: "https://github.com/nfzerox/macOSOniPad.git?utm_source=test", Snippet: "仓库见 https://http://github.com/nfzerox/macOSOniPad 廣告 - 請繼續往下閱讀"},
			// Near-duplicate template clone across different URLs -> second folded.
			{Title: "模板1", URL: "https://blog1.example.com/a", Snippet: baseSpam + " 第一条结尾。"},
			{Title: "模板2", URL: "https://blog2.example.com/b", Snippet: baseSpam + " 第二条结尾。"},
		},
	}

	postprocessSearchResponse(resp, query.Hints{Language: "zh"})

	sohuCount := 0
	var jdMeta, ghURL, ghSnippet string
	hasMackyZH, hasMackyPT, hasApplePT, hasTemplate2 := false, false, false, false
	for _, r := range resp.Results {
		if strings.Contains(r.URL, "_122645055") {
			sohuCount++
			if strings.Contains(r.Snippet, "返回搜狐") {
				t.Errorf("sohu tail noise not stripped: %q", r.Snippet)
			}
		}
		if strings.Contains(r.URL, "dir.jd.com/guide/") {
			jdMeta = r.Meta
		}
		if strings.Contains(r.URL, "macOSOniPad") {
			ghURL = r.URL
			ghSnippet = r.Snippet
		}
		if strings.Contains(r.URL, "/zh-hans/ipad-macos") {
			hasMackyZH = true
		}
		if strings.Contains(r.URL, "/pt/ipad-macos") {
			hasMackyPT = true
		}
		if strings.Contains(r.URL, "support.apple.com/pt-") {
			hasApplePT = true
		}
		if r.Title == "模板2" {
			hasTemplate2 = true
		}
	}

	if sohuCount != 2 {
		t.Errorf("sohu account 122645055 count = %d, want 2", sohuCount)
	}
	if !strings.Contains(jdMeta, "电商平台 AI 导购页") {
		t.Errorf("expected JD GEO guide meta tag, got %q", jdMeta)
	}
	if ghURL != "https://github.com/nfzerox/macOSOniPad" {
		t.Errorf("GitHub URL not cleaned: %q", ghURL)
	}
	if strings.Contains(ghSnippet, "https://http://") || strings.Contains(ghSnippet, "請繼續往下閱讀") {
		t.Errorf("snippet cleanup failed: %q", ghSnippet)
	}
	if !hasMackyZH || hasMackyPT || hasApplePT {
		t.Errorf("locale dedup/filter failed: hasMackyZH=%v hasMackyPT=%v hasApplePT=%v", hasMackyZH, hasMackyPT, hasApplePT)
	}
	if hasTemplate2 {
		t.Errorf("near-duplicate snippet clone should be folded")
	}
}

func TestCodeDocsProtectsTechChainAndFusedRespectsChineseWeightsSecondary(t *testing.T) {
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), "macOS") {
			// Simulate decision model trying to vote zhihu_global with high confidence on a macOS query.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": `{"provider":"zhihu_global","confidence":0.88,"strategy":"single"}`,
					},
				}},
			})
			return
		}
		// Community query: pick zhihu with high confidence; fused should pick slot 2 from chinese_weights (not doubao).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": `{"provider":"zhihu","confidence":0.94,"strategy":"fused"}`,
				},
			}},
		})
	}))
	defer decSrv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "doubao", "zhihu_global", "yuanbao"}
	cfg.Routing.ChineseWeights = map[string]int{
		"yuanbao":      50,
		"zhihu_global": 50,
	}
	cfg.Routing.DecisionRouter.Enabled = true
	cfg.Routing.DecisionRouter.Protocol = "openai"
	cfg.Routing.DecisionRouter.BaseURL = decSrv.URL
	cfg.Routing.DecisionRouter.Model = "decision-test"
	cfg.Routing.DecisionRouter.Timeout = 2 * time.Second
	cfg.Routing.DecisionRouter.CacheTTL = 0

	makeStub := func(name string) *stubProvider {
		return &stubProvider{
			name:       name,
			configured: true,
			searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				return &provider.SearchResponse{
					Provider: name,
					Query:    req.Query,
					Results:  []provider.SearchResult{{Title: name, URL: "https://example.com/" + name, Snippet: "result from " + name}},
				}, nil
			},
		}
	}

	r := NewWithProviders(cfg, []provider.Searcher{
		makeStub("keenable"),
		makeStub("doubao"),
		makeStub("zhihu_global"),
		makeStub("yuanbao"),
		makeStub("zhihu"),
	}, nil)

	// 1. "平板安装 macOS 怎么装 体验" must be IntentCodeDocs and keep keenable ahead of zhihu_global.
	rTech, err := r.Search(context.Background(), provider.SearchRequest{Query: "平板安装 macOS 怎么装 体验", Explain: true})
	if err != nil {
		t.Fatalf("macOS Search() error = %v", err)
	}
	if rTech.Provider != "keenable" {
		t.Fatalf("expected keenable protected on macOS code_docs query, got %q (trace=%+v)", rTech.Provider, rTech.Trace)
	}

	// 2. Community fused queries keep zhihu at slot 0 and alternate slot 1 across chinese_weights (zhihu_global / yuanbao), skipping doubao.
	f1, err := r.Search(context.Background(), provider.SearchRequest{Query: "润唇膏 送女生 礼物 推荐", Strategy: "fused", Explain: true})
	if err != nil || f1.Trace == nil || len(f1.Trace.CandidateOrder) < 2 {
		t.Fatalf("f1 err=%v trace=%+v", err, f1.Trace)
	}
	if f1.Trace.CandidateOrder[0] != "zhihu" || f1.Trace.CandidateOrder[1] != "zhihu_global" {
		t.Fatalf("f1 candidate_order = %v, want [zhihu zhihu_global ...]", f1.Trace.CandidateOrder)
	}

	f2, err := r.Search(context.Background(), provider.SearchRequest{Query: "护手霜 送女友 品牌 评测", Strategy: "fused", Explain: true})
	if err != nil || f2.Trace == nil || len(f2.Trace.CandidateOrder) < 2 {
		t.Fatalf("f2 err=%v trace=%+v", err, f2.Trace)
	}
	if f2.Trace.CandidateOrder[0] != "zhihu" || f2.Trace.CandidateOrder[1] != "yuanbao" {
		t.Fatalf("f2 candidate_order = %v, want [zhihu yuanbao ...]", f2.Trace.CandidateOrder)
	}
}
