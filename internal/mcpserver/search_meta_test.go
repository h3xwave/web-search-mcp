package mcpserver

import (
	"strings"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/provider"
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
