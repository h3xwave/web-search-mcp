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
)

const (
    searxngProviderName = "searxng"
    searxngMaxResponseBytes = 8 << 20
)

// SearXNG implements Searcher against a SearXNG instance's JSON search endpoint.
type SearXNG struct {
    cfg config.SearXNGConfig
    client *http.Client
}

var _ Searcher = (*SearXNG)(nil)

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
    return err == nil && parsed.Scheme != "" && parsed.Host != ""
}

func (s *SearXNG) Status() ProviderStatus {
    return ProviderStatus{
        Name: s.Name(),
        Enabled: s.cfg.Enabled,
        Configured: s.Configured(),
        Supports: []string{"search"},
        BaseURL: s.baseURL(),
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
        URL           string `json:"url"`
        Title         string `json:"title"`
        Content       string `json:"content"`
        PublishedDate string `json:"publishedDate"`
        Engine        string `json:"engine"`
    } `json:"results"`
    Error string `json:"error"`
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
        }
        results = append(results, SearchResult{
            Title: strings.TrimSpace(item.Title),
            URL: target,
            Snippet: snippet,
            PublishedAt: published,
            Sources: sources,
        })
        if req.Count > 0 && len(results) >= req.Count {
            break
        }
    }
    return &SearchResponse{
        Provider: searxngProviderName,
        Query: query,
        Results: results,
        Elapsed: time.Since(start),
    }, nil
}

func (s *SearXNG) searchURL(req SearchRequest) (string, error) {
    parsed, err := url.Parse(s.baseURL() + "/search")
    if err != nil {
        return "", err
    }
    values := parsed.Query()
    values.Set("q", strings.TrimSpace(req.Query))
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
    timeRange := strings.ToLower(strings.TrimSpace(req.TimeRange))
    if timeRange == "" {
        timeRange = searxngTimeRange(searchRecencyDays(req))
    }
    switch timeRange {
    case "day", "week", "month", "year":
        values.Set("time_range", timeRange)
    }
    parsed.RawQuery = values.Encode()
    return parsed.String(), nil
}

func searxngTimeRange(days int) string {
    switch {
    case days <= 0:
        return ""
    case days <= 1:
        return "day"
    case days <= 7:
        return "week"
    case days <= 31:
        return "month"
    default:
        return "year"
    }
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
        return nil, NewAPIError(searxngProviderName, resp.StatusCode, 0, extractErrorMessage(raw, resp.Status))
    }
    return raw, nil
}

func searxngDomainAllowed(rawURL string, allowed, blocked []string) bool {
    parsed, err := url.Parse(rawURL)
    if err != nil || parsed.Hostname() == "" {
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
