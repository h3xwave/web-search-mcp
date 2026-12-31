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

	postprocessSearchResponse(resp, query.Hints{Language: "zh"}, "润唇膏 推荐")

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

func TestPostprocessCleansBoilerplateLabelsAndProductNoise(t *testing.T) {
	resp := &provider.SearchResponse{Results: []provider.SearchResult{
		{Title: "央视网", URL: "https://big5.cctv.com/health/a", Snippet: "半夜頻繁自然醒14個原因\n###### 原標題: 睡眠原因\n聯系電話:010-123\nAI生成图"},
		{Title: "润唇膏女排行榜", URL: "https://www.jd.com/phb/1", Snippet: "Dior 004 润唇膏排行榜\n¥ 已有200000人评论"},
		{Title: "润唇油女排行榜", URL: "https://www.jd.com/phb/2", Snippet: "Dior 999 口红排行榜"},
		{Title: "医生问答", URL: "https://www.bohe.cn/ask/1", Snippet: "失眠怎么办"},
	}}
	postprocessSearchResponse(resp, query.Hints{Language: "zh"}, "润唇膏 女 推荐")
	if len(resp.Results) != 3 {
		t.Fatalf("unexpected result count: %+v", resp.Results)
	}
	if strings.Contains(resp.Results[0].Snippet, "聯系電話") || strings.Contains(resp.Results[0].Snippet, "AI生成图") || strings.Contains(resp.Results[0].Snippet, "######") {
		t.Fatalf("boilerplate cleanup failed: %q", resp.Results[0].Snippet)
	}
	for _, item := range resp.Results {
		if strings.Contains(item.URL, "/phb/2") {
			t.Fatalf("obvious product mismatch survived: %+v", item)
		}
		if strings.Contains(item.URL, "/phb/1") && !strings.Contains(item.Meta, "电商排行榜页") {
			t.Fatalf("missing JD source label: %q", item.Meta)
		}
		if strings.Contains(item.URL, "bohe.cn") && !strings.Contains(item.Meta, "医疗问答") {
			t.Fatalf("missing medical source label: %q", item.Meta)
		}
	}
}

func TestPostprocessCollapsesTraditionalMirrorAndDoctorReposts(t *testing.T) {
	resp := &provider.SearchResponse{Results: []provider.SearchResult{
		{Title: "半夜老醒14个原因", URL: "https://cctv.com/a", Snippet: "半夜老醒的常见原因包括压力、环境和睡眠习惯，建议规律作息并减少咖啡因摄入。"},
		{Title: "半夜老醒14個原因", URL: "https://big5.cctv.com/a", Snippet: "半夜老醒的常見原因包括壓力、環境和睡眠習慣，建議規律作息並減少咖啡因攝入。"},
		{Title: "医生回答1", URL: "https://bohe.cn/a/1", Meta: "作者：邵自强 · 医生问答", Snippet: "### 1、睡眠环境\n保持安静，限制卧床时间，必要时遵医嘱使用右佐匹克隆。"},
		{Title: "医生回答2", URL: "https://bohe.cn/a/2", Meta: "作者：邵自强 · 医生问答", Snippet: "### 1、睡眠环境\n保持安静，限制卧床时间，必要时遵医嘱使用右佐匹克隆。"},
	}}
	postprocessSearchResponse(resp, query.Hints{Language: "zh"}, "半夜醒怎么办")
	if len(resp.Results) != 2 {
		t.Fatalf("expected mirror and same-doctor duplicates removed, got %+v", resp.Results)
	}
}

func TestPostprocessCleaningDoesNotRewriteCodeOrMixedProducts(t *testing.T) {
	code := "l := 1\n#include <stdio.h>\n\\*literal*"
	if got := cleanResultSnippet(code); got != code {
		t.Fatalf("code-like snippet was rewritten: %q", got)
	}
	results := []provider.SearchResult{
		{Title: "同一问题回答甲", URL: "https://www.zhihu.com/question/1/answer/1", Meta: "作者：张三 · 知乎回答", Snippet: "独立内容甲"},
		{Title: "同一问题回答乙", URL: "https://www.zhihu.com/question/1/answer/2", Meta: "作者：张三 · 知乎回答", Snippet: "独立内容乙"},
		{Title: "唇膜榜单", URL: "https://www.jd.com/phb/mask", Snippet: "唇膜可作口红打底，适合干燥唇部"},
	}
	resp := &provider.SearchResponse{Results: results}
	postprocessSearchResponse(resp, query.Hints{Language: "zh"}, "润唇膏 口红 对比")
	if len(resp.Results) != 3 {
		t.Fatalf("mixed product query should not drop valid results: %+v", resp.Results)
	}
	if cleanResultSnippet("AI生成图片说明正文") != "AI生成图片说明正文" {
		t.Fatal("normal AI-generated image prose was removed")
	}
	gov := provider.SearchResult{URL: "https://www.gov.cn/news"}
	tagSourceTypeMeta(&gov)
	if !strings.Contains(gov.Meta, "政府/公共机构") {
		t.Fatalf("root gov.cn label missing: %q", gov.Meta)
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
						"content": `{"provider":"zhihu_global","confidence":0.88,"strategy":"fused","rewritten_query":"MUTATED TECH QUERY","time_range":"day","fresh":true}`,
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
	if rTech.Query != "平板安装 macOS 怎么装 体验" {
		t.Fatalf("tech guard applied decision rewrite unexpectedly: query=%q", rTech.Query)
	}
	if rTech.Trace == nil || rTech.Trace.Strategy == "fused" {
		t.Fatalf("tech guard applied decision strategy unexpectedly: trace=%+v", rTech.Trace)
	}
	if rTech.Trace == nil || rTech.Trace.Decision == nil || rTech.Trace.Decision.Fallback != "tech_guard" {
		t.Fatalf("expected tech_guard decision trace when provider selection is protected, got %+v", rTech.Trace)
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

func TestLocaleDedupePreservesQueriesAndCase(t *testing.T) {
	results := []provider.SearchResult{
		{Title: "Video A", URL: "https://www.youtube.com/watch?v=abc123"},
		{Title: "Video B", URL: "https://www.youtube.com/watch?v=def456"},
		{Title: "Case A", URL: "https://example.com/Article/One"},
		{Title: "Case B", URL: "https://example.com/article/one"},
	}
	if got := dedupeMultiLocaleResults(results, "en"); len(got) != len(results) {
		t.Fatalf("distinct query/case results were folded: kept %d of %d: %+v", len(got), len(results), got)
	}
	variants := []provider.SearchResult{
		{Title: "PT", URL: "https://example.com/pt-br/a?id=1"},
		{Title: "EN", URL: "https://example.com/en-us/a?id=1"},
		{Title: "PT2", URL: "https://example.com/pt-br/a?id=2"},
	}
	got := dedupeMultiLocaleResults(variants, "en")
	if len(got) != 2 || got[0].Title != "EN" || got[1].Title != "PT2" {
		t.Fatalf("locale variants folded incorrectly: %+v", got)
	}
}

func TestLocaleSegmentsAmbiguityAndBCP47(t *testing.T) {
	cases := []struct {
		seg  string
		want bool
	}{
		{"it", false}, {"it-it", true}, {"id", false}, {"uk", false},
		{"pt", true}, {"pt-br", true}, {"zh-hans", true}, {"zh-hant-tw", true},
		{"es-419", true}, {"sr-latn-rs", true}, {"uk-ua", true},
		{"no-code", false}, {"hi-fi", false}, {"it-news", false},
	}
	for _, tc := range cases {
		if got := isKnownLocaleSegment(tc.seg); got != tc.want {
			t.Errorf("isKnownLocaleSegment(%q) = %v, want %v", tc.seg, got, tc.want)
		}
	}
	canon, loc := extractLocaleFromURL("https://www.Example.com/PT-BR/Article/One?id=1#frag")
	if canon != "example.com/Article/One?id=1#frag" || loc != "pt-br" {
		t.Fatalf("unexpected locale canonicalization: canonical=%q locale=%q", canon, loc)
	}
	canon, loc = extractLocaleFromURL("https://example.com/it/db/40072.html")
	if loc != "" || !strings.Contains(canon, "/it/db/40072.html") {
		t.Fatalf("ambiguous /it/ path was treated as locale: canonical=%q locale=%q", canon, loc)
	}
}

func TestDetectQueryLocale(t *testing.T) {
	cases := map[string]string{
		"how to install git":       "en",
		"comment installer python": "fr",
		"東京 天気":                    "ja",
		"東京 の天気":                   "ja",
		"北京今天天气预报":                 "zh",
		"如何安装 macOS 教程":            "mixed",
	}
	for query, want := range cases {
		if got := detectQueryLocale(query); got != want {
			t.Errorf("detectQueryLocale(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestLocaleDedupeUsesDetectedQueryLocale(t *testing.T) {
	results := []provider.SearchResult{
		{Title: "FR", URL: "https://example.com/fr/article"},
		{Title: "EN", URL: "https://example.com/en/article"},
	}
	got := dedupeMultiLocaleResults(results, detectQueryLocale("comment installer python"))
	if len(got) != 1 || got[0].Title != "FR" {
		t.Fatalf("French query should keep the French locale: %+v", got)
	}
}

func TestIsLikelyForeignScriptJapanese(t *testing.T) {
	if !isLikelyForeignScript("アップル iPad の使い方") {
		t.Fatal("typical Japanese text should be detected as foreign script")
	}
	if isLikelyForeignScript("中文内容") {
		t.Fatal("Chinese text should not be detected as foreign script")
	}
	key := extractAccountKey(provider.SearchResult{URL: "https://www.zhihu.com/question/1/answer/2", Meta: "作者：匿名用户 · 知乎回答"})
	if key != "" {
		t.Fatalf("placeholder author must not form an account cap key: %q", key)
	}
	key = extractAccountKey(provider.SearchResult{URL: "https://www.zhihu.com/question/1/answer/2", Meta: "作者：张三（硬件工程师） · 知乎回答"})
	if !strings.Contains(key, "zhihu.com:张三") {
		t.Fatalf("unexpected author account key: %q", key)
	}
}

func TestLocaleFilterCoversMixedQueriesButNotJapanese(t *testing.T) {
	mixed := &provider.SearchResponse{Results: []provider.SearchResult{
		{Title: "PT", URL: "https://example.com/pt/foo", Snippet: "texto"},
		{Title: "ZH", URL: "https://example.com/zh-hans/bar", Snippet: "中文内容"},
		{Title: "Other", URL: "https://example.com/baz", Snippet: "中文内容"},
	}}
	postprocessSearchResponse(mixed, query.Hints{Language: "mixed"}, "如何安装 macOS 指南")
	if len(mixed.Results) != 2 {
		t.Fatalf("mixed query should drop foreign locale page: %+v", mixed.Results)
	}
	for _, r := range mixed.Results {
		if strings.Contains(r.URL, "/pt/") {
			t.Fatalf("foreign locale page survived mixed query: %q", r.URL)
		}
	}
	jp := &provider.SearchResponse{Results: []provider.SearchResult{
		{Title: "JP", URL: "https://example.com/ja/page", Snippet: "日本語のページです"},
		{Title: "ZH", URL: "https://example.com/zh-hans/other", Snippet: "中文内容"},
	}}
	postprocessSearchResponse(jp, query.Hints{Language: "zh"}, "東京 天気")
	if len(jp.Results) != 2 {
		t.Fatalf("Japanese query should not have /ja/ page filtered: %+v", jp.Results)
	}
}

func TestLocaleFilterDoesNotDropTechnicalPathOrMixedChineseContent(t *testing.T) {
	for _, path := range []string{"/no-code/guide", "/hi-fi/guide", "/it-news/today", "/eu-ai-act/overview", "/my-blog/post", "/ml-ops/guide"} {
		if got := isKnownLocaleSegment(strings.Split(strings.Trim(path, "/"), "/")[0]); got {
			t.Fatalf("technical path segment %q was classified as locale", path)
		}
	}
	results := []provider.SearchResult{
		{Title: "中文说明", URL: "https://example.com/ja/article", Snippet: "中文页面包含日本品牌名和駅字引用"},
		{Title: "日本語", URL: "https://example.com/ja/only", Snippet: "日本語のページ"},
	}
	got := filterForeignLocaleForChinese(results)
	if len(got) != 1 || got[0].Title != "中文说明" {
		t.Fatalf("Chinese content behind foreign locale was filtered incorrectly: %+v", got)
	}
}

func TestForeignScriptHeuristicRequiresDominantScript(t *testing.T) {
	if isLikelyForeignScript("中文文章包含駅和黒糖品牌名") {
		t.Fatal("a few Japanese-looking Han characters must not classify a Chinese page as foreign")
	}
	if isLikelyForeignScript("中文文章提到ポケモン和설화수") {
		t.Fatal("incidental kana/hangul must not classify a Chinese page as foreign")
	}
	if !isLikelyForeignScript("中 삼성전자 출시") {
		t.Fatal("Han plus Korean text must remain foreign")
	}
	if !isLikelyForeignScript("Новости из 北京 сегодня") {
		t.Fatal("Cyrillic text with a Han place name must remain foreign")
	}
	if !isLikelyForeignScript("日本政府の最新発表によると経済成長率は上昇") {
		t.Fatal("kanji-dominant Japanese prose must remain foreign")
	}
	if isLikelyForeignScript("新品 手机 ポケモン") {
		t.Fatal("Chinese product text with an incidental kana brand must be kept")
	}
	if isLikelyForeignScript("商品 価格 ポケモン") {
		t.Fatal("Han-dominant mixed content must not classify as foreign")
	}
	if isLikelyForeignScript("日本政府宣布对半导体设备实施新出口管制") {
		t.Fatal("Chinese news mentioning 日本政府 must remain Chinese")
	}
}

func TestLocaleHeuristicsRejectAmbiguousPathsAndScripts(t *testing.T) {
	for _, seg := range []string{"my", "ml", "hr", "is", "ca", "es", "fi", "fil"} {
		if isKnownLocaleSegment(seg) {
			t.Fatalf("ambiguous bare segment %q must not be treated as locale", seg)
		}
	}
	for _, seg := range []string{"it-101", "cs-101", "en-101"} {
		if isKnownLocaleSegment(seg) {
			t.Fatalf("arbitrary numeric locale %q must be rejected", seg)
		}
	}
	if !isKnownLocaleSegment("es-419") {
		t.Fatal("registered numeric locale es-419 should remain valid")
	}
	if got := detectQueryLocale("東京 の天気予報"); got != "ja" {
		t.Fatalf("Japanese query locale = %q, want ja", got)
	}
	if got := detectQueryLocale("中文文章提到ポケモン"); got != "zh" {
		t.Fatalf("Chinese query with a Japanese brand locale = %q, want zh", got)
	}
	if got := detectQueryLocale("東京 weather"); got != "ja" {
		t.Fatalf("Japanese query with an English term locale = %q, want ja", got)
	}
	if isLikelyForeignScript("中文文章包含駅和黒糖品牌名") {
		t.Fatal("incidental Han characters must not classify Chinese content as foreign")
	}
	if !isLikelyForeignScript("東京都の天気予報") {
		t.Fatal("Japanese page text must be classified as foreign")
	}
}

func TestLocaleScriptHeuristicsKeepChineseBrandsAndDropJapanesePages(t *testing.T) {
	if isLikelyForeignScript("中文文章提到ポケモン") {
		t.Fatal("Chinese content with a Japanese brand must not be treated as foreign")
	}
	if isLikelyChineseContent("東京都の天気予報") {
		t.Fatal("pure Japanese Han/kana page must not be treated as Chinese")
	}
	if isLikelyForeignScript("中文评测：奈雪の茶 好不好喝") {
		t.Fatal("Chinese review with a Japanese brand particle must be kept")
	}
}

func TestChineseContextOverridesJapanesePlaceHints(t *testing.T) {
	if got := detectQueryLocale("中文 东京 旅游攻略"); got != "zh" {
		t.Fatalf("Chinese context with Japanese place name = %q, want zh", got)
	}
	if !shouldFilterForeignLocale("中文文章提到ポケモン", "zh") {
		t.Fatal("Chinese queries with incidental kana should still filter foreign locales")
	}
}

func TestLocaleScriptHeuristicsHandleJapaneseWithoutParticles(t *testing.T) {
	if !isLikelyForeignScript("東京スカイツリー 入場料") {
		t.Fatal("kana-dominant Japanese text without particles should be foreign")
	}
	if isLikelyForeignScript("中文文章提到ポケモン") {
		t.Fatal("Chinese content with a Japanese brand should not be foreign")
	}
	if isLikelyChineseContent("東京都 天気予報") {
		t.Fatal("Japanese Han-only text with Japanese hints should not be Chinese")
	}
}

func TestLocaleFilterUsesChineseContentRatherThanHanCount(t *testing.T) {
	results := []provider.SearchResult{
		{Title: "JP", URL: "https://example.com/ja/page", Snippet: "東京都の天気予報"},
		{Title: "ZH", URL: "https://example.com/ja/article", Snippet: "iPhone 参数"},
	}
	got := filterForeignLocaleForChinese(results)
	if len(got) != 1 || got[0].Title != "ZH" {
		t.Fatalf("locale filter = %+v, want only Chinese page", got)
	}
}
