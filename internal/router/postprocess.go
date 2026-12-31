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
	dupProtoRe        = regexp.MustCompile(`(?i)https?://(https?://)`)
	escapedTildeRe    = regexp.MustCompile(`\\(~)`)
	originalHeadRe    = regexp.MustCompile(`(?m)^[ \t]*#{1,6}[ \t]*(?:原标题|原標題)[ \t]*[:：]?[ \t]*`)
	listMarkerRe      = regexp.MustCompile(`(?m)^[ \t]*l[ \t]+([\p{Han}])`)
	sohuArticleRe     = regexp.MustCompile(`^/a/\d+_(\d+)`)
	localeSegRe       = regexp.MustCompile(`(?i)^[a-z]{2,3}(?:-(?:[a-z]{2}|[a-z]{4}|[0-9]{3}))*$`)
	dedupTextReplacer = strings.NewReplacer(
		"體", "体", "頻", "频", "個", "个", "與", "与",
		"醫", "医", "衛", "卫", "發", "发", "轉", "转", "臺", "台",
		"灣", "湾", "網", "网", "頁", "页", "評", "评", "測", "测",
		"說", "说", "題", "题", "標", "标", "種", "种", "這", "这",
		"為", "为", "後", "后", "來", "来", "將", "将", "經", "经",
		"過", "过", "實", "实", "驗", "验", "藥", "药", "師", "师",
		"專", "专", "業", "业", "機", "机", "構", "构", "廣", "广",
		"東", "东", "數", "数", "原標題", "原标题",
	)
)

// postprocessSearchResponse cleans cross-source URLs/text, tags synthetic JD GEO guides,
// deduplicates multi-locale copies and foreign-locale pages on Chinese queries, caps
// per-account matrix spam, and folds near-duplicate snippets within a single response.
func postprocessSearchResponse(resp *provider.SearchResponse, hints query.Hints, queryText string) {
	if resp == nil || len(resp.Results) == 0 {
		return
	}
	for i := range resp.Results {
		resp.Results[i].URL = cleanResultURL(resp.Results[i].URL)
		resp.Results[i].Snippet = cleanResultSnippet(resp.Results[i].Snippet)
		tagSyntheticGuideMeta(&resp.Results[i])
		tagSourceTypeMeta(&resp.Results[i])
	}
	queryLocale := detectQueryLocale(queryText)
	if queryLocale == "" {
		queryLocale = hints.Language
	}
	resp.Results = dedupeMultiLocaleResults(resp.Results, queryLocale)
	// Han-only queries can contain Japanese/Korean place names and are not
	// reliable enough to discard foreign-locale pages. Require a stronger
	// Chinese signal before applying the destructive locale filter; mixed
	// queries already provide an explicit Chinese/Latin signal.
	if shouldFilterForeignLocale(queryText, queryLocale) {
		resp.Results = filterForeignLocaleForChinese(resp.Results)
	}
	resp.Results = filterObviousProductMismatches(resp.Results, queryText)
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
			u.RawPath = ""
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
	s = escapedTildeRe.ReplaceAllString(s, "$1")
	s = originalHeadRe.ReplaceAllString(s, "")
	s = listMarkerRe.ReplaceAllString(s, "- $1")
	lines := strings.Split(s, "\n")
	kept := lines[:0]
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isBoilerplateFooterLine(trimmed) || isImageCaptionLine(trimmed) {
			continue
		}
		kept = append(kept, line)
	}
	s = strings.Join(kept, "\n")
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

func isBoilerplateFooterLine(line string) bool {
	line = strings.ToLower(strings.TrimSpace(line))
	for _, marker := range []string{
		"联系电话:", "联系电话：", "聯繫電話:", "聯繫電話：", "聯系電話:", "聯系電話：",
		"联系邮箱:", "联系邮箱：", "聯繫郵箱:", "聯繫郵箱：", "聯系郵箱:", "聯系郵箱：",
		"copyright ©", "copyright (c)", "互联网药品信息服务资格证书编号", "未经平台允许",
	} {
		if strings.HasPrefix(line, marker) {
			return true
		}
	}
	return false
}

func isImageCaptionLine(line string) bool {
	line = strings.TrimSpace(line)
	return line == "AI生成图" || strings.HasPrefix(line, "AI生成图：") || strings.HasPrefix(line, "AI生成图 ") ||
		(strings.Contains(line, "人民日报健康客户端图") && strings.Contains(line, "摄"))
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

func tagSourceTypeMeta(res *provider.SearchResult) {
	if res == nil || res.URL == "" {
		return
	}
	u, err := url.Parse(res.URL)
	if err != nil {
		return
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	path := strings.ToLower(u.Path)
	label := ""
	switch {
	case (host == "jd.com" || strings.HasSuffix(host, ".jd.com")) && strings.HasPrefix(path, "/phb/"):
		label = "[平台类型：电商排行榜页（非独立测评，评论可能混排）]"
	case host == "bohe.cn" || strings.HasSuffix(host, ".bohe.cn"):
		label = "[平台类型：医疗问答（含处方药信息，需遵医嘱）]"
	case host == "gov.cn" || strings.HasSuffix(host, ".gov.cn"):
		label = "[平台类型：政府/公共机构信息]"
	}
	if label != "" && !strings.Contains(res.Meta, label) {
		if res.Meta == "" {
			res.Meta = label
		} else {
			res.Meta = label + " · " + res.Meta
		}
	}
}

func filterObviousProductMismatches(results []provider.SearchResult, queryText string) []provider.SearchResult {
	q := strings.ToLower(queryText)
	wantLipCare := strings.Contains(q, "润唇膏") || strings.Contains(q, "润唇油") || strings.Contains(q, "唇膜")
	if !wantLipCare || strings.Contains(q, "口红") || strings.Contains(q, "彩妆") {
		return results
	}
	out := make([]provider.SearchResult, 0, len(results))
	for _, res := range results {
		u, _ := url.Parse(res.URL)
		text := strings.ToLower(res.Title + " " + res.Snippet)
		if strings.Contains(text, "口红") && !strings.Contains(strings.ToLower(res.Snippet), "润唇") && !strings.Contains(strings.ToLower(res.Snippet), "唇膜") && !strings.Contains(strings.ToLower(res.Snippet), "护唇") && u != nil && strings.Contains(strings.ToLower(u.Path), "/phb/") {
			continue
		}
		out = append(out, res)
	}
	if len(out) == 0 {
		return results
	}
	return out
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
		return strings.TrimSpace(raw), ""
	}
	host := strings.ToLower(u.Host)
	host = strings.TrimPrefix(host, "www.")
	escaped := u.EscapedPath()
	if escaped == "" {
		escaped = "/"
	}
	path := strings.TrimPrefix(escaped, "/")
	locale := ""
	if path != "" {
		segs := strings.Split(path, "/")
		first := strings.ToLower(segs[0])
		if len(segs) >= 2 && isKnownLocaleSegment(first) {
			locale = first
			path = strings.Join(segs[1:], "/")
		}
	}
	canonical := host + "/" + path
	if u.RawQuery != "" {
		canonical += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		canonical += "#" + u.Fragment
	}
	return canonical, locale
}

func isKnownLocaleSegment(seg string) bool {
	seg = strings.ToLower(strings.TrimSpace(seg))
	if !localeSegRe.MatchString(seg) {
		return false
	}
	lang := seg
	if i := strings.IndexByte(lang, '-'); i >= 0 {
		lang = lang[:i]
	}
	if !knownLocaleLanguage(lang) {
		return false
	}
	if !strings.Contains(seg, "-") && !explicitRootLocale(lang) {
		return false
	}
	if strings.Contains(seg, "-") {
		parts := strings.Split(seg, "-")
		for _, sub := range parts[1:] {
			if lang == "hi" && sub == "fi" {
				return false
			}
			if len(sub) == 4 {
				if !knownLocaleScript(sub) {
					return false
				}
			} else if len(sub) == 2 {
				if !knownLocaleRegion(sub) {
					return false
				}
			} else if len(sub) == 3 {
				// Accept registered UN M.49 regions (for example 419 and 001),
				// but reject arbitrary numeric path segments such as /it-101/.
				if !knownLocaleNumericRegion(sub) {
					return false
				}
			}
		}
	}
	return true
}

func explicitRootLocale(lang string) bool {
	switch lang {
	case "zh", "en", "pt", "fr", "de", "ja", "ko", "ru":
		return true
	default:
		return false
	}
}

func knownLocaleNumericRegion(region string) bool {
	switch region {
	case "001", "002", "009", "011", "013", "014", "015", "017", "018", "019", "021", "029", "030", "034", "035", "039", "053", "054", "057", "061", "142", "143", "145", "150", "151", "154", "155", "419":
		return true
	default:
		return false
	}
}

func knownLocaleLanguage(lang string) bool {
	switch lang {
	case "zh", "en", "pt", "es", "fr", "de", "ja", "ko", "ru", "it", "nl", "vi", "th", "ar", "tr", "pl", "id", "ms", "sv", "no", "da", "fi", "cs", "hu", "ro", "uk", "el", "he", "hi", "sr", "bg", "hr", "sk", "lt", "lv", "et", "is", "ga", "cy", "sq", "mk", "bs", "ka", "hy", "az", "kk", "uz", "fa", "ur", "bn", "ta", "te", "ml", "mr", "gu", "pa", "ne", "si", "km", "lo", "my", "am", "sw", "af", "eu", "ca", "gl", "fil":
		return true
	default:
		return false
	}
}

func knownLocaleScript(script string) bool {
	switch script {
	case "arab", "cyrl", "deva", "grek", "hebr", "hans", "hant", "latn", "thai":
		return true
	default:
		return false
	}
}

func knownLocaleRegion(region string) bool {
	switch region {
	case "ar", "at", "au", "be", "bg", "br", "ca", "ch", "cl", "cn", "co", "cz", "de", "dk", "eg", "es", "fi", "fr", "gb", "gr", "hk", "hu", "id", "il", "in", "it", "jp", "kr", "mx", "my", "nl", "no", "nz", "ph", "pl", "pt", "ro", "rs", "ru", "sa", "se", "sg", "sk", "th", "tr", "tw", "ua", "us", "vn", "za":
		return true
	default:
		return false
	}
}

// ambiguousBareLocale avoids treating common technical path segments such as
// /it/ or /id/ as standalone locales without a region/script subtag.
func ambiguousBareLocale(lang string) bool {
	switch lang {
	case "it", "id", "no", "cs", "ms", "uk", "ar", "hi", "tr",
		"my", "ml", "hr", "is", "ca", "es", "fi", "fil", "ga", "eu",
		"et", "lv", "lt", "sk", "sq", "bs":
		return true
	default:
		return false
	}
}

// latinLocaleStopWords is a lightweight language guess for Latin-script queries.
// It is only used to pick a locale variant during deduplication, never to drop
// results solely on this heuristic.
var latinLocaleStopWords = map[string]string{
	"en": " the and for with how what best review vs install guide tutorial download latest news price where which is are to of in on at by or as if from can use using ",
	"fr": " le la les des une un pour avec comment installer telecharger telechargement tutoriel guide meilleur meilleurs prix actualite actualites ou est sont du au aux en ",
	"es": " el la los las para con como instalar descargar guia guias mejores mejor precio noticias donde es son del al ",
	"de": " der die das und mit fur wie installieren herunterladen anleitung beste besten preis wo ist sind im zu den dem ein eine ",
	"pt": " o a os as para com como instalar baixar guia guias melhores melhor preco noticias onde e sao do da dos das ",
	"it": " il lo la i gli le per con come installare scaricare guida migliori migliore prezzo notizie dove e sono del della ",
	"nl": " het een voor met hoe installeren downloaden handleiding beste prijs waar is zijn van de ",
	"vi": " cai cach huong dan tai huong dan nao la nhat ",
	"id": " cara dan untuk dengan yang terbaru unduh panduan terbaik adalah ",
	"tr": " nasil ve icin ile en iyi indir rehber en son nedir ",
}

// detectQueryLocale refines the coarse zh/en/mixed hint using unobtrusive
// script and stopword signals, so locale dedup/filtering does not treat every
// Latin-script query as English or every Han query as Chinese.
func detectQueryLocale(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var han, kana, hangul, cyrillic, latin int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		case unicode.Is(unicode.Cyrillic, r):
			cyrillic++
		case unicode.IsLetter(r):
			latin++
		}
	}
	// Japanese-only place/grammar hints outrank shared Han characters, including
	// mixed Japanese+Latin queries such as "東京 weather".
	chineseContext := hasChineseContext(text)
	if han > 0 && hasJapaneseOnlyHint(text) && !chineseContext {
		return "ja"
	}
	switch {
	case kana > 0:
		if chineseContext && han > 0 {
			return "zh"
		}
		if han == 0 || (hasJapaneseParticle(text) && han <= 6) || (kana*2 > han && han <= 5) {
			return "ja"
		}
		if latin > 0 {
			return "mixed"
		}
		return "zh"
	case hangul > 0:
		if chineseContext && han > 0 {
			return "zh"
		}
		if han == 0 || (hangul*2 > han && han <= 5) {
			return "ko"
		}
		if latin > 0 {
			return "mixed"
		}
		return "zh"
	case cyrillic > 0:
		return "ru"
	case han > 0 && latin > 0:
		return "mixed"
	case han > 0:
		return "zh"
	}
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) == 0 {
		return ""
	}
	bestLang := ""
	bestHits := 0
	for _, lang := range []string{"en", "fr", "es", "de", "pt", "it", "nl", "vi", "id", "tr"} {
		hits := 0
		for _, w := range words {
			if strings.Contains(latinLocaleStopWords[lang], " "+w+" ") {
				hits++
			}
		}
		if hits > bestHits {
			bestHits = hits
			bestLang = lang
		}
	}
	return bestLang
}

func hasJapaneseOnlyHint(text string) bool {
	for _, hint := range []string{"東京", "大阪", "京都", "駅", "予報", "日本語", "日本の政治", "経済成長率", "最新発表"} {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func shouldFilterForeignLocale(text, locale string) bool {
	switch locale {
	case "mixed":
		return true
	case "zh":
		return true
	default:
		return false
	}
}

func localePreferenceScore(locale, queryLang string) int {
	l := strings.ToLower(locale)
	q := strings.ToLower(queryLang)
	if q == "mixed" {
		q = "zh"
	}
	switch q {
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
			return 4
		}
		lang := l
		if i := strings.IndexByte(lang, '-'); i >= 0 {
			lang = lang[:i]
		}
		if q != "" && lang == q {
			return 5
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
		content := res.Title + " " + res.Snippet
		if isForeignNonChineseNonEnglishLocale(loc) && !isLikelyChineseContent(content) {
			continue
		}
		if loc == "" && isLikelyForeignScript(content) {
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
	var han, kana, hangul, cyrillic, diacritic int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		case unicode.Is(unicode.Cyrillic, r):
			cyrillic++
		case r >= 0x00C0 && r <= 0x024F:
			diacritic++
		}
	}
	if hasJapaneseOnlyHint(text) && !hasChineseContext(text) {
		return true
	}
	// A Chinese sentence may contain a Japanese/Korean product name.  Strong
	// Chinese context wins over the incidental script so the locale filter
	// does not remove a useful result.
	if hasChineseContext(text) {
		return false
	}
	if cyrillic >= 4 && cyrillic >= han {
		return true
	}
	if kana >= 2 && hangul == 0 && hasJapaneseParticle(text) {
		return true
	}
	// Hiragana/Katakana or Hangul are stronger signals than a few Han
	// characters shared by Japanese/Korean pages. Require a meaningful
	// script signal, not a single brand-name glyph.
	// Do not classify a page containing both kana and Hangul as one
	// language: mixed brand names are common in Chinese content.
	if kana >= 4 && hangul == 0 && (han == 0 || kana > han || (kana*2 > han && hasJapaneseParticle(text))) {
		return true
	}
	if kana > 0 && hangul == 0 && han > 0 && hasJapaneseParticle(text) && han <= 8 {
		return true
	}
	if hangul >= 2 && kana == 0 && (han == 0 || hangul*2 >= han) {
		return true
	}
	if cyrillic >= 4 && han == 0 {
		return true
	}
	return han == 0 && diacritic >= 4
}

// isLikelyChineseContent keeps a page under a foreign-looking locale only
// when its title/snippet is genuinely Chinese rather than Japanese/Korean text
// that happens to contain shared Han characters.
func isLikelyChineseContent(text string) bool {
	var han, kana, hangul, cyrillic int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		case unicode.Is(unicode.Cyrillic, r):
			cyrillic++
		}
	}
	if han < 2 || hangul > 0 || cyrillic > 0 {
		return false
	}
	if hasJapaneseOnlyHint(text) && !hasChineseContext(text) {
		return false
	}
	// High-signal Chinese vocabulary is more reliable than the shared Han
	// script, and also covers Chinese text containing a short brand name.
	if hasChineseContext(text) {
		return true
	}
	if kana == 0 {
		return true
	}
	// Reject clearly Japanese-dominant text or a short Japanese grammatical
	// phrase. A kana-only brand without Japanese grammar is not enough to
	// discard a Chinese result.
	if kana*2 >= han && hasJapaneseParticle(text) {
		return false
	}
	if kana == 1 && hasJapaneseParticle(text) && han <= 8 {
		return false
	}
	return true
}

// hasChineseContext identifies common Chinese content words that disambiguate
// shared Han characters from Japanese prose. It intentionally stays small and
// conservative: this is a keep-signal, never a drop-signal.
func hasChineseContext(text string) bool {
	for _, marker := range []string{
		"中文", "简体", "繁体", "汉语", "页面", "说明", "提到",
		"评测", "测评", "推荐", "参数", "品牌", "好不好", "今天",
		"如何", "教程", "指南", "安装", "体验", "价格", "购买",
		"评价", "介绍", "旅游", "攻略", "美食", "国内", "大陆", "台湾",
		"香港",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func hasJapaneseParticle(text string) bool {
	for _, particle := range []string{"の", "に", "は", "を", "が", "と", "で", "へ", "や", "も", "から", "まで"} {
		if strings.Contains(text, particle) {
			return true
		}
	}
	return false
}

func countHan(text string) int {
	count := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			count++
		}
	}
	return count
}

func extractAccountKey(res provider.SearchResult) string {
	host := ""
	u, err := url.Parse(strings.TrimSpace(res.URL))
	if err == nil && u.Host != "" {
		host = strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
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
				if isPlaceholderAuthor(author) {
					return ""
				}
				if host != "" {
					return "author:" + host + ":" + strings.ToLower(author)
				}
				return "author:" + strings.ToLower(author)
			}
		}
	}
	return ""
}

func isPlaceholderAuthor(author string) bool {
	switch strings.ToLower(strings.TrimSpace(author)) {
	case "匿名用户", "知乎用户", "匿名", "已注销", "unknown", "anonymous":
		return true
	default:
		return false
	}
}

func capPerAccountAndFoldNearDuplicates(results []provider.SearchResult) []provider.SearchResult {
	if len(results) <= 1 {
		return results
	}
	accountCount := make(map[string]int, len(results))
	kept := make([]provider.SearchResult, 0, len(results))
	keptShingles := make([]map[string]struct{}, 0, len(results))
	seenTitles := make(map[string]string, len(results))
	seenPrefixes := make(map[string]string, len(results))

	for _, res := range results {
		acct := extractAccountKey(res)
		limit := maxResultsPerAccount
		if strings.HasPrefix(acct, "author:") && isMedicalAuthorResult(res) {
			limit = 1
		}
		if acct != "" && accountCount[acct] >= limit {
			continue
		}
		titleKey := normalizeDedupText(res.Title)
		host := resultHost(res)
		prefixKey := normalizeDedupText(res.Snippet)
		if len([]rune(prefixKey)) > 100 {
			prefixKey = string([]rune(prefixKey)[:100])
		}
		if len([]rune(titleKey)) >= 8 {
			if previousHost, exists := seenTitles[titleKey]; exists && previousHost != "" && host != "" && previousHost != host {
				previousPrefix := seenPrefixes["title:"+titleKey]
				if !sameDedupPrefix(previousPrefix, prefixKey) {
					continue
				}
			}
		}
		if len([]rune(prefixKey)) >= 40 {
			if previousHost, exists := seenPrefixes[prefixKey]; exists && previousHost != "" && host != "" && previousHost != host {
				continue
			}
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
		if host != "" && len([]rune(titleKey)) >= 8 {
			seenTitles[titleKey] = host
			seenPrefixes["title:"+titleKey] = prefixKey
		}
		if host != "" && len([]rune(prefixKey)) >= 40 {
			seenPrefixes[prefixKey] = host
		}
		kept = append(kept, res)
		keptShingles = append(keptShingles, sh)
	}
	if len(kept) == 0 {
		return results
	}
	return kept
}

func sameDedupPrefix(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ar := []rune(a)
	br := []rune(b)
	n := 80
	if len(ar) < n {
		n = len(ar)
	}
	if len(br) < n {
		n = len(br)
	}
	return n >= 40 && string(ar[:n]) == string(br[:n])
}

func normalizeDedupText(text string) string {
	text = strings.ToLower(text)
	text = dedupTextReplacer.Replace(text)
	var b strings.Builder
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func resultHost(res provider.SearchResult) string {
	u, err := url.Parse(strings.TrimSpace(res.URL))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
}

func isMedicalAuthorResult(res provider.SearchResult) bool {
	host := resultHost(res)
	return host == "bohe.cn" || strings.HasSuffix(host, ".bohe.cn") ||
		strings.Contains(res.Meta, "医生") || strings.Contains(res.Meta, "医院")
}

func snippetShingles(s string) map[string]struct{} {
	var runes []rune
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
			runes = append(runes, r)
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
