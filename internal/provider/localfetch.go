package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	readability "codeberg.org/readeck/go-readability/v2"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
)

const maxLocalFetchBytes = 8 << 20 // 8 MiB

// LocalFetcher performs SSRF-guarded HTTP fetching with Readability + HTML-to-Markdown cleanup.
type LocalFetcher struct {
	cfg     config.FetchConfig
	proxy   string
	client  *http.Client
	enabled bool
}

var (
	_             Fetcher          = (*LocalFetcher)(nil)
	_             FallbackProvider = (*LocalFetcher)(nil)
	htmlMetaRe                     = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	htmlCharsetRe                  = regexp.MustCompile(`(?i)charset[ \t]*=[ \t]*[\"']?[ \t]*([a-zA-Z0-9._-]+)`)
)

// NewLocalFetcher builds a local fallback fetcher.
func NewLocalFetcher(fetchCfg config.FetchConfig, proxyMode string, timeout time.Duration) *LocalFetcher {
	return &LocalFetcher{
		cfg:     fetchCfg,
		proxy:   proxyMode,
		client:  netutil.NewSafeFetchClient(proxyMode, timeout, fetchCfg.AllowPrivateURLs),
		enabled: true,
	}
}

// NewLocalFetcherWithClient allows injecting a custom http.Client for testing.
func NewLocalFetcherWithClient(fetchCfg config.FetchConfig, client *http.Client) *LocalFetcher {
	return &LocalFetcher{
		cfg:     fetchCfg,
		client:  client,
		enabled: true,
	}
}

func (l *LocalFetcher) Name() string     { return "local" }
func (l *LocalFetcher) Configured() bool { return l.enabled }
func (l *LocalFetcher) IsFallback() bool { return true }

func (l *LocalFetcher) Status() ProviderStatus {
	return ProviderStatus{
		Name:       "local",
		Enabled:    l.enabled,
		Configured: l.enabled,
		Supports:   []string{"fetch"},
	}
}

func (l *LocalFetcher) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	start := time.Now()
	safeURL := netutil.RedactURL(req.URL)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return nil, NewRequestError("local", fmt.Sprintf("create request for %s", safeURL))
	}
	ua := l.cfg.LocalUserAgent
	if ua == "" {
		ua = "web-search-mcp/0.1"
	}
	httpReq.Header.Set("User-Agent", ua)
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,text/markdown,text/plain;q=0.9,*/*;q=0.5")

	resp, err := l.client.Do(httpReq)
	if err != nil {
		return nil, NewTransportError("local", fmt.Errorf("local fetch %s: %s", safeURL, RedactAttemptError(err)))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewAPIError("local", resp.StatusCode, keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), fmt.Sprintf("HTTP %d for %s", resp.StatusCode, safeURL))
	}

	body, err := ReadBodyLimited(resp.Body, maxLocalFetchBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return nil, NewResponseError("local", "response exceeds maximum size", err)
		}
		return nil, NewTransportError("local", fmt.Errorf("local fetch read body: %s", RedactAttemptError(err)))
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	body, err = decodeFetchBody(body, resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, NewResponseError("local", "decode response charset", err)
	}

	finalURL := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	switch {
	case isPlainTextMedia(mediaType):
		text := strings.TrimSpace(string(body))
		if text == "" {
			return nil, NewRequestError("local", fmt.Sprintf("empty content for %s", netutil.RedactURL(finalURL)))
		}
		return &FetchResponse{
			Provider: "local",
			URL:      finalURL,
			Title:    ExtractMarkdownTitle(text),
			Content:  text,
			Elapsed:  time.Since(start),
		}, nil

	case mediaType == "" || mediaType == "text/html" || mediaType == "application/xhtml+xml":
		title, md, err := extractHTMLToMarkdown(body, finalURL)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(md) == "" {
			return nil, NewRequestError("local", fmt.Sprintf("extracted empty markdown for %s", netutil.RedactURL(finalURL)))
		}
		return &FetchResponse{
			Provider: "local",
			URL:      finalURL,
			Title:    title,
			Content:  md,
			Elapsed:  time.Since(start),
		}, nil

	default:
		return nil, NewRequestError("local", fmt.Sprintf("unsupported content-type %q for %s", mediaType, netutil.RedactURL(finalURL)))
	}
}

func decodeFetchBody(body []byte, contentType string) ([]byte, error) {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	declaredCharset := strings.TrimSpace(params["charset"]) != ""
	isHTML := mediaType == "" || strings.EqualFold(mediaType, "text/html") || strings.EqualFold(mediaType, "application/xhtml+xml")
	if !declaredCharset && !isHTML && !hasUTF8OrUTF16BOM(body) {
		return body, nil
	}
	if !declaredCharset {
		if isHTML && !hasHTMLCharsetDeclaration(body) && !hasUTF8OrUTF16BOM(body) {
			return body, nil
		}
		if isHTML {
			if label := htmlCharsetLabel(body); label != "" {
				if strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "utf8") {
					return body, nil
				}
				if enc, _ := charset.Lookup(label); enc != nil {
					return decodeWithEncoding(body, enc)
				}
			}
		}
		enc, name, certain := charset.DetermineEncoding(body, contentType)
		if enc == nil || !certain || strings.EqualFold(name, "utf-8") {
			return body, nil
		}
		return decodeWithEncoding(body, enc)
	}
	reader, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		return nil, err
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

func hasHTMLCharsetDeclaration(body []byte) bool {
	return htmlCharsetLabel(body) != ""
}

func htmlCharsetLabel(body []byte) string {
	probe := body
	if len(probe) > 4096 {
		probe = probe[:4096]
	}
	for _, tag := range htmlMetaRe.FindAll(probe, -1) {
		match := htmlCharsetRe.FindSubmatch(tag)
		if len(match) == 2 {
			return strings.TrimSpace(string(match[1]))
		}
	}
	return ""
}

func decodeWithEncoding(body []byte, enc encoding.Encoding) ([]byte, error) {
	return io.ReadAll(enc.NewDecoder().Reader(bytes.NewReader(body)))
}

func hasUTF8OrUTF16BOM(body []byte) bool {
	return len(body) >= 2 && ((body[0] == 0xff && body[1] == 0xfe) || (body[0] == 0xfe && body[1] == 0xff)) ||
		len(body) >= 3 && body[0] == 0xef && body[1] == 0xbb && body[2] == 0xbf
}

func isPlainTextMedia(mt string) bool {
	switch mt {
	case "text/plain", "text/markdown", "text/x-markdown", "application/json", "application/xml", "text/xml", "text/csv", "application/yaml", "text/yaml":
		return true
	default:
		return strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml")
	}
}

func extractHTMLToMarkdown(body []byte, pageURL string) (string, string, error) {
	parsedURL, _ := url.Parse(pageURL)
	article, err := readability.FromReader(bytes.NewReader(body), parsedURL)
	if err == nil && article.Node != nil {
		var htmlBuf bytes.Buffer
		if renderErr := article.RenderHTML(&htmlBuf); renderErr == nil && htmlBuf.Len() > 0 {
			if md, convErr := htmltomarkdown.ConvertString(htmlBuf.String()); convErr == nil && strings.TrimSpace(md) != "" {
				title := strings.TrimSpace(article.Title())
				if title == "" {
					title = ExtractMarkdownTitle(md)
				}
				return title, strings.TrimSpace(md), nil
			}
		}
	}

	// Fallback: convert raw HTML directly if readability couldn't isolate an article node.
	md, convErr := htmltomarkdown.ConvertString(string(body))
	if convErr != nil {
		return "", "", fmt.Errorf("convert html to markdown: %w", convErr)
	}
	md = strings.TrimSpace(md)
	title := ""
	if err == nil {
		title = strings.TrimSpace(article.Title())
	}
	if title == "" {
		title = ExtractMarkdownTitle(md)
	}
	return title, md, nil
}
