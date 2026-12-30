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

	got0 := resp.Results[0].Meta
	for _, want := range []string{"知乎回答", "赞同 3240", "评论 182", "作者：张三（硬件工程师）", "初发：2022-01-15"} {
		if !strings.Contains(got0, want) {
			t.Errorf("result[0].Meta = %q, missing %q", got0, want)
		}
	}

	got1 := resp.Results[1].Meta
	for _, want := range []string{"知乎专栏", "赞同 0", "评论 0", "作者：测试小号"} {
		if !strings.Contains(got1, want) {
			t.Errorf("result[1].Meta = %q, missing %q", got1, want)
		}
	}
	if strings.Contains(got1, "初发：") {
		t.Errorf("same-day article should not emit 初发, got %q", got1)
	}

	if got2 := resp.Results[2].Meta; got2 != "" {
		t.Errorf("external web result in global_search should have empty Meta, got %q", got2)
	}
}
