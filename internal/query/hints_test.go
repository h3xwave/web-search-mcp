package query

import (
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestParseHintsBilingual(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)

	h1 := ParseHints("site:docs.python.org -site:csdn.net asyncio TaskGroup 最近一周", now)
	if h1.CleanQuery != "asyncio TaskGroup 最近一周" {
		t.Errorf("unexpected CleanQuery: %q", h1.CleanQuery)
	}
	if len(h1.AllowedDomains) != 1 || h1.AllowedDomains[0] != "docs.python.org" {
		t.Errorf("unexpected AllowedDomains: %+v", h1.AllowedDomains)
	}
	if len(h1.BlockedDomains) != 1 || h1.BlockedDomains[0] != "csdn.net" {
		t.Errorf("unexpected BlockedDomains: %+v", h1.BlockedDomains)
	}
	if h1.TimeRange != "week" || h1.RecencyDays != 7 {
		t.Errorf("expected week/7d recency, got %q/%d", h1.TimeRange, h1.RecencyDays)
	}
	if h1.Intent != IntentCodeDocs {
		t.Errorf("expected code_docs intent, got %s", h1.Intent)
	}

	h2 := ParseHints("今天 AI 新闻发布", now)
	if h2.TimeRange != "day" || h2.RecencyDays != 1 || h2.Intent != IntentFreshNews {
		t.Errorf("expected day/1d fresh_news for CN today query, got %+v", h2)
	}

	h3 := ParseHints("arxiv quantization paper 2026", now)
	if h3.Intent != IntentAcademic || !h3.FreshHint || h3.Language != "en" {
		t.Errorf("expected academic + fresh + en hint, got %+v", h3)
	}

	h4 := ParseHints("小米 SU7 Ultra 赛道实测怎么样", now)
	if h4.Language != "mixed" || !h4.CommunityHint {
		t.Errorf("expected mixed language + CommunityHint, got %+v", h4)
	}

	h5 := ParseHints("北京今天天气预报", now)
	if h5.Language != "zh" || h5.CommunityHint {
		t.Errorf("expected zh language without CommunityHint, got %+v", h5)
	}
}

func TestCanonicalizeURLAndFuseRRF(t *testing.T) {
	u1 := CanonicalizeURL("http://www.Example.com/docs/mcp/?utm_source=x&b=2&a=1#section1")
	u2 := CanonicalizeURL("https://example.com/docs/mcp?a=1&b=2&fbclid=abc")
	if u1 != u2 {
		t.Fatalf("expected identical canonical URLs, got %q vs %q", u1, u2)
	}

	r1 := &provider.SearchResponse{
		Provider: "keenable",
		Results: []provider.SearchResult{
			{Title: "Only Keenable Top", URL: "https://a.example.com/1", Snippet: "short"},
			{Title: "Shared Winner", URL: "https://www.shared.example.com/page/?utm_medium=cpc", Snippet: "Short snippet"},
		},
	}
	r2 := &provider.SearchResponse{
		Provider: "tavily",
		Results: []provider.SearchResult{
			{Title: "Shared Winner", URL: "https://shared.example.com/page#top", Snippet: "Much richer detailed snippet from Tavily", PublishedAt: "2026-12-20"},
			{Title: "Only Tavily Second", URL: "https://b.example.com/2", Snippet: "tavily only"},
		},
	}

	fused := FuseRRF("test", []*provider.SearchResponse{r1, r2}, map[string]float64{"keenable": 1.0, "tavily": 1.0}, 5, 320*time.Millisecond)
	if len(fused.Results) != 3 {
		t.Fatalf("expected 3 deduplicated results, got %d: %+v", len(fused.Results), fused.Results)
	}
	// Shared Winner appears in BOTH engines -> consensus bonus + combined RRF places it #1!
	top := fused.Results[0]
	if top.Title != "Shared Winner" {
		t.Fatalf("expected consensus result ranked #1, got %q", top.Title)
	}
	if len(top.Sources) != 2 || top.Sources[0] != "keenable" || top.Sources[1] != "tavily" {
		t.Errorf("expected sources [keenable tavily], got %+v", top.Sources)
	}
	if top.PublishedAt != "2026-12-20" || top.Snippet != "Much richer detailed snippet from Tavily" {
		t.Errorf("expected merged richest metadata, got %+v", top)
	}
}
