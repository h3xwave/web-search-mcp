package query

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/h3xwave/web-search-mcp/internal/provider"
)

const rrfK = 60.0

// Intent classifies the high-level search intent inferred from a query.
type Intent string

const (
	IntentGeneral   Intent = "general"
	IntentFreshNews Intent = "fresh_news"
	IntentCodeDocs  Intent = "code_docs"
	IntentAcademic  Intent = "academic"
)

// Hints holds structured filters and signals parsed from a natural-language search query.
type Hints struct {
	CleanQuery     string   `json:"clean_query"`
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
	TimeRange      string   `json:"time_range,omitempty"`
	RecencyDays    int      `json:"recency_days,omitempty"`
	FreshHint      bool     `json:"fresh_hint,omitempty"`
	Language       string   `json:"language,omitempty"`       // "zh", "en", "mixed", or ""
	CommunityHint  bool     `json:"community_hint,omitempty"` // CN opinion/review/experience discussion cues
	Intent         Intent   `json:"intent"`
}

var (
	siteOpRe     = regexp.MustCompile(`(?i)(^|[\s(])(-?)site:([^\s"'，。；！？)]+)`)
	emptyGroupRe = regexp.MustCompile(`\([ \t]*\)`)
	yearRe       = regexp.MustCompile(`\b(202[4-9]|203\d)\b`)
	codeWordRe   = regexp.MustCompile(`(?i)\b(cli|mcp|sdk|rfc|api|rom|root|ssh|git|npm|pip|brew|curl|yaml|json|grpc|http|sql)\b`)
	osTermRe     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(windows|ipados|debian|arch|macos|ubuntu)(?:$|[^a-z0-9])`)
	osActionRe   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(install|installing|setup|run|running|build|building|compile|compiling|deploy|deploying)(?:$|[^a-z0-9])`)
)

// ParseHints extracts explicit site:/-site: operators, bilingual (CN+EN) recency hints,
// and high-level search intent without mutating or destroying the core search terms.
func ParseHints(raw string, now time.Time) Hints {
	if now.IsZero() {
		now = time.Now()
	}
	trimmed := strings.TrimSpace(raw)
	h := Hints{
		CleanQuery: trimmed,
		Intent:     IntentGeneral,
	}
	if trimmed == "" {
		return h
	}

	// 1. Extract site: and -site: operators.
	var allowed, blocked []string
	cleaned := siteOpRe.ReplaceAllStringFunc(trimmed, func(match string) string {
		sub := siteOpRe.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		neg := sub[2] == "-"
		host := cleanHostToken(sub[3])
		if host == "" {
			return match
		}
		if neg {
			blocked = append(blocked, host)
		} else {
			allowed = append(allowed, host)
		}
		return sub[1]
	})
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	cleaned = emptyGroupRe.ReplaceAllString(cleaned, "")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned != "" {
		h.CleanQuery = cleaned
	}
	h.AllowedDomains = dedupeStrings(allowed)
	h.BlockedDomains = dedupeStrings(blocked)

	lower := strings.ToLower(h.CleanQuery)
	h.Language = detectLanguage(h.CleanQuery)
	h.CommunityHint = containsAny(lower,
		"怎么样", "好用吗", "值不值得", "值得买", "对比", "评测", "实测",
		"避坑", "体验", "推荐", "怎么选", "看法", "评价", "知乎", "为什么",
	)

	// 2. Bilingual recency hints (explicit time windows vs soft freshness).
	switch {
	case containsAny(lower, "today", "past 24 hours", "last 24 hours", "今天", "今日", "24小时内", "今天最新"):
		h.TimeRange = "day"
		h.RecencyDays = 1
		h.FreshHint = true
	case containsAny(lower, "this week", "past week", "last week", "last 7 days", "最近一周", "近一周", "本周", "这周", "最近7天"):
		h.TimeRange = "week"
		h.RecencyDays = 7
		h.FreshHint = true
	case containsAny(lower, "this month", "past month", "last 30 days", "最近一个月", "近一个月", "本月", "最近30天"):
		h.TimeRange = "month"
		h.RecencyDays = 30
		h.FreshHint = true
	case containsAny(lower, "latest", "breaking", "release notes", "changelog", "最新", "近期", "刚发布", "新版本", "动态"):
		h.FreshHint = true
	}

	if !h.FreshHint {
		curYear := fmt.Sprintf("%d", now.Year())
		if m := yearRe.FindString(lower); m == curYear {
			h.FreshHint = true
		}
	}

	// 3. Intent classification.
	switch {
	case containsAny(lower, "arxiv", "paper", "preprint", "doi", "benchmark", "论文", "综述", "学术") ||
		hasDomainSuffix(h.AllowedDomains, "arxiv.org", "scholar.google.com", "semanticscholar.org", "ieee.org", "acm.org"):
		h.Intent = IntentAcademic
	case containsAny(lower, "github", "gitlab", "golang", "rust", "python", "typescript", "api reference", "kubectl", "kubernetes", "docker", "postgres", "sqlite", "linux", "hackintosh", "黑苹果", "openwrt", "bootloader", "magisk", "虚拟机", "qemu", "vmware", "homebrew", "error", "exception", "文档", "源码", "报错", "接口", "开源", "刷机", "固件", "命令行", "插件", "脚本", "编译器") ||
		codeWordRe.MatchString(lower) ||
		(osTermRe.MatchString(lower) && (containsAny(lower, "安装", "运行", "编译", "部署", "怎么装") || osActionRe.MatchString(lower))) ||
		hasDomainSuffix(h.AllowedDomains, "github.com", "pkg.go.dev", "docs.rs", "docs.python.org", "developer.mozilla.org"):
		h.Intent = IntentCodeDocs
	case h.FreshHint || containsAny(lower, "news", "price", "stock", "weather", "新闻", "行情", "股价", "发布"):
		h.Intent = IntentFreshNews
	default:
		h.Intent = IntentGeneral
	}

	return h
}

// CanonicalizeURL produces a normalized deduplication key for a URL, stripping
// fragments, tracking query parameters, default ports, scheme differences, and trailing slashes.
func CanonicalizeURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.ToLower(s)
	}

	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	port := u.Port()
	if port == "80" || port == "443" {
		port = ""
	}
	if port != "" {
		host = host + ":" + port
	}

	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	// Normalize GitHub repository URLs before RRF aggregation so /repo.git and
	// /repo receive the same multi-source consensus score.
	if host == "github.com" {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 2 && strings.HasSuffix(strings.ToLower(parts[1]), ".git") {
			parts[1] = parts[1][:len(parts[1])-4]
			path = "/" + strings.Join(parts, "/")
		}
	}

	// Strip common tracking query params and sort remaining keys deterministically.
	var qStr string
	if u.RawQuery != "" {
		vals := u.Query()
		filtered := url.Values{}
		for k, vs := range vals {
			lk := strings.ToLower(k)
			if isTrackingParam(lk) {
				continue
			}
			sort.Strings(vs)
			filtered[k] = vs
		}
		if len(filtered) > 0 {
			qStr = "?" + filtered.Encode()
		}
	}

	return "https://" + host + path + qStr
}

type rrfAgg struct {
	canonical string
	best      provider.SearchResult
	score     float64
	sources   []string
	seenSrc   map[string]struct{}
	bestRank  int
}

// FuseRRF merges results from multiple SearchResponses using Weighted Reciprocal Rank Fusion
// with canonical URL deduplication, bilingual title-similarity mirror folding, and a multi-source consensus bonus.
func FuseRRF(query string, responses []*provider.SearchResponse, weights map[string]float64, limit int, elapsed time.Duration) *provider.SearchResponse {
	byURL := make(map[string]*rrfAgg)
	var fusedProviders []string
	seenProv := make(map[string]struct{})

	for _, resp := range responses {
		if resp == nil {
			continue
		}
		if _, ok := seenProv[resp.Provider]; !ok {
			seenProv[resp.Provider] = struct{}{}
			fusedProviders = append(fusedProviders, resp.Provider)
		}
		w := 1.0
		if weights != nil {
			if custom, ok := weights[resp.Provider]; ok && custom > 0 {
				w = custom
			}
		}

		seenInThisResp := make(map[string]struct{})
		for rank, hit := range resp.Results {
			canon := CanonicalizeURL(hit.URL)
			if canon == "" {
				continue
			}
			// Guard against duplicate URLs within the same provider response.
			if _, dup := seenInThisResp[canon]; dup {
				continue
			}
			seenInThisResp[canon] = struct{}{}

			contrib := w / (rrfK + float64(rank+1))
			cur, exists := byURL[canon]
			if !exists {
				cur = &rrfAgg{
					canonical: canon,
					best:      hit,
					seenSrc:   make(map[string]struct{}),
					bestRank:  rank,
				}
				byURL[canon] = cur
			}
			cur.score += contrib
			if rank < cur.bestRank {
				cur.bestRank = rank
			}
			if _, has := cur.seenSrc[resp.Provider]; !has {
				cur.seenSrc[resp.Provider] = struct{}{}
				cur.sources = append(cur.sources, resp.Provider)
			}

			// Enrich metadata: keep richer snippet, non-empty title & publish date.
			if cur.best.Title == "" && hit.Title != "" {
				cur.best.Title = hit.Title
			}
			if len([]rune(hit.Snippet)) > len([]rune(cur.best.Snippet)) {
				cur.best.Snippet = hit.Snippet
			}
			if cur.best.PublishedAt == "" && hit.PublishedAt != "" {
				cur.best.PublishedAt = hit.PublishedAt
			}
			if cur.best.Meta == "" && hit.Meta != "" {
				cur.best.Meta = hit.Meta
			}
		}
	}

	merged := make([]*rrfAgg, 0, len(byURL))
	for _, a := range byURL {
		// Multi-source consensus bonus: reward pages independently surfaced by multiple engines.
		if len(a.sources) > 1 {
			a.score += 0.005 * float64(len(a.sources)-1)
		}
		sort.Strings(a.sources)
		a.best.Sources = a.sources
		a.best.RRFScore = a.score
		merged = append(merged, a)
	}

	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		if len(merged[i].sources) != len(merged[j].sources) {
			return len(merged[i].sources) > len(merged[j].sources)
		}
		if merged[i].bestRank != merged[j].bestRank {
			return merged[i].bestRank < merged[j].bestRank
		}
		return merged[i].canonical < merged[j].canonical
	})

	merged = collapseSimilarTitles(merged)

	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}

	results := make([]provider.SearchResult, len(merged))
	for i, m := range merged {
		results[i] = m.best
	}

	label := strings.Join(fusedProviders, "+")
	if label == "" {
		label = "fused"
	} else if len(fusedProviders) > 1 {
		label = "fused(" + label + ")"
	}

	return &provider.SearchResponse{
		Provider:       label,
		FusedProviders: fusedProviders,
		Query:          query,
		Results:        results,
		Elapsed:        elapsed,
	}
}

const (
	titleDedupMinTokens = 4
	titleDedupThreshold = 0.85
)

// collapseSimilarTitles folds distinct-URL syndicated mirrors (e.g. CSDN/Juejin/Medium reposts)
// whose normalized bilingual title token-set Jaccard similarity reaches titleDedupThreshold.
// The higher-ranked representative is kept intact, with empty metadata optionally filled from the mirror.
func collapseSimilarTitles(items []*rrfAgg) []*rrfAgg {
	if len(items) <= 1 {
		return items
	}
	type keptEntry struct {
		agg    *rrfAgg
		tokens map[string]struct{}
	}
	kept := make([]keptEntry, 0, len(items))
	out := make([]*rrfAgg, 0, len(items))

	for _, item := range items {
		toks := titleTokens(item.best.Title)
		if len(toks) >= titleDedupMinTokens {
			var match *rrfAgg
			for _, k := range kept {
				if len(k.tokens) >= titleDedupMinTokens && jaccardSimilarity(k.tokens, toks) >= titleDedupThreshold {
					match = k.agg
					break
				}
			}
			if match != nil {
				if match.best.PublishedAt == "" && item.best.PublishedAt != "" {
					match.best.PublishedAt = item.best.PublishedAt
				}
				if len([]rune(item.best.Snippet)) > len([]rune(match.best.Snippet)) {
					match.best.Snippet = item.best.Snippet
				}
				continue
			}
		}
		kept = append(kept, keptEntry{agg: item, tokens: toks})
		out = append(out, item)
	}
	return out
}

func stripTitleSiteSuffix(raw string) string {
	s := strings.TrimSpace(raw)
	for _, sep := range []string{" - ", " | ", " — ", " – ", " :: "} {
		if idx := strings.LastIndex(s, sep); idx > 0 {
			prefix := strings.TrimSpace(s[:idx])
			if len([]rune(prefix)) >= 6 {
				s = prefix
				break
			}
		}
	}
	if idx := strings.LastIndexByte(s, '_'); idx > 0 {
		prefix := strings.TrimSpace(s[:idx])
		suffix := strings.ToLower(strings.TrimSpace(s[idx+1:]))
		if len([]rune(prefix)) >= 6 && len([]rune(suffix)) <= 16 &&
			containsAny(suffix, "csdn", "博客", "知乎", "掘金", "社区", "blog", "cnblogs", "jianshu", "51cto", "oschina", "segmentfault") {
			s = prefix
		}
	}
	return s
}

func titleTokens(raw string) map[string]struct{} {
	s := strings.ToLower(stripTitleSiteSuffix(raw))
	if s == "" {
		return nil
	}
	tokens := make(map[string]struct{})
	var word []rune
	var hanRun []rune

	flushWord := func() {
		if len(word) > 0 {
			tokens[string(word)] = struct{}{}
			word = word[:0]
		}
	}
	flushHan := func() {
		if len(hanRun) == 1 {
			tokens[string(hanRun)] = struct{}{}
		} else if len(hanRun) > 1 {
			for i := 0; i < len(hanRun)-1; i++ {
				tokens[string(hanRun[i:i+2])] = struct{}{}
			}
		}
		hanRun = hanRun[:0]
	}

	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flushHan()
			word = append(word, r)
		case unicode.Is(unicode.Han, r):
			flushWord()
			hanRun = append(hanRun, r)
		default:
			flushWord()
			flushHan()
		}
	}
	flushWord()
	flushHan()
	return tokens
}

func jaccardSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func cleanHostToken(tok string) string {
	t := strings.TrimSpace(tok)
	t = strings.NewReplacer("，", ",", "。", ".", "；", ";", "！", "!", "？", "?").Replace(t)
	t = strings.TrimRight(t, ".,;!?)]}\"'")
	if !strings.Contains(t, "://") {
		t = "https://" + t
	}
	u, err := url.Parse(t)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func isTrackingParam(k string) bool {
	if strings.HasPrefix(k, "utm_") || strings.HasPrefix(k, "mc_") || strings.HasPrefix(k, "ga_") {
		return true
	}
	switch k {
	case "fbclid", "gclid", "dclid", "msclkid", "yclid", "spm", "ref", "ref_src", "source", "igshid", "si", "ved", "ei":
		return true
	default:
		return false
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func hasDomainSuffix(domains []string, suffixes ...string) bool {
	for _, d := range domains {
		ld := strings.ToLower(d)
		for _, s := range suffixes {
			if ld == s || strings.HasSuffix(ld, "."+s) {
				return true
			}
		}
	}
	return false
}

func detectLanguage(s string) string {
	var han, latin int
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			latin++
		}
	}
	if han == 0 && latin == 0 {
		return ""
	}
	if han == 0 {
		return "en"
	}
	if latin == 0 {
		return "zh"
	}
	ratio := float64(han) / float64(han+latin)
	if han >= 2 && latin >= 3 && ratio < 0.70 {
		return "mixed"
	}
	if ratio >= 0.20 || han >= 4 {
		return "zh"
	}
	return "en"
}

func dedupeStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if _, ok := seen[it]; ok {
			continue
		}
		seen[it] = struct{}{}
		out = append(out, it)
	}
	return out
}
