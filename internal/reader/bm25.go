package reader

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
)

const (
	defaultSectionLimit = 3000 // runes before splitting a large section at paragraph boundaries
	bm25K1              = 1.5
	bm25B               = 0.75
)

// Section is a structural chunk of a Markdown page.
type Section struct {
	ID      string  `json:"id"`
	Heading string  `json:"heading"`
	Level   int     `json:"level"`
	Text    string  `json:"text"`
	Chars   int     `json:"chars"`
	Score   float64 `json:"score,omitempty"`
}

// Document represents a parsed Markdown page split into addressable sections.
type Document struct {
	ContentID  string
	TotalChars int
	Sections   []Section
}

// Parse splits Markdown content into heading-based sections and computes an 8-char SHA-256 ContentID.
func Parse(markdown string) Document {
	normalized := strings.ReplaceAll(markdown, "\r\n", "\n")
	sum := sha256.Sum256([]byte(normalized))
	contentID := hex.EncodeToString(sum[:4])

	rawSections := splitByHeadings(normalized)
	finalSections := make([]Section, 0, len(rawSections))

	for _, sec := range rawSections {
		parts := splitOversized(sec, defaultSectionLimit)
		finalSections = append(finalSections, parts...)
	}

	if len(finalSections) == 0 && strings.TrimSpace(normalized) != "" {
		finalSections = append(finalSections, Section{
			Heading: "Document",
			Level:   0,
			Text:    strings.TrimSpace(normalized),
		})
	}

	for i := range finalSections {
		finalSections[i].ID = fmt.Sprintf("s%d", i)
		finalSections[i].Chars = len([]rune(finalSections[i].Text))
	}

	return Document{
		ContentID:  contentID,
		TotalChars: len([]rune(normalized)),
		Sections:   finalSections,
	}
}

// FocusResult holds the ranked passages and full outline for a web_read call.
type FocusResult struct {
	ContentID   string
	TotalChars  int
	ReturnedAll bool
	Outline     []Section
	Selected    []Section
}

// SelectByFocus ranks sections using Okapi BM25 against focus and packs the top
// sections into maxChars while returning the complete section outline.
func (d Document) SelectByFocus(focus string, maxChars int) FocusResult {
	if maxChars <= 0 {
		maxChars = 6000
	}

	// Short document that fits whole within budget.
	if d.TotalChars <= maxChars {
		selected := make([]Section, len(d.Sections))
		copy(selected, d.Sections)
		return FocusResult{
			ContentID:   d.ContentID,
			TotalChars:  d.TotalChars,
			ReturnedAll: true,
			Outline:     d.Sections,
			Selected:    selected,
		}
	}

	qTerms := Tokenize(focus)
	if len(qTerms) == 0 {
		// No focus query: take leading sections in document order up to budget.
		selected := make([]Section, 0, len(d.Sections))
		used := 0
		for _, sec := range d.Sections {
			if used > 0 && used+sec.Chars > maxChars {
				break
			}
			selected = append(selected, takeUpToRunes(sec, maxChars-used))
			used += len([]rune(selected[len(selected)-1].Text))
			if used >= maxChars {
				break
			}
		}
		return FocusResult{
			ContentID:  d.ContentID,
			TotalChars: d.TotalChars,
			Outline:    d.Sections,
			Selected:   selected,
		}
	}

	// Build BM25 corpus statistics across sections.
	n := len(d.Sections)
	docTokens := make([][]string, n)
	headingTokens := make([][]string, n)
	docFreq := make(map[string]int)
	totalLen := 0

	for i, sec := range d.Sections {
		toks := Tokenize(sec.Text)
		htoks := Tokenize(sec.Heading)
		docTokens[i] = toks
		headingTokens[i] = htoks
		totalLen += len(toks) + len(htoks)

		seen := make(map[string]struct{}, len(toks)+len(htoks))
		for _, t := range toks {
			seen[t] = struct{}{}
		}
		for _, t := range htoks {
			seen[t] = struct{}{}
		}
		for t := range seen {
			docFreq[t]++
		}
	}

	avgDL := 1.0
	if n > 0 && totalLen > 0 {
		avgDL = float64(totalLen) / float64(n)
	}

	type scoredIdx struct {
		idx   int
		score float64
	}
	ranked := make([]scoredIdx, n)
	for i := range d.Sections {
		tf := make(map[string]float64)
		for _, t := range docTokens[i] {
			tf[t] += 1.0
		}
		for _, t := range headingTokens[i] {
			tf[t] += 2.0 // Boost matches in section headings.
		}
		dl := float64(len(docTokens[i]) + len(headingTokens[i]))
		// Floor document length to prevent ultra-short breadcrumbs (e.g. "Docs · Privacy")
		// from receiving artificially inflated BM25 length-normalized scores.
		effDL := math.Max(dl, 25.0)
		score := 0.0
		for _, qt := range qTerms {
			freq := tf[qt]
			if freq == 0 {
				continue
			}
			df := float64(docFreq[qt])
			idf := math.Log(1.0 + (float64(n)-df+0.5)/(df+0.5))
			num := freq * (bm25K1 + 1.0)
			den := freq + bm25K1*(1.0-bm25B+bm25B*(effDL/avgDL))
			score += idf * (num / den)
		}
		if d.Sections[i].Chars < 40 {
			score *= 0.35
		}
		ranked[i] = scoredIdx{idx: i, score: score}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].idx < ranked[j].idx
	})

	chosenIdx := make(map[int]float64)
	used := 0
	topScore := 0.0
	if len(ranked) > 0 {
		topScore = ranked[0].score
	}
	for _, r := range ranked {
		sec := d.Sections[r.idx]
		if len(chosenIdx) > 0 && r.score == 0 {
			break
		}
		if len(chosenIdx) > 0 && sec.Chars < 30 && topScore > 0 && r.score < topScore*0.20 {
			continue
		}
		if used > 0 && used+sec.Chars > maxChars {
			continue
		}
		chosenIdx[r.idx] = r.score
		if sec.Chars > maxChars-used {
			used = maxChars
			break
		}
		used += sec.Chars
	}

	// Preserve reading order among chosen sections.
	selected := make([]Section, 0, len(chosenIdx))
	rem := maxChars
	for i, sec := range d.Sections {
		sc, ok := chosenIdx[i]
		if !ok {
			continue
		}
		s := takeUpToRunes(sec, rem)
		s.Score = sc
		selected = append(selected, s)
		rem -= len([]rune(s.Text))
		if rem <= 0 {
			break
		}
	}

	return FocusResult{
		ContentID:  d.ContentID,
		TotalChars: d.TotalChars,
		Outline:    d.Sections,
		Selected:   selected,
	}
}

// GetSection retrieves a specific section by ID (e.g. "s2") and validates contentID if supplied.
func (d Document) GetSection(sectionID, expectedContentID string) (Section, bool, error) {
	if expectedContentID != "" && expectedContentID != d.ContentID {
		return Section{}, true, fmt.Errorf("WEB_READ_PAGE_CHANGED: page changed (expected content_id %s, current %s); call web_read with focus to refresh outline", expectedContentID, d.ContentID)
	}
	want := strings.ToLower(strings.TrimSpace(sectionID))
	for _, sec := range d.Sections {
		if sec.ID == want {
			return sec, false, nil
		}
	}
	return Section{}, false, fmt.Errorf("section %q not found (available: s0..s%d)", sectionID, max(0, len(d.Sections)-1))
}

// Tokenize splits text into searchable terms: lowercased Latin/alphanumeric words
// plus CJK unigrams and overlapping bigrams for Chinese/Japanese/Korean queries.
func Tokenize(text string) []string {
	var tokens []string
	var latinBuf strings.Builder
	var cjkRun []rune

	flushLatin := func() {
		if latinBuf.Len() == 0 {
			return
		}
		w := latinBuf.String()
		latinBuf.Reset()
		if len(w) >= 2 && !isStopWord(w) {
			tokens = append(tokens, w)
		}
	}

	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		for i, r := range cjkRun {
			tokens = append(tokens, string(r))
			if i+1 < len(cjkRun) {
				tokens = append(tokens, string([]rune{r, cjkRun[i+1]}))
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r):
			flushLatin()
			cjkRun = append(cjkRun, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			flushCJK()
			latinBuf.WriteRune(unicode.ToLower(r))
		default:
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return tokens
}

func splitByHeadings(md string) []Section {
	lines := strings.Split(md, "\n")
	var sections []Section
	var curHeading = "Overview"
	var curLevel = 0
	var buf []string
	inFence := false
	fenceChar := byte(0)

	flush := func() {
		text := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = buf[:0]
		if text == "" {
			return
		}
		sections = append(sections, Section{
			Heading: curHeading,
			Level:   curLevel,
			Text:    text,
		})
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			ch := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			buf = append(buf, line)
			continue
		}

		if !inFence {
			if lvl, title, ok := parseATXHeading(trimmed); ok {
				flush()
				curHeading = title
				curLevel = lvl
				buf = append(buf, line)
				continue
			}
		}
		buf = append(buf, line)
	}
	flush()
	return sections
}

func parseATXHeading(line string) (int, string, bool) {
	if !strings.HasPrefix(line, "#") {
		return 0, "", false
	}
	lvl := 0
	for lvl < len(line) && lvl < 6 && line[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl >= len(line) {
		return 0, "", false
	}
	rest := line[lvl:]
	if rest[0] == ' ' {
		rest = rest[1:]
	} else if lvl >= 2 {
		// Accept CJK headings written without a space after "##" (e.g. "##一、概述")
		// while keeping "#tag" and "#123" as plain text.
		r := []rune(rest)[0]
		if !unicode.Is(unicode.Han, r) {
			return 0, "", false
		}
	} else {
		return 0, "", false
	}
	title := strings.TrimSpace(strings.TrimRight(rest, "# "))
	if title == "" {
		return 0, "", false
	}
	return lvl, title, true
}

func splitOversized(sec Section, limit int) []Section {
	if len([]rune(sec.Text)) <= limit {
		return []Section{sec}
	}
	paras := strings.Split(sec.Text, "\n\n")
	var out []Section
	var cur strings.Builder
	curLen := 0
	part := 1

	flush := func() {
		t := strings.TrimSpace(cur.String())
		cur.Reset()
		curLen = 0
		if t == "" {
			return
		}
		heading := sec.Heading
		if part > 1 {
			heading = fmt.Sprintf("%s (part %d)", sec.Heading, part)
		}
		out = append(out, Section{
			Heading: heading,
			Level:   sec.Level,
			Text:    t,
		})
		part++
	}

	for _, p := range paras {
		pLen := len([]rune(p))
		if curLen > 0 && curLen+pLen+2 > limit {
			flush()
		}
		if pLen > limit {
			flush()
			runes := []rune(p)
			for i := 0; i < len(runes); i += limit {
				end := min(len(runes), i+limit)
				cur.WriteString(string(runes[i:end]))
				curLen = end - i
				flush()
			}
			continue
		}
		if curLen > 0 {
			cur.WriteString("\n\n")
			curLen += 2
		}
		cur.WriteString(p)
		curLen += pLen
	}
	flush()
	return out
}

func takeUpToRunes(sec Section, maxRunes int) Section {
	runes := []rune(sec.Text)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return sec
	}
	sec.Text = string(runes[:maxRunes]) + "\n...(truncated)"
	return sec
}

// ExtractSnippet compresses an oversized search snippet to at most maxRunes runes
// by BM25-ranking its paragraphs/sentences against query. When query has no matches
// or the text cannot be split meaningfully, it falls back to a prefix slice.
func ExtractSnippet(text, query string, maxRunes int) string {
	if maxRunes <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	qTerms := dedupeQueryTerms(Tokenize(query))
	chunks := splitSnippetChunks(text, maxRunes)
	if len(qTerms) == 0 || len(chunks) <= 1 {
		return string(runes[:maxRunes]) + "…"
	}

	n := len(chunks)
	docTokens := make([][]string, n)
	docFreq := make(map[string]int)
	totalLen := 0
	for i, c := range chunks {
		toks := Tokenize(c)
		docTokens[i] = toks
		totalLen += len(toks)
		seen := make(map[string]struct{}, len(toks))
		for _, t := range toks {
			seen[t] = struct{}{}
		}
		for t := range seen {
			docFreq[t]++
		}
	}
	avgDL := 1.0
	if totalLen > 0 {
		avgDL = float64(totalLen) / float64(n)
	}

	type scoredChunk struct {
		idx   int
		chars int
		score float64
	}
	coverageTerms := coverageQueryTerms(qTerms)
	ranked := make([]scoredChunk, n)
	bestScore := 0.0
	for i := range chunks {
		tf := make(map[string]float64)
		for _, t := range docTokens[i] {
			tf[t] += 1.0
		}
		effDL := math.Max(float64(len(docTokens[i])), 25.0)
		score := 0.0
		for _, qt := range qTerms {
			freq := tf[qt]
			if freq == 0 {
				continue
			}
			df := float64(docFreq[qt])
			idf := math.Log(1.0 + (float64(n)-df+0.5)/(df+0.5))
			num := freq * (bm25K1 + 1.0)
			den := freq + bm25K1*(1.0-bm25B+bm25B*(effDL/avgDL))
			score += idf * (num / den)
		}
		matchedTerms := 0
		for _, qt := range coverageTerms {
			if tf[qt] > 0 {
				matchedTerms++
			}
		}
		if matchedTerms > 0 && len(coverageTerms) > 1 {
			// Reward passages covering more distinct query terms over fluff repeating one generic word.
			coverage := float64(matchedTerms) / float64(len(coverageTerms))
			score *= 0.55 + 0.45*coverage
		}
		cLen := len([]rune(chunks[i]))
		if cLen < 40 {
			score *= 0.35
		}
		if i == 0 && score > 0 {
			score += 0.05 // keep natural intro on near-ties
		}
		if score > bestScore {
			bestScore = score
		}
		ranked[i] = scoredChunk{idx: i, chars: cLen, score: score}
	}
	if bestScore <= 0 {
		return string(runes[:maxRunes]) + "…"
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].idx < ranked[j].idx
	})

	// Reserve small room for ellipsis markers so final length stays within budget.
	budget := maxRunes
	var chosen []int
	used := 0
	for _, rc := range ranked {
		if len(chosen) > 0 && rc.score <= 0 {
			break
		}
		sepCost := 0
		if len(chosen) > 0 {
			sepCost = 3 // "\n…\n"
		}
		if len(chosen) > 0 && used+sepCost+rc.chars > budget {
			continue
		}
		chosen = append(chosen, rc.idx)
		if rc.chars > budget-used-sepCost {
			used = budget
			break
		}
		used += sepCost + rc.chars
	}
	sort.Ints(chosen)

	var b strings.Builder
	if chosen[0] > 0 {
		b.WriteString("…")
	}
	for i, idx := range chosen {
		if i > 0 {
			if idx == chosen[i-1]+1 {
				b.WriteString("\n\n")
			} else {
				b.WriteString("\n…\n")
			}
		}
		chunkText := chunks[idx]
		if len(chosen) == 1 {
			cr := []rune(chunkText)
			if len(cr) > maxRunes {
				chunkText = string(cr[:maxRunes])
			}
		}
		b.WriteString(chunkText)
	}
	if chosen[len(chosen)-1] < n-1 || len([]rune(chunks[chosen[len(chosen)-1]])) > maxRunes {
		b.WriteString("…")
	}
	return b.String()
}

func dedupeQueryTerms(terms []string) []string {
	if len(terms) <= 1 {
		return terms
	}
	seen := make(map[string]struct{}, len(terms))
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func splitSnippetChunks(text string, maxRunes int) []string {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	rawParts := splitNonEmpty(norm, "\n\n")
	if len(rawParts) < 2 {
		rawParts = splitNonEmpty(norm, "\n")
	}
	if len(rawParts) < 2 {
		rawParts = splitSentences(norm, 260)
	}
	if len(rawParts) < 2 {
		return rawParts
	}

	// Merge tiny leading/heading fragments into neighboring paragraphs so headings stay with content.
	var merged []string
	for _, p := range rawParts {
		if len(merged) > 0 && len([]rune(merged[len(merged)-1])) < 60 && len([]rune(merged[len(merged)-1]))+len([]rune(p))+2 <= maxRunes {
			merged[len(merged)-1] = merged[len(merged)-1] + "\n" + p
			continue
		}
		merged = append(merged, p)
	}

	// Split any single oversized chunk at sentence boundaries so BM25 can target relevant passages.
	out := make([]string, 0, len(merged))
	for _, p := range merged {
		if len([]rune(p)) <= maxRunes {
			out = append(out, p)
			continue
		}
		sub := splitSentences(p, maxRunes/2)
		if len(sub) > 1 {
			out = append(out, sub...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

func splitNonEmpty(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func splitSentences(s string, targetRunes int) []string {
	if targetRunes < 80 {
		targetRunes = 80
	}
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i < len(runes); i++ {
		if i-start+1 < targetRunes {
			continue
		}
		switch runes[i] {
		case '。', '！', '？', '\n':
			if seg := strings.TrimSpace(string(runes[start : i+1])); seg != "" {
				out = append(out, seg)
			}
			start = i + 1
		case '.', '!', '?':
			if i+1 == len(runes) || unicode.IsSpace(runes[i+1]) {
				if seg := strings.TrimSpace(string(runes[start : i+1])); seg != "" {
					out = append(out, seg)
				}
				start = i + 1
			}
		}
	}
	if start < len(runes) {
		if seg := strings.TrimSpace(string(runes[start:])); seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func isStopWord(w string) bool {
	switch w {
	case "the", "and", "for", "with", "that", "this", "from", "are", "was", "were", "have", "has", "not", "but", "can", "all", "your", "you", "into", "about", "how", "what", "when", "where", "why", "to", "in", "is", "it", "of", "on", "at", "by", "or", "as", "if", "be", "do", "an", "we", "he", "she", "they", "their", "our", "its", "will", "would", "could", "should", "also", "than", "then", "there", "which", "who", "whom", "these", "those", "been", "being", "had", "her", "him", "his", "me", "my", "us", "so", "no", "up", "out", "over", "under":
		return true
	default:
		return false
	}
}

func coverageQueryTerms(terms []string) []string {
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		runes := []rune(term)
		if len(runes) == 1 && isCJKQueryRune(runes[0]) {
			continue
		}
		out = append(out, term)
	}
	if len(out) == 0 {
		return terms
	}
	return out
}

func isCJKQueryRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}
