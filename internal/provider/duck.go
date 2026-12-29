package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	stdhtml "html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
)

const (
	duckProviderName     = "duck"
	duckMaxResponseBytes = 4 << 20
)

// Duck implements Searcher against DuckDuckGo's no-key HTML endpoint.
// This is not an official general-search API; DuckDuckGo may rate-limit or
// return an anti-bot challenge, in which case the call fails as a provider error.
type Duck struct {
	cfg    config.DuckConfig
	client *http.Client
}

var (
	_ Searcher         = (*Duck)(nil)
	_ ImageSearcher    = (*Duck)(nil)
	_ FallbackProvider = (*Duck)(nil)
)

// NewDuck constructs the keyless DuckDuckGo search provider.
func NewDuck(cfg config.DuckConfig, client *http.Client) *Duck {
	return &Duck{cfg: cfg, client: client}
}

func (d *Duck) Name() string     { return duckProviderName }
func (d *Duck) Configured() bool { return d.cfg.Enabled }
func (d *Duck) IsFallback() bool { return true }

func (d *Duck) Status() ProviderStatus {
	return ProviderStatus{
		Name:       duckProviderName,
		Enabled:    d.cfg.Enabled,
		Configured: d.Configured(),
		Supports:   []string{"search", "image_search"},
		BaseURL:    d.cfg.BaseURL,
	}
}

// Search fetches one DuckDuckGo HTML result page and parses its organic results.
func (d *Duck) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !d.Configured() {
		return nil, errors.New("duck is not enabled")
	}
	start := time.Now()

	params := url.Values{}
	q := strings.TrimSpace(req.Query)
	allowedDomains := cleanSearchValues(req.AllowedDomains)
	blockedDomains := cleanSearchValues(req.BlockedDomains)
	if len(allowedDomains) == 1 {
		q += " site:" + allowedDomains[0]
	}
	for _, domain := range blockedDomains {
		q += " -site:" + domain
	}
	params.Set("q", q)
	if region := strings.TrimSpace(d.cfg.Region); region != "" {
		params.Set("kl", region)
	}
	if kp := duckSafeSearch(d.cfg.SafeSearch); kp != "" {
		params.Set("kp", kp)
	}
	if df := duckDateFilter(req); df != "" {
		params.Set("df", df)
	}

	base := strings.TrimRight(strings.TrimSpace(d.cfg.BaseURL), "/")
	if base == "" {
		base = "https://html.duckduckgo.com/html"
	}
	endpoint := base + "/?" + params.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, NewRequestError(duckProviderName, "create request", err)
	}
	ua := strings.TrimSpace(d.cfg.UserAgent)
	if ua == "" {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	}
	httpReq.Header.Set("User-Agent", ua)
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	httpReq.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := d.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, duckMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	if len(raw) > duckMaxResponseBytes {
		return nil, NewAPIError(duckProviderName, http.StatusBadGateway, 0, "response exceeds maximum size")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError(
			duckProviderName,
			resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			extractErrorMessage(raw, resp.Status),
		)
	}

	limit := req.Count
	if limit <= 0 {
		limit = 10
	}
	parsed, err := parseDuckResults(raw, 0)
	if err != nil {
		return nil, NewAPIError(duckProviderName, 0, 0, "decode search results: "+err.Error(), err)
	}
	if len(parsed) == 0 {
		if duckLooksLikeChallenge(raw) {
			return nil, NewAPIError(duckProviderName, http.StatusTooManyRequests, 0, "DuckDuckGo returned an anti-bot challenge")
		}
		if !strings.Contains(strings.ToLower(string(raw)), "no results") {
			return nil, NewAPIError(duckProviderName, http.StatusBadGateway, 0, "duck search returned no parseable results")
		}
	}
	results := filterResultsByDomains(parsed, allowedDomains, blockedDomains)
	if len(results) > limit {
		results = results[:limit]
	}

	return &SearchResponse{
		Provider: duckProviderName,
		Query:    strings.TrimSpace(req.Query),
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

func duckSafeSearch(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off":
		return "-2"
	case "strict":
		return "1"
	case "moderate", "":
		return "-1"
	default:
		return ""
	}
}

func duckDateFilter(req SearchRequest) string {
	switch normalizeTavilyTimeRange(req.TimeRange, req.RecencyDays) {
	case "day":
		return "d"
	case "week":
		return "w"
	case "month":
		return "m"
	case "year":
		return "y"
	default:
		return ""
	}
}

func parseDuckResults(raw []byte, limit int) ([]SearchResult, error) {
	doc, err := xhtml.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var results []SearchResult
	current := -1

	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			if hasNodeClass(n, "result__a") && !hasAncestorClass(n, "result--ad") {
				href := duckResultURL(nodeAttr(n, "href"))
				title := normalizeHTMLText(nodeText(n))
				if href != "" && title != "" {
					results = append(results, SearchResult{
						Title:   title,
						URL:     href,
						Sources: []string{duckProviderName},
					})
					current = len(results) - 1
				}
			} else if current >= 0 && results[current].Snippet == "" &&
				hasNodeClass(n, "result__snippet") && !hasAncestorClass(n, "result--ad") {
				if snippet := normalizeHTMLText(nodeText(n)); snippet != "" {
					results[current].Snippet = snippet
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func duckLooksLikeChallenge(raw []byte) bool {
	body := strings.ToLower(string(raw))
	for _, marker := range []string{
		"anomaly-modal",
		"bots use duckduckgo",
		"challenge-form",
		"/anomaly",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

func duckResultURL(raw string) string {
	href := strings.TrimSpace(stdhtml.UnescapeString(raw))
	if href == "" {
		return ""
	}
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return href
	}
	host := strings.ToLower(parsed.Hostname())
	isDuckHost := host == "duckduckgo.com" || strings.HasSuffix(host, ".duckduckgo.com")
	if isDuckHost && parsed.Path == "/y.js" {
		return ""
	}
	if uddg := parsed.Query().Get("uddg"); uddg != "" {
		if host == "" || isDuckHost {
			return strings.TrimSpace(uddg)
		}
	}
	return href
}

func hasNodeClass(n *xhtml.Node, class string) bool {
	for _, c := range strings.Fields(nodeAttr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func hasAncestorClass(n *xhtml.Node, class string) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if hasNodeClass(p, class) {
			return true
		}
	}
	return false
}

func nodeAttr(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.TextNode {
			b.WriteString(node.Data)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return b.String()
}

func normalizeHTMLText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

var duckVQDPattern = regexp.MustCompile(`(?i)(?:vqd=['"]?|"vqd"\s*:\s*")([0-9-]+)`)

type duckImageResponse struct {
	Results []struct {
		Image     string `json:"image"`
		Thumbnail string `json:"thumbnail"`
		URL       string `json:"url"`
		Title     string `json:"title"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
	} `json:"results"`
}

func (d *Duck) SearchImages(ctx context.Context, req ImageSearchRequest) (*ImageSearchResponse, error) {
	if !d.Configured() {
		return nil, errors.New("duck image search is not configured")
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		return nil, NewRequestError(duckProviderName, "image query is required")
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	start := time.Now()
	initialBase, apiURL, err := duckImageEndpoints(d.cfg.BaseURL)
	if err != nil {
		return nil, NewRequestError(duckProviderName, "parse image base URL", err)
	}
	initialURL := initialBase + "/?q=" + url.QueryEscape(q) + "&iax=images&ia=images"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, initialURL, nil)
	if err != nil {
		return nil, NewRequestError(duckProviderName, "create image request", err)
	}
	ua := strings.TrimSpace(d.cfg.UserAgent)
	if ua == "" {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	}
	httpReq.Header.Set("User-Agent", ua)
	resp, err := d.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError(duckProviderName, resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(raw, resp.Status))
	}
	match := duckVQDPattern.FindSubmatch(raw)
	if len(match) < 2 {
		if duckLooksLikeChallenge(raw) {
			return nil, NewAPIError(duckProviderName, http.StatusTooManyRequests, 0, "DuckDuckGo returned an anti-bot challenge")
		}
		return nil, NewAPIError(duckProviderName, http.StatusBadGateway, 0, "DuckDuckGo image search missing vqd token")
	}
	params := url.Values{
		"q":   []string{q},
		"o":   []string{"json"},
		"vqd": []string{string(match[1])},
	}
	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = strings.TrimSpace(d.cfg.Region)
	}
	if region != "" {
		params.Set("l", region)
	}
	safe := strings.TrimSpace(req.SafeSearch)
	if safe == "" {
		safe = d.cfg.SafeSearch
	}
	if p := duckSafeSearch(safe); p != "" {
		params.Set("p", p)
	}
	apiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, NewRequestError(duckProviderName, "create image API request", err)
	}
	apiReq.Header.Set("User-Agent", ua)
	apiReq.Header.Set("Referer", initialURL)
	apiResp, err := d.client.Do(apiReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	defer apiResp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(apiResp.Body, duckMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(duckProviderName, err)
	}
	if len(body) > duckMaxResponseBytes {
		return nil, NewAPIError(duckProviderName, http.StatusBadGateway, 0, "image response exceeds maximum size")
	}
	if apiResp.StatusCode < 200 || apiResp.StatusCode >= 300 {
		return nil, NewAPIError(duckProviderName, apiResp.StatusCode, keypool.ParseRetryAfter(apiResp.Header.Get("Retry-After"), time.Now()), extractErrorMessage(body, apiResp.Status))
	}
	var decoded duckImageResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, NewAPIError(duckProviderName, http.StatusBadGateway, 0, "decode image response: "+err.Error(), err)
	}
	out := make([]ImageResult, 0, count)
	for _, item := range decoded.Results {
		if strings.TrimSpace(item.Image) == "" {
			continue
		}
		out = append(out, ImageResult{
			Title:        strings.TrimSpace(item.Title),
			ImageURL:     strings.TrimSpace(item.Image),
			ThumbnailURL: strings.TrimSpace(item.Thumbnail),
			SourceURL:    strings.TrimSpace(item.URL),
			Width:        item.Width,
			Height:       item.Height,
		})
		if len(out) >= count {
			break
		}
	}
	elapsed := time.Since(start)
	return &ImageSearchResponse{
		Provider:  duckProviderName,
		Query:     q,
		Results:   out,
		Elapsed:   elapsed,
		ElapsedMs: elapsed.Milliseconds(),
	}, nil
}

// duckImageEndpoints derives the vqd page base and /i.js endpoint from DuckConfig.BaseURL.
// The default HTML search base (html.duckduckgo.com/html/) does not serve /i.js, so we
// map it to duckduckgo.com while leaving custom/test base URLs intact.
func duckImageEndpoints(baseURL string) (string, string, error) {
	raw := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if raw == "" {
		raw = "https://duckduckgo.com"
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", "", err
	}
	if strings.EqualFold(parsed.Hostname(), "html.duckduckgo.com") {
		parsed.Host = "duckduckgo.com"
		parsed.Path = ""
		raw = strings.TrimRight(parsed.String(), "/")
	}
	return raw, parsed.Scheme + "://" + parsed.Host + "/i.js", nil
}
