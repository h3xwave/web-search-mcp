package router

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
)

const (
	maxResultsPerAccount = 2
	nearDupShingleThresh = 0.65
)

var (
	dupProtoRe    = regexp.MustCompile(`(?i)https?://(https?://)`)
	sohuArticleRe = regexp.MustCompile(`^/a/\d+_(\d+)`)
	localeSegRe   = regexp.MustCompile(`(?i)^[a-z]{2}(?:-[a-z]{2,4})?$`)
)

// postprocessSearchResponse cleans cross-source URLs/text, tags synthetic JD GEO guides,
// deduplicates multi-locale copies and foreign-locale pages on Chinese queries, caps
// per-account matrix spam, and folds near-duplicate snippets within a single response.
func postprocessSearchResponse(resp *provider.SearchResponse, hints query.Hints) {
	if resp == nil || len(resp.Results) == 0 {
		return
	}
	for i := range resp.Results {
		resp.Results[i].URL = cleanResultURL(resp.Results[i].URL)
		resp.Results[i].Snippet = cleanResultSnippet(resp.Results[i].Snippet)
		tagSyntheticGuideMeta(&resp.Results[i])
	}
	resp.Results = dedupeMultiLocaleResults(resp.Results, hints.Language)
	if hints.Language == "zh" {
		resp.Results = filterForeignLocaleForChinese(resp.Results)
	}
	resp.Results = capPerAccountAndFoldNearDuplicates(resp.Results)
}

func cleanResultURL(raw string) string {
	cleaned := stripURLUTMParams(raw)
	u, err := url.Parse(strings.TrimSpace(cleaned))
	if err != nil || u.Host == "" {
		return cleaned
	}
	// Strip trailing ".git" on GitHub repository URLs (e.g. Keenable returning .../repo.git).
	if strings.EqualFold(strings.TrimPrefix(u.Hostname(), "www."), "github.com") &&
		strings.HasSuffix(strings.ToLower(u.Path), ".git") {
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) == 2 {
			u.Path = "/" + segs[0] + "/" + segs[1][:len(segs[1])-4]
			return u.String()
		}
	}
	return cleaned
}

func cleanResultSnippet(s string) string {
	if s == "" {
		return s
	}
	s = dupProtoRe.ReplaceAllString(s, "$1")
	for _, noise := range []string{
		"返回搜狐，查看更多",
		"返回搜狐,查看更多",
		"廣告 - 請繼續往下閱讀",
		"广告 - 请继续阅读",
	} {
		s = strings.ReplaceAll(s, noise, "")
	}
	return strings.TrimSpace(s)
}

func tagSyntheticGuideMeta(res *provider.SearchResult) {
	if res == nil || res.URL == "" {
		return
	}
	u, err := url.Parse(res.URL)
	if err != nil {
		return
	}
	if strings.EqualFold(u.Hostname(), "dir.jd.com") && strings.HasPrefix(strings.ToLower(u.Path), "/guide/") {
		const tag = "电商平台 AI 导购页，非真实用户评价"
		if res.Meta == "" {
			res.Meta = tag
		} else if !strings.Contains(res.Meta, tag) {
			res.Meta = tag + " · " + res.Meta
		}
	}
}

func stripURLUTMParams(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	changed := false
	parts := strings.Split(u.RawQuery, "&")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		key := part
		if i := strings.IndexByte(key, '='); i >= 0 {
			key = key[:i]
		}
		if decoded, unescapeErr := url.QueryUnescape(key); unescapeErr == nil {
			key = decoded
		}
		if strings.HasPrefix(strings.ToLower(key), "utm_") {
			changed = true
			continue
		}
		kept = append(kept, part)
	}
	if !changed {
		return raw
	}
	u.RawQuery = strings.Join(kept, "&")
	return u.String()
}

// extractLocaleFromURL returns (canonicalURLWithoutLocale, normalizedLocale).
// It recognizes standard leading locale path segments such as /zh-cn/, /zh-hans/, /pt-br/, /en-us/.
func extractLocaleFromURL(raw string) (string, string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimSpace(raw)), ""
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		return host + "/", ""
	}
	segs := strings.Split(trimmed, "/")
	first := strings.ToLower(segs[0])
	if isKnownLocaleSegment(first) && len(segs) >= 2 {
		rest := "/" + strings.Join(segs[1:], "/")
		return host + strings.ToLower(rest), first
	}
	return host + "/" + strings.ToLower(trimmed), ""
}

func isKnownLocaleSegment(seg string) bool {
	if !localeSegRe.MatchString(seg) {
		return false
	}
	lang := seg
	if i := strings.IndexByte(lang, '-'); i >= 0 {
		lang = lang[:i]
	}
	switch lang {
	case "zh", "en", "pt", "es", "fr", "de", "ja", "ko", "ru", "it", "nl", "vi", "th", "ar", "tr", "pl", "id", "ms", "sv", "no", "da", "fi", "cs", "hu", "ro", "uk", "el", "he", "hi":
		return true
	default:
		return false
	}
}

func localePreferenceScore(locale, queryLang string) int {
	l := strings.ToLower(locale)
	switch queryLang {
	case "zh", "mixed":
		switch {
		case l == "zh-cn" || l == "zh-hans" || l == "zh":
			return 5
		case strings.HasPrefix(l, "zh-"):
			return 4
		case l == "":
			return 3
		case l == "en" || strings.HasPrefix(l, "en-"):
			return 2
		default:
			return 1
		}
	case "en":
		switch {
		case l == "en" || strings.HasPrefix(l, "en-"):
			return 5
		case l == "":
			return 4
		case strings.HasPrefix(l, "zh"):
			return 2
		default:
			return 1
		}
	default:
		if l == "" {
			return 3
		}
		return 2
	}
}

func dedupeMultiLocaleResults(results []provider.SearchResult, queryLang string) []provider.SearchResult {
	if len(results) <= 1 {
		return results
	}
	out := make([]provider.SearchResult, 0, len(results))
	seenIdx := make(map[string]int, len(results))
	seenScore := make(map[string]int, len(results))

	for _, res := range results {
		canon, loc := extractLocaleFromURL(res.URL)
		score := localePreferenceScore(loc, queryLang)
		if existingIdx, ok := seenIdx[canon]; ok {
			if score > seenScore[canon] {
				out[existingIdx] = res
				seenScore[canon] = score
			}
			continue
		}
		seenIdx[canon] = len(out)
		seenScore[canon] = score
		out = append(out, res)
	}
	return out
}

func filterForeignLocaleForChinese(results []provider.SearchResult) []provider.SearchResult {
	if len(results) <= 1 {
		return results
	}
	kept := make([]provider.SearchResult, 0, len(results))
	for _, res := range results {
		_, loc := extractLocaleFromURL(res.URL)
		if isForeignNonChineseNonEnglishLocale(loc) {
			continue
		}
		if loc == "" && isLikelyForeignScript(res.Title+" "+res.Snippet) {
			continue
		}
		kept = append(kept, res)
	}
	// Safety guard: never drop every result if all hits were foreign.
	if len(kept) == 0 {
		return results
	}
	return kept
}

func isForeignNonChineseNonEnglishLocale(loc string) bool {
	if loc == "" {
		return false
	}
	lang := loc
	if i := strings.IndexByte(lang, '-'); i >= 0 {
		lang = lang[:i]
	}
	return lang != "zh" && lang != "en"
}

// isLikelyForeignScript identifies pages with zero Han characters and obvious non-English
// diacritic/script characters (Portuguese/Spanish/French/German/Japanese/Korean/Cyrillic).
func isLikelyForeignScript(text string) bool {
	han := 0
	foreign := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			han++
			if han >= 2 {
				return false
			}
			continue
		}
		if unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) ||
			unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Cyrillic, r) ||
			(r >= 0x00C0 && r <= 0x024F) {
			foreign++
		}
	}
	return han == 0 && foreign >= 4
}

func extractAccountKey(res provider.SearchResult) string {
	u, err := url.Parse(strings.TrimSpace(res.URL))
	if err == nil && u.Host != "" {
		host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
		if host == "sohu.com" || strings.HasSuffix(host, ".sohu.com") {
			if m := sohuArticleRe.FindStringSubmatch(u.Path); len(m) == 2 {
				return "sohu:" + m[1]
			}
		}
	}
	if res.Meta != "" {
		if idx := strings.Index(res.Meta, "作者："); idx >= 0 {
			rest := res.Meta[idx+len("作者："):]
			if cut := strings.Index(rest, " · "); cut >= 0 {
				rest = rest[:cut]
			}
			if cut := strings.Index(rest, "（"); cut >= 0 {
				rest = rest[:cut]
			}
			if author := strings.TrimSpace(rest); author != "" {
				return "author:" + strings.ToLower(author)
			}
		}
	}
	return ""
}

func capPerAccountAndFoldNearDuplicates(results []provider.SearchResult) []provider.SearchResult {
	if len(results) <= 1 {
		return results
	}
	accountCount := make(map[string]int, len(results))
	kept := make([]provider.SearchResult, 0, len(results))
	keptShingles := make([]map[string]struct{}, 0, len(results))

	for _, res := range results {
		acct := extractAccountKey(res)
		if acct != "" && accountCount[acct] >= maxResultsPerAccount {
			continue
		}
		sh := snippetShingles(res.Snippet)
		if len(sh) >= 20 {
			dup := false
			for _, prev := range keptShingles {
				if len(prev) >= 20 && shingleJaccard(sh, prev) > nearDupShingleThresh {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		if acct != "" {
			accountCount[acct]++
		}
		kept = append(kept, res)
		keptShingles = append(keptShingles, sh)
	}
	if len(kept) == 0 {
		return results
	}
	return kept
}

func snippetShingles(s string) map[string]struct{} {
	var runes []rune
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
			runes = append(runes, r)
		}
		if len(runes) >= 400 {
			break
		}
	}
	if len(runes) < 40 {
		return nil
	}
	out := make(map[string]struct{}, len(runes)-3)
	for i := 0; i+4 <= len(runes); i++ {
		out[string(runes[i:i+4])] = struct{}{}
	}
	return out
}

func shingleJaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(a) > len(b) {
		small, large = b, a
	}
	inter := 0
	for k := range small {
		if _, ok := large[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
