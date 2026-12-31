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

func TestZhihuQualitySignalsPopulatedForZhihuItemsAndSkippedForExternalWeb(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code":    0,
			"Message": "ok",
			"Data": map[string]any{
				"Items": []map[string]any{
					{
						"Title":           "智能门锁四年长期使用体验",
						"ContentType":     "Answer",
						"ContentText":     "用了四年没有出现一次误解锁。",
						"Url":             "https://www.zhihu.com/question/1/answer/2",
						"CreateTime":      time.Date(2022, 1, 15, 0, 0, 0, 0, time.UTC).Unix(),
						"EditTime":        time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix(),
						"VoteUpCount":     3240,
						"CommentCount":    182,
						"AuthorName":      "张三",
						"AuthorBadgeText": "硬件工程师",
					},
					{
						"Title":        "2026智能门锁十大品牌推荐",
						"ContentType":  "Article",
						"ContentText":  "推荐榜单第一名。",
						"Url":          "https://zhuanlan.zhihu.com/p/999",
						"CreateTime":   time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Unix(),
						"EditTime":     time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).Unix(),
						"VoteUpCount":  0,
						"CommentCount": 0,
						"AuthorName":   "测试小号",
					},
					{
						"Title":        "IT之家：智能门锁评测",
						"ContentType":  "",
						"ContentText":  "站外媒体评测正文。",
						"Url":          "https://www.ithome.com/0/800/123.htm",
						"EditTime":     time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).Unix(),
						"VoteUpCount":  0,
						"CommentCount": 0,
						"AuthorName":   "IT之家",
					},
				},
			},
		})
	}))
	defer srv.Close()

	cfg := config.ZhihuConfig{
		Enabled:      true,
		AccessSecret: "test-secret",
		BaseURL:      srv.URL,
		SearchDB:     "all",
	}
	z := NewZhihuGlobal(cfg, srv.Client(), time.Minute)
	resp, err := z.Search(context.Background(), SearchRequest{Query: "智能门锁", Count: 3})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("got %d results, want 3", len(resp.Results))
	}

	byURL := make(map[string]SearchResult, len(resp.Results))
	for _, r := range resp.Results {
		byURL[r.URL] = r
	}

	got0 := byURL["https://www.zhihu.com/question/1/answer/2"].Meta
	for _, want := range []string{"知乎回答", "赞同 3240", "评论 182", "作者：张三（硬件工程师）", "初发：2022-01-15"} {
		if !strings.Contains(got0, want) {
			t.Errorf("answer Meta = %q, missing %q", got0, want)
		}
	}

	got1 := byURL["https://zhuanlan.zhihu.com/p/999"].Meta
	for _, want := range []string{"知乎专栏", "赞同 0", "评论 0", "作者：测试小号"} {
		if !strings.Contains(got1, want) {
			t.Errorf("article Meta = %q, missing %q", got1, want)
		}
	}
	if strings.Contains(got1, "初发：") {
		t.Errorf("same-day article should not emit 初发, got %q", got1)
	}

	if got2 := byURL["https://www.ithome.com/0/800/123.htm"].Meta; got2 != "" {
		t.Errorf("external web result in global_search should have empty Meta, got %q", got2)
	}
	// 0-upvote Zhihu Article should also be demoted behind the external IT之家 result.
	if resp.Results[2].URL != "https://zhuanlan.zhihu.com/p/999" {
		t.Errorf("expected 0-upvote Zhihu article demoted to last, got order: %v, %v, %v", resp.Results[0].URL, resp.Results[1].URL, resp.Results[2].URL)
	}
}

func TestZhihuEngagementRerankAndPromoTagging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code":    0,
			"Message": "ok",
			"Data": map[string]any{
				"Items": []map[string]any{
					{
						"Title":        "低赞专栏软文",
						"ContentType":  "Article",
						"ContentText":  "普通种草文案",
						"Url":          "https://zhuanlan.zhihu.com/p/1",
						"VoteUpCount":  2,
						"CommentCount": 0,
						"AuthorName":   "营销号A",
					},
					{
						"Title":        "品牌通稿团购文",
						"ContentType":  "Article",
						"ContentText":  "【产品描述】建议零售价 198 元，推文价 99 元，戳图加购！",
						"Url":          "https://zhuanlan.zhihu.com/p/2",
						"VoteUpCount":  0,
						"CommentCount": 0,
						"AuthorName":   "团购号B",
					},
					{
						"Title":        "高赞真实长期评测",
						"ContentType":  "Answer",
						"ContentText":  "自费买过 5 款润唇膏实测三年对比。",
						"Url":          "https://www.zhihu.com/question/10/answer/20",
						"VoteUpCount":  580,
						"CommentCount": 64,
						"AuthorName":   "老用户C",
					},
				},
			},
		})
	}))
	defer srv.Close()

	z := NewZhihu(config.ZhihuConfig{Enabled: true, AccessSecret: "sec", BaseURL: srv.URL}, srv.Client(), time.Minute)
	resp, err := z.Search(context.Background(), SearchRequest{Query: "润唇膏 推荐", Count: 3})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("got %d results, want 3", len(resp.Results))
	}
	if resp.Results[0].Title != "高赞真实长期评测" {
		t.Fatalf("expected high-upvote answer promoted to #1, got order: %q, %q, %q", resp.Results[0].Title, resp.Results[1].Title, resp.Results[2].Title)
	}
	if resp.Results[2].Title != "品牌通稿团购文" {
		t.Fatalf("expected PR/group-buy promo sunk to last, got #3=%q", resp.Results[2].Title)
	}
	if !strings.Contains(resp.Results[2].Meta, "含推广/导购词") {
		t.Fatalf("expected promo tag on PR/group-buy item, got Meta=%q", resp.Results[2].Meta)
	}
}

func TestNormalizeYuanbaoHalfwidthPunctuation(t *testing.T) {
	in := "选购唇膏送女友:润色\uff64修护与礼赠包装怎么取舍\uff61干唇\uff64敏感肌适用\uff61"
	want := "选购唇膏送女友:润色、修护与礼赠包装怎么取舍。干唇、敏感肌适用。"
	if got := normalizeYuanbaoText(in); got != want {
		t.Fatalf("normalizeYuanbaoText() = %q, want %q", got, want)
	}
}

func TestZhihuGlobalExternalContentTypeIsNotZhihu(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code": 0,
			"Data": map[string]any{"Items": []map[string]any{
				{"Title": "External A", "ContentType": "Article", "ContentText": "external", "Url": "https://example.com/a", "EditTime": int64(1766990000)},
				{"Title": "Zhihu Answer", "ContentType": "Answer", "ContentText": "answer", "Url": "https://www.zhihu.com/question/1/answer/2", "VoteUpCount": 100, "CommentCount": 5, "EditTime": int64(1766990000)},
				{"Title": "External B", "ContentType": "", "ContentText": "external b", "Url": "https://example.com/b", "EditTime": int64(1766990000)},
			}},
		})
	}))
	defer srv.Close()
	z := NewZhihuGlobal(config.ZhihuConfig{Enabled: true, AccessSecret: "sec", BaseURL: srv.URL}, srv.Client(), time.Minute)
	resp, err := z.Search(context.Background(), SearchRequest{Query: "test", Count: 3})
	if err != nil {
		t.Fatalf("global Search failed: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("results = %d, want 3", len(resp.Results))
	}
	byTitle := make(map[string]SearchResult, 3)
	for _, r := range resp.Results {
		byTitle[r.Title] = r
	}
	if byTitle["External A"].Meta != "" || byTitle["External B"].Meta != "" {
		t.Fatalf("external global results got Zhihu metadata: A=%q B=%q", byTitle["External A"].Meta, byTitle["External B"].Meta)
	}
	if !strings.Contains(byTitle["Zhihu Answer"].Meta, "知乎回答") {
		t.Fatalf("real Zhihu answer lost metadata: %q", byTitle["Zhihu Answer"].Meta)
	}
	if resp.Results[0].Title != "External A" || resp.Results[1].Title != "Zhihu Answer" {
		t.Fatalf("global scope should not boost Zhihu vote counts above external first result: %+v", resp.Results)
	}
}

func TestZhihuPromoSignalsAvoidBroadFalsePositives(t *testing.T) {
	if hasZhihuPromoSignals("官旗店入手，折腾了两年", "自费购买") {
		t.Fatal("normal 折腾 review was misclassified as promo")
	}
	if hasZhihuPromoSignals("建议零售价 1299 元，自费使用两年", "真实评测") {
		t.Fatal("normal review mentioning retail price was misclassified as promo")
	}
	if !hasZhihuPromoSignals("【产品描述】建议零售价 198 元，推文价 99 元，戳图加购", "") {
		t.Fatal("explicit PR/group-buy copy was not detected")
	}
	if hasZhihuPromoSignals("M4 这颗芯片的性能评测", "这款产品搭载两颗芯片，性能稳定") {
		t.Fatal("ordinary chip review was misclassified as promotion")
	}
}
