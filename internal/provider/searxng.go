package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
)

const (
	searxngProviderName     = "searxng"
	searxngMaxResponseBytes = 8 << 20
)

// SearXNG implements Searcher and ImageSearcher against a SearXNG instance's JSON search endpoint.
type SearXNG struct {
	cfg    config.SearXNGConfig
	client *http.Client
}

var (
	_ Searcher      = (*SearXNG)(nil)
	_ ImageSearcher = (*SearXNG)(nil)
)

// NewSearXNG constructs a SearXNG provider.
func NewSearXNG(cfg config.SearXNGConfig, client *http.Client) *SearXNG {
	return &SearXNG{cfg: cfg, client: client}
}

func (s *SearXNG) Name() string { return searxngProviderName }

func (s *SearXNG) Configured() bool {
	if !s.cfg.Enabled {
		return false
	}
	parsed, err := url.Parse(s.baseURL())
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func (s *SearXNG) Status() ProviderStatus {
	return ProviderStatus{
		Name:       s.Name(),
		Enabled:    s.cfg.Enabled,
		Configured: s.Configured(),
		Supports:   []string{"search", "image_search"},
		BaseURL:    netutil.RedactURL(s.baseURL()),
	}
}

func (s *SearXNG) baseURL() string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.BaseURL), "/")
	if base == "" {
		return "http://127.0.0.1:8888"
	}
	return base
}

type searxngSearchResponse struct {
	Results []struct {
		URL           string   `json:"url"`
		Title         string   `json:"title"`
		Content       string   `json:"content"`
		PublishedDate string   `json:"publishedDate"`
		Engine        string   `json:"engine"`
		Engines       []string `json:"engines"`
		ImgSrc        string   `json:"img_src"`
		ThumbnailSrc  string   `json:"thumbnail_src"`
		Thumbnail     string   `json:"thumbnail"`
		Resolution    string   `json:"resolution"`
	} `json:"results"`
	UnresponsiveEngines []json.RawMessage `json:"unresponsive_engines"`
	Error               string            `json:"error"`
}

// Search queries the configured SearXNG instance and normalizes its JSON results.
func (s *SearXNG) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if !s.Configured() {
		return nil, errors.New("searxng is not configured (enable providers.searxng and set base_url)")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, NewRequestError(searxngProviderName, "query is required")
	}
	endpoint, err := s.searchURL(req)
	if err != nil {
		return nil, NewRequestError(searxngProviderName, "build search URL", err)
	}
	start := time.Now()
	raw, err := s.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	var parsed searxngSearchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIError(searxngProviderName, http.StatusBadGateway, 0, "decode search response: "+err.Error(), err)
	}
	if strings.TrimSpace(parsed.Error) != "" {
		return nil, NewAPIError(searxngProviderName, http.StatusBadGateway, 0, strings.TrimSpace(parsed.Error))
	}
	if len(parsed.Results) == 0 && len(parsed.UnresponsiveEngines) > 0 {
		return nil, NewAPIError(searxngProviderName, http.StatusServiceUnavailable, 0, summarizeUnresponsiveEngines(parsed.UnresponsiveEngines))
	}
	results := make([]SearchResult, 0, len(parsed.Results))
	for _, item := range parsed.Results {
		target := strings.TrimSpace(item.URL)
		if target == "" || !searxngDomainAllowed(target, req.AllowedDomains, req.BlockedDomains) {
			continue
		}
		snippet := strings.TrimSpace(item.Content)
		published := strings.TrimSpace(item.PublishedDate)
		sources := []string{searxngProviderName}
		if engine := strings.TrimSpace(item.Engine); engine != "" {
			sources = append(sources, engine)
		} else {
			for _, eng := range item.Engines {
				if eng = strings.TrimSpace(eng); eng != "" {
					sources = append(sources, eng)
				}
			}
		}
		results = append(results, SearchResult{
			Title:       strings.TrimSpace(item.Title),
			URL:         target,
			Snippet:     snippet,
			PublishedAt: published,
			Sources:     sources,
		})
		if req.Count > 0 && len(results) >= req.Count {
			break
		}
	}
	return &SearchResponse{
		Provider: searxngProviderName,
		Query:    query,
		Results:  results,
		Elapsed:  time.Since(start),
	}, nil
}

// SearchImages queries SearXNG's JSON endpoint under categories=images.
func (s *SearXNG) SearchImages(ctx context.Context, req ImageSearchRequest) (*ImageSearchResponse, error) {
	if !s.Configured() {
		return nil, errors.New("searxng is not configured (enable providers.searxng and set base_url)")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, NewRequestError(searxngProviderName, "image query is required")
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	endpoint, err := s.imageSearchURL(req)
	if err != nil {
		return nil, NewRequestError(searxngProviderName, "build image search URL", err)
	}
	start := time.Now()
	raw, err := s.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	var parsed searxngSearchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIError(searxngProviderName, http.StatusBadGateway, 0, "decode image search response: "+err.Error(), err)
	}
	if strings.TrimSpace(parsed.Error) != "" {
		return nil, NewAPIError(searxngProviderName, http.StatusBadGateway, 0, strings.TrimSpace(parsed.Error))
	}
	if len(parsed.Results) == 0 && len(parsed.UnresponsiveEngines) > 0 {
		return nil, NewAPIError(searxngProviderName, http.StatusServiceUnavailable, 0, summarizeUnresponsiveEngines(parsed.UnresponsiveEngines))
	}
	results := make([]ImageResult, 0, len(parsed.Results))
	seen := make(map[string]struct{}, len(parsed.Results))
	for _, item := range parsed.Results {
		imgURL := strings.TrimSpace(item.ImgSrc)
		if imgURL == "" {
			continue
		}
		if u, err := url.Parse(imgURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			continue
		}
		if _, dup := seen[imgURL]; dup {
			continue
		}
		seen[imgURL] = struct{}{}
		thumb := strings.TrimSpace(item.ThumbnailSrc)
		if thumb == "" {
			thumb = strings.TrimSpace(item.Thumbnail)
		}
		w, h := parseImageResolution(item.Resolution)
		results = append(results, ImageResult{
			Title:        strings.TrimSpace(item.Title),
			ImageURL:     imgURL,
			ThumbnailURL: thumb,
			SourceURL:    strings.TrimSpace(item.URL),
			Width:        w,
			Height:       h,
		})
		if len(results) >= count {
			break
		}
	}
	elapsed := time.Since(start)
	return &ImageSearchResponse{
		Provider:  searxngProviderName,
		Query:     query,
		Results:   results,
		Elapsed:   elapsed,
		ElapsedMs: elapsed.Milliseconds(),
	}, nil
}

func (s *SearXNG) imageSearchURL(req ImageSearchRequest) (string, error) {
	parsed, err := s.searchEndpointURL()
	if err != nil {
		return "", err
	}
	values := parsed.Query()
	values.Set("q", strings.TrimSpace(req.Query))
	values.Set("format", "json")
	values.Set("pageno", "1")
	values.Set("categories", "images")

	lang := strings.TrimSpace(req.Region)
	if lang == "" {
		lang = strings.TrimSpace(s.cfg.Language)
	}
	if lang != "" {
		values.Set("language", lang)
	}
	switch strings.ToLower(strings.TrimSpace(req.SafeSearch)) {
	case "off":
		values.Set("safesearch", "0")
	case "moderate":
		values.Set("safesearch", "1")
	case "strict":
		values.Set("safesearch", "2")
	default:
		if s.cfg.SafeSearch >= 0 && s.cfg.SafeSearch <= 2 {
			values.Set("safesearch", strconv.Itoa(s.cfg.SafeSearch))
		}
	}
	parsed.RawQuery = values.Encode()
	return parsed.String(), nil
}

func parseImageResolution(raw string) (int, int) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, 0
	}
	s = strings.ReplaceAll(s, "×", "x")
	s = strings.ReplaceAll(s, "*", "x")
	parts := strings.Split(s, "x")
	if len(parts) != 2 {
		return 0, 0
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

func summarizeUnresponsiveEngines(rawList []json.RawMessage) string {
	var parts []string
	for _, item := range rawList {
		var pair []any
		if json.Unmarshal(item, &pair) == nil && len(pair) > 0 {
			name := strings.TrimSpace(strings.Trim(string(mustJSONString(pair[0])), `"`))
			if len(pair) > 1 {
				reason := strings.TrimSpace(strings.Trim(string(mustJSONString(pair[1])), `"`))
				if name != "" && reason != "" {
					parts = append(parts, name+": "+reason)
					continue
				}
			}
			if name != "" {
				parts = append(parts, name)
			}
		}
	}
	if len(parts) == 0 {
		return "all SearXNG upstream engines were unresponsive"
	}
	return "SearXNG upstream engines failed (" + strings.Join(parts, "; ") + ")"
}

func mustJSONString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func (s *SearXNG) searchURL(req SearchRequest) (string, error) {
	parsed, err := s.searchEndpointURL()
	if err != nil {
		return "", err
	}
	q := strings.TrimSpace(req.Query)
	allowed := cleanSearchValues(req.AllowedDomains)
	blocked := cleanSearchValues(req.BlockedDomains)
	if len(allowed) == 1 {
		q += " site:" + allowed[0]
	} else if len(allowed) > 1 {
		sites := make([]string, 0, len(allowed))
		for _, d := range allowed {
			sites = append(sites, "site:"+d)
		}
		q += " (" + strings.Join(sites, " OR ") + ")"
	}
	for _, d := range blocked {
		q += " -site:" + d
	}

	values := parsed.Query()
	values.Set("q", q)
	values.Set("format", "json")
	values.Set("pageno", "1")
	if s.cfg.Categories != "" {
		values.Set("categories", strings.TrimSpace(s.cfg.Categories))
	}
	if len(s.cfg.Engines) > 0 {
		values.Set("engines", strings.Join(cleanSearchValues(s.cfg.Engines), ","))
	}
	if strings.TrimSpace(s.cfg.Language) != "" {
		values.Set("language", strings.TrimSpace(s.cfg.Language))
	}
	if s.cfg.SafeSearch >= 0 && s.cfg.SafeSearch <= 2 {
		values.Set("safesearch", strconv.Itoa(s.cfg.SafeSearch))
	}
	if timeRange := normalizeTavilyTimeRange(req.TimeRange, req.RecencyDays); timeRange != "" {
		values.Set("time_range", timeRange)
	}
	parsed.RawQuery = values.Encode()
	return parsed.String(), nil
}

func (s *SearXNG) searchEndpointURL() (*url.URL, error) {
	parsed, err := url.Parse(s.baseURL())
	if err != nil {
		return nil, err
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/search"
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed, nil
}

func (s *SearXNG) doGet(ctx context.Context, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, NewRequestError(searxngProviderName, "create request", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(searxngProviderName, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, searxngMaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(searxngProviderName, err)
	}
	if len(raw) > searxngMaxResponseBytes {
		return nil, NewAPIError(searxngProviderName, http.StatusBadGateway, 0, "response exceeds maximum size")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractErrorMessage(raw, resp.Status)
		if resp.StatusCode == http.StatusForbidden {
			msg += " (check that SearXNG settings.yml search.formats includes json)"
		}
		return nil, NewAPIError(
			searxngProviderName,
			resp.StatusCode,
			keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
			msg,
		)
	}
	return raw, nil
}

func searxngDomainAllowed(rawURL string, allowed, blocked []string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return false
	}
	host := normalizeSearchHost(parsed.Hostname())
	for _, domain := range cleanSearchValues(blocked) {
		if searxngHostMatches(host, domain) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, domain := range cleanSearchValues(allowed) {
		if searxngHostMatches(host, domain) {
			return true
		}
	}
	return false
}

func searxngHostMatches(host, domain string) bool {
	domain = normalizeSearchHost(strings.TrimPrefix(domain, "*."))
	return domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

func normalizeSearchHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	return strings.TrimPrefix(host, "www.")
}
