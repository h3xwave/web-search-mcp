package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Config holds the full runtime configuration for web-search-mcp.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Network   NetworkConfig   `yaml:"network"`
	Routing   RoutingConfig   `yaml:"routing"`
	Fetch     FetchConfig     `yaml:"fetch"`
	Providers ProvidersConfig `yaml:"providers"`
}

type ServerConfig struct {
	Transport       string        `yaml:"transport"`
	Addr            string        `yaml:"addr"`
	Path            string        `yaml:"path"`
	BearerToken     string        `yaml:"bearer_token"`
	RequestTimeout  time.Duration `yaml:"request_timeout"`
	ProviderTimeout time.Duration `yaml:"provider_timeout"`
	StateFile       string        `yaml:"state_file"`
}

type NetworkConfig struct {
	Proxy string `yaml:"proxy"`
}

type RoutingConfig struct {
	SearchOrder         []string             `yaml:"search_order"`
	ImageSearchOrder    []string             `yaml:"image_search_order"`
	FetchOrder          []string             `yaml:"fetch_order"`
	ChineseWeights      map[string]int       `yaml:"chinese_weights"`
	Policy              string               `yaml:"policy"`
	SearchStrategy      string               `yaml:"search_strategy"`
	AdaptiveHedge       bool                 `yaml:"adaptive_hedge"`
	HedgeDelay          time.Duration        `yaml:"hedge_delay"`
	FusionGrace         time.Duration        `yaml:"fusion_grace"`
	SearchCacheTTL      time.Duration        `yaml:"search_cache_ttl"`
	CacheMaxBytes       int64                `yaml:"cache_max_bytes"`
	QueryHints          bool                 `yaml:"query_hints"`
	DefaultSearchCount  int                  `yaml:"default_search_count"`
	SearchMaxTotalChars int                  `yaml:"search_max_total_chars"`
	DecisionRouter      DecisionRouterConfig `yaml:"decision_router"`
}

// DecisionRouterConfig configures an optional external decision model (System One
// /v1/systemone or OpenAI-compatible /v1/chat/completions) that classifies queries
// across healthy search providers and silently falls back to local rules on timeout/error.
type DecisionRouterFallbackConfig struct {
	Protocol string        `yaml:"protocol"` // openai (default) | systemone | gemini
	BaseURL  string        `yaml:"base_url"` // e.g. http://127.0.0.1:3000, https://generativelanguage.googleapis.com, or https://api.siliconflow.com/v1
	APIKey   string        `yaml:"api_key"`  // optional API key / Bearer token (never logged/exported)
	Model    string        `yaml:"model"`    // e.g. gemini-decision-1 or Qwen/Qwen2.5-7B-Instruct
	Timeout  time.Duration `yaml:"timeout"`  // defaults to primary decision_router.timeout
}

// Configured reports whether a fallback decision endpoint has been configured.
func (f DecisionRouterFallbackConfig) Configured() bool {
	return strings.TrimSpace(f.BaseURL) != "" || strings.TrimSpace(f.Model) != ""
}

type DecisionRouterConfig struct {
	Enabled                 bool                         `yaml:"enabled"`
	Protocol                string                       `yaml:"protocol"`                  // systemone (default) | gemini | openai
	BaseURL                 string                       `yaml:"base_url"`                  // e.g. http://127.0.0.1:3000 or https://generativelanguage.googleapis.com
	APIKey                  string                       `yaml:"api_key"`                   // optional API key / Bearer token (never logged/exported)
	Model                   string                       `yaml:"model"`                     // e.g. drex-latest or gemini-decision-1
	Timeout                 time.Duration                `yaml:"timeout"`                   // hard ceiling before silent fallback to rules
	CacheTTL                time.Duration                `yaml:"cache_ttl"`                 // decision cache TTL (0 disables decision cache)
	MinConfidence           float64                      `yaml:"min_confidence"`            // minimum confidence to override rule ranking (0..1)
	AllowStrategy           bool                         `yaml:"allow_strategy"`            // allow upgrading single -> fused/hedged when strategy unset/auto
	PrimaryFailureThreshold int                          `yaml:"primary_failure_threshold"` // consecutive primary failures before entering cooldown (default 3)
	PrimaryCooldown         time.Duration                `yaml:"primary_cooldown"`          // cooldown duration to route directly to fallback (default 5m)
	Fallback                DecisionRouterFallbackConfig `yaml:"fallback"`                  // optional cross-protocol backup decision model
}

type FetchConfig struct {
	DefaultMaxChars  int           `yaml:"default_max_chars"`
	MaxCharsLimit    int           `yaml:"max_chars_limit"`
	CacheTTL         time.Duration `yaml:"cache_ttl"`
	CacheMaxEntries  int           `yaml:"cache_max_entries"`
	AllowPrivateURLs bool          `yaml:"allow_private_urls"`
	LocalUserAgent   string        `yaml:"local_user_agent"`
	Specialists      *bool         `yaml:"specialists"`
	GitHubToken      string        `yaml:"github_token"`
}

// SpecialistsEnabled reports whether built-in keyless specialist fetchers
// (GitHub issues/PRs/releases, StackExchange, arXiv, Wikipedia) are enabled.
func (f FetchConfig) SpecialistsEnabled() bool {
	return f.Specialists == nil || *f.Specialists
}

type ProvidersConfig struct {
	QuotaRefreshInterval time.Duration   `yaml:"quota_refresh_interval"`
	CooldownMax          time.Duration   `yaml:"cooldown_max"`
	Keenable             KeenableConfig  `yaml:"keenable"`
	Tavily               TavilyConfig    `yaml:"tavily"`
	Zhihu                ZhihuConfig     `yaml:"zhihu"`
	Exa                  ExaConfig       `yaml:"exa"`
	You                  YouConfig       `yaml:"you"`
	Duck                 DuckConfig      `yaml:"duck"`
	Jina                 JinaConfig      `yaml:"jina"`
	Firecrawl            FirecrawlConfig `yaml:"firecrawl"`
	SearXNG              SearXNGConfig   `yaml:"searxng"`
	Yuanbao              YuanbaoConfig   `yaml:"yuanbao"`
	Doubao               DoubaoConfig    `yaml:"doubao"`
	Grok                 GrokConfig      `yaml:"grok"`
}

// GrokConfig configures an opt-in Grok / X(Twitter) search provider supporting
// xAI's native /v1/responses API (web_search + x_search) and OpenAI-compatible
// /v1/chat/completions gateways. Disabled by default and excluded from the default
// search_order so regular searches remain fast and retrieval-first.
type GrokConfig struct {
	Enabled      bool     `yaml:"enabled"`
	Protocol     string   `yaml:"protocol"` // auto (default) | responses | chat
	APIKeys      []string `yaml:"api_keys"`
	KeyStrategy  string   `yaml:"key_strategy"`
	BaseURL      string   `yaml:"base_url"`        // e.g. https://api.x.ai or http://127.0.0.1:8000
	Model        string   `yaml:"model"`           // e.g. grok-4
	WebSearch    *bool    `yaml:"web_search"`      // default true
	XSearch      *bool    `yaml:"x_search"`        // default true (Responses API)
	AutoOnXQuery *bool    `yaml:"auto_on_x_query"` // default true: auto-select on explicit X/Twitter queries when enabled
}

func (g GrokConfig) WebSearchEnabled() bool    { return g.WebSearch == nil || *g.WebSearch }
func (g GrokConfig) XSearchEnabled() bool      { return g.XSearch == nil || *g.XSearch }
func (g GrokConfig) AutoOnXQueryEnabled() bool { return g.AutoOnXQuery == nil || *g.AutoOnXQuery }

type DoubaoConfig struct {
	Enabled      bool     `yaml:"enabled"`
	APIKeys      []string `yaml:"api_keys"`
	KeyStrategy  string   `yaml:"key_strategy"`
	BaseURL      string   `yaml:"base_url"`
	MonthlyLimit int64    `yaml:"monthly_limit"`
}

type YuanbaoConfig struct {
	Enabled      bool     `yaml:"enabled"`
	APIKeys      []string `yaml:"api_keys"`
	KeyStrategy  string   `yaml:"key_strategy"`
	BaseURL      string   `yaml:"base_url"`
	VersionID    string   `yaml:"version_id"`
	Switch       string   `yaml:"switch"`
	MonthlyLimit int64    `yaml:"monthly_limit"`
}

type SearXNGConfig struct {
	Enabled    bool     `yaml:"enabled"`
	BaseURL    string   `yaml:"base_url"`
	Categories string   `yaml:"categories"`
	Engines    []string `yaml:"engines"`
	Language   string   `yaml:"language"`
	SafeSearch int      `yaml:"safesearch"`
}

type KeenableConfig struct {
	Enabled     bool     `yaml:"enabled"`
	APIKeys     []string `yaml:"api_keys"`
	KeyStrategy string   `yaml:"key_strategy"`
	BaseURL     string   `yaml:"base_url"`
	AppTitle    string   `yaml:"app_title"`
	SearchMode  string   `yaml:"search_mode"`
	AllowPublic bool     `yaml:"allow_public"`
}

type TavilyConfig struct {
	Enabled      bool     `yaml:"enabled"`
	APIKeys      []string `yaml:"api_keys"`
	KeyStrategy  string   `yaml:"key_strategy"`
	BaseURL      string   `yaml:"base_url"`
	SearchDepth  string   `yaml:"search_depth"`
	ExtractDepth string   `yaml:"extract_depth"`
}

// ZhihuConfig configures the Zhihu open platform providers ("zhihu" site search and
// "zhihu_global" web-wide search). Access Secret values are sent as Bearer tokens.
type ZhihuConfig struct {
	Enabled       bool     `yaml:"enabled"`
	AccessSecret  string   `yaml:"access_secret"`
	AccessSecrets []string `yaml:"access_secrets"`
	APIKeys       []string `yaml:"api_keys"` // alias for access_secrets, kept for consistency with other providers
	KeyStrategy   string   `yaml:"key_strategy"`
	BaseURL       string   `yaml:"base_url"`
	SearchDB      string   `yaml:"search_db"`
}

// Secrets returns all configured Access Secrets in a stable, deduplicated order.
func (c ZhihuConfig) Secrets() []string {
	secrets := make([]string, 0, len(c.AccessSecrets)+len(c.APIKeys)+1)
	secrets = append(secrets, c.AccessSecrets...)
	secrets = append(secrets, c.APIKeys...)
	if s := strings.TrimSpace(c.AccessSecret); s != "" {
		secrets = append(secrets, s)
	}
	return dedupeKeys(secrets)
}

type ExaConfig struct {
	Enabled     bool     `yaml:"enabled"`
	APIKeys     []string `yaml:"api_keys"`
	KeyStrategy string   `yaml:"key_strategy"`
	BaseURL     string   `yaml:"base_url"`
	SearchType  string   `yaml:"search_type"`
}

type YouConfig struct {
	Enabled     bool     `yaml:"enabled"`
	APIKeys     []string `yaml:"api_keys"`
	KeyStrategy string   `yaml:"key_strategy"`
	BaseURL     string   `yaml:"base_url"`
	Country     string   `yaml:"country"`
	Language    string   `yaml:"language"`
	SafeSearch  string   `yaml:"safe_search"`
}

type FirecrawlConfig struct {
	Enabled     bool     `yaml:"enabled"`
	APIKeys     []string `yaml:"api_keys"`
	KeyStrategy string   `yaml:"key_strategy"`
	BaseURL     string   `yaml:"base_url"`
}

type DuckConfig struct {
	Enabled    bool   `yaml:"enabled"`
	BaseURL    string `yaml:"base_url"`
	Region     string `yaml:"region"`
	SafeSearch string `yaml:"safe_search"`
	UserAgent  string `yaml:"user_agent"`
}

type JinaConfig struct {
	Enabled       bool     `yaml:"enabled"`
	APIKey        string   `yaml:"api_key"`  // single key shorthand (legacy / backward-compatible)
	APIKeys       []string `yaml:"api_keys"` // multi-key pool
	KeyStrategy   string   `yaml:"key_strategy"`
	SearchBaseURL string   `yaml:"search_base_url"`
	ReaderBaseURL string   `yaml:"reader_base_url"`
}

// Keys returns the deduplicated list of configured Jina API keys, combining
// api_keys with the legacy singular api_key field.
func (c JinaConfig) Keys() []string {
	keys := make([]string, 0, len(c.APIKeys)+1)
	keys = append(keys, c.APIKeys...)
	if k := strings.TrimSpace(c.APIKey); k != "" {
		keys = append(keys, k)
	}
	return dedupeKeys(keys)
}

const defaultDuckUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/140.0.0.0 Safari/537.36"

// Default returns a Config populated with safe, production-ready defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Transport:       "stdio",
			Addr:            "127.0.0.1:3430",
			Path:            "/mcp",
			RequestTimeout:  45 * time.Second,
			ProviderTimeout: 15 * time.Second,
			StateFile:       "off",
		},
		Network: NetworkConfig{
			Proxy: "auto",
		},
		Routing: RoutingConfig{
			SearchOrder:         []string{"keenable", "tavily", "doubao", "firecrawl", "zhihu_global", "yuanbao", "jina", "exa", "you", "searxng", "duck"},
			FetchOrder:          []string{"keenable", "tavily", "firecrawl", "jina", "local"},
			Policy:              "adaptive",
			SearchStrategy:      "single",
			AdaptiveHedge:       true,
			HedgeDelay:          1200 * time.Millisecond,
			FusionGrace:         2500 * time.Millisecond,
			SearchCacheTTL:      2 * time.Minute,
			CacheMaxBytes:       32 << 20,
			QueryHints:          true,
			DefaultSearchCount:  6,
			SearchMaxTotalChars: 32000,
			DecisionRouter: DecisionRouterConfig{
				Enabled:                 false,
				Protocol:                "systemone",
				Timeout:                 1500 * time.Millisecond,
				CacheTTL:                10 * time.Minute,
				MinConfidence:           0.55,
				AllowStrategy:           true,
				PrimaryFailureThreshold: 3,
				PrimaryCooldown:         5 * time.Minute,
				Fallback: DecisionRouterFallbackConfig{
					Protocol: "openai",
				},
			},
		},
		Fetch: FetchConfig{
			DefaultMaxChars:  15000,
			MaxCharsLimit:    100000,
			CacheTTL:         10 * time.Minute,
			CacheMaxEntries:  128,
			AllowPrivateURLs: false,
			LocalUserAgent:   "web-search-mcp/0.2 (+https://github.com/h3xwave/web-search-mcp)",
		},
		Providers: ProvidersConfig{
			QuotaRefreshInterval: 15 * time.Minute,
			CooldownMax:          60 * time.Minute,
			Keenable: KeenableConfig{
				Enabled:     true,
				KeyStrategy: "smart",
				BaseURL:     "https://api.keenable.ai",
				AppTitle:    "web-search-mcp",
				SearchMode:  "pro",
				AllowPublic: false,
			},
			Tavily: TavilyConfig{
				Enabled:      true,
				KeyStrategy:  "smart",
				BaseURL:      "https://api.tavily.com",
				SearchDepth:  "auto",
				ExtractDepth: "basic",
			},
			Zhihu: ZhihuConfig{
				Enabled:     true,
				KeyStrategy: "smart",
				BaseURL:     "https://developer.zhihu.com",
				SearchDB:    "all",
			},
			Exa:       ExaConfig{Enabled: true, KeyStrategy: "smart", BaseURL: "https://api.exa.ai", SearchType: "auto"},
			You:       YouConfig{Enabled: true, KeyStrategy: "smart", BaseURL: "https://ydc-index.io", SafeSearch: "moderate"},
			Duck:      DuckConfig{Enabled: true, BaseURL: "https://html.duckduckgo.com/html/", SafeSearch: "moderate", UserAgent: defaultDuckUserAgent},
			Jina:      JinaConfig{Enabled: true, KeyStrategy: "smart", SearchBaseURL: "https://s.jina.ai", ReaderBaseURL: "https://r.jina.ai"},
			Firecrawl: FirecrawlConfig{Enabled: true, KeyStrategy: "smart", BaseURL: "https://api.firecrawl.dev/v2"},
			SearXNG:   SearXNGConfig{Enabled: false, BaseURL: "http://127.0.0.1:8888", SafeSearch: 1},
			Yuanbao:   YuanbaoConfig{Enabled: true, KeyStrategy: "smart", BaseURL: "https://api.wsa.cloud.tencent.com", Switch: "open_summary"},
			Doubao:    DoubaoConfig{Enabled: true, KeyStrategy: "smart", BaseURL: "https://open.feedcoopapi.com/search_api/web_search"},
			Grok:      GrokConfig{Enabled: false, Protocol: "auto", KeyStrategy: "smart", BaseURL: "https://api.x.ai", Model: "grok-4"},
		},
	}
}

// Load reads YAML config (if path is given or default file exists), merges
// environment variable overrides, normalizes values, and validates settings.
func Load(path string) (*Config, error) {
	cfg := Default()

	resolved := strings.TrimSpace(path)
	if resolved == "" {
		resolved = strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_CONFIG"))
	}
	var configDir string
	if resolved != "" {
		raw, err := os.ReadFile(resolved)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", resolved, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", resolved, err)
		}
		configDir = filepath.Dir(resolved)
	} else if _, err := os.Stat("config.yaml"); err == nil {
		raw, err := os.ReadFile("config.yaml")
		if err != nil {
			return nil, fmt.Errorf("read config.yaml: %w", err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config.yaml: %w", err)
		}
		configDir = "."
	}

	applyEnvOverrides(cfg)
	normalize(cfg, configDir)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnvOverrides(cfg *Config) {
	if v := firstEnv("DOUBAO_API_KEYS", "DOUBAO_API_KEY"); v != "" {
		cfg.Providers.Doubao.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("DOUBAO_BASE_URL")); v != "" {
		cfg.Providers.Doubao.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("DOUBAO_KEY_STRATEGY")); v != "" {
		cfg.Providers.Doubao.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("DOUBAO_MONTHLY_LIMIT")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			cfg.Providers.Doubao.MonthlyLimit = n
		}
	}
	if v := firstEnv("YUANBAO_API_KEYS", "YUANBAO_API_KEY"); v != "" {
		cfg.Providers.Yuanbao.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("YUANBAO_BASE_URL")); v != "" {
		cfg.Providers.Yuanbao.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("YUANBAO_KEY_STRATEGY")); v != "" {
		cfg.Providers.Yuanbao.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("YUANBAO_VERSION_ID")); v != "" {
		cfg.Providers.Yuanbao.VersionID = v
	}
	if v := strings.TrimSpace(os.Getenv("YUANBAO_SWITCH")); v != "" {
		cfg.Providers.Yuanbao.Switch = v
	}
	if v := strings.TrimSpace(os.Getenv("YUANBAO_MONTHLY_LIMIT")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			cfg.Providers.Yuanbao.MonthlyLimit = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_ENABLED")); v != "" {
		cfg.Providers.SearXNG.Enabled = parseBoolEnv(v)
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_BASE_URL")); v != "" {
		cfg.Providers.SearXNG.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_CATEGORIES")); v != "" {
		cfg.Providers.SearXNG.Categories = v
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_ENGINES")); v != "" {
		cfg.Providers.SearXNG.Engines = dedupeKeys(strings.Split(v, ","))
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_LANGUAGE")); v != "" {
		cfg.Providers.SearXNG.Language = v
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_SAFESEARCH")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Providers.SearXNG.SafeSearch = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("GROK_ENABLED")); v != "" {
		cfg.Providers.Grok.Enabled = parseBoolEnv(v)
	}
	if v := firstEnv("GROK_API_KEYS", "GROK_API_KEY"); v != "" {
		cfg.Providers.Grok.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("GROK_BASE_URL")); v != "" {
		cfg.Providers.Grok.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("GROK_MODEL")); v != "" {
		cfg.Providers.Grok.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("GROK_PROTOCOL")); v != "" {
		cfg.Providers.Grok.Protocol = v
	}
	if v := strings.TrimSpace(os.Getenv("GROK_KEY_STRATEGY")); v != "" {
		cfg.Providers.Grok.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("GROK_AUTO_ON_X_QUERY")); v != "" {
		b := parseBoolEnv(v)
		cfg.Providers.Grok.AutoOnXQuery = &b
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_FETCH_SPECIALISTS")); v != "" {
		b := parseBoolEnv(v)
		cfg.Fetch.Specialists = &b
	}
	if v := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); v != "" {
		cfg.Fetch.GitHubToken = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_SEARCH_MAX_TOTAL_CHARS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Routing.SearchMaxTotalChars = n
		}
	}
	if v := firstEnv("FIRECRAWL_API_KEYS", "FIRECRAWL_API_KEY"); v != "" {
		cfg.Providers.Firecrawl.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("FIRECRAWL_BASE_URL")); v != "" {
		cfg.Providers.Firecrawl.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("FIRECRAWL_KEY_STRATEGY")); v != "" {
		cfg.Providers.Firecrawl.KeyStrategy = v
	}

	if v := firstEnv("KEENABLE_API_KEYS", "KEENABLE_API_KEY"); v != "" {
		cfg.Providers.Keenable.APIKeys = SplitKeys(v)
	}
	if v := firstEnv("TAVILY_API_KEYS", "TAVILY_API_KEY"); v != "" {
		cfg.Providers.Tavily.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("KEENABLE_BASE_URL")); v != "" {
		cfg.Providers.Keenable.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("TAVILY_BASE_URL")); v != "" {
		cfg.Providers.Tavily.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("KEENABLE_KEY_STRATEGY")); v != "" {
		cfg.Providers.Keenable.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("TAVILY_KEY_STRATEGY")); v != "" {
		cfg.Providers.Tavily.KeyStrategy = v
	}
	if v := firstEnv("ZHIHU_ACCESS_SECRETS", "ZHIHU_ACCESS_SECRET", "ZHIHU_API_KEYS", "ZHIHU_API_KEY"); v != "" {
		cfg.Providers.Zhihu.AccessSecrets = SplitKeys(v)
		cfg.Providers.Zhihu.AccessSecret = ""
		cfg.Providers.Zhihu.APIKeys = nil
	}
	if v := strings.TrimSpace(os.Getenv("ZHIHU_BASE_URL")); v != "" {
		cfg.Providers.Zhihu.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("ZHIHU_KEY_STRATEGY")); v != "" {
		cfg.Providers.Zhihu.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("ZHIHU_SEARCH_DB")); v != "" {
		cfg.Providers.Zhihu.SearchDB = v
	}
	if v := strings.TrimSpace(os.Getenv("EXA_BASE_URL")); v != "" {
		cfg.Providers.Exa.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("EXA_KEY_STRATEGY")); v != "" {
		cfg.Providers.Exa.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("EXA_SEARCH_TYPE")); v != "" {
		cfg.Providers.Exa.SearchType = v
	}
	if v := firstEnv("EXA_API_KEYS", "EXA_API_KEY"); v != "" {
		cfg.Providers.Exa.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("YOU_BASE_URL")); v != "" {
		cfg.Providers.You.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("YOU_KEY_STRATEGY")); v != "" {
		cfg.Providers.You.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("YOU_COUNTRY")); v != "" {
		cfg.Providers.You.Country = v
	}
	if v := strings.TrimSpace(os.Getenv("YOU_LANGUAGE")); v != "" {
		cfg.Providers.You.Language = v
	}
	if v := strings.TrimSpace(os.Getenv("YOU_SAFE_SEARCH")); v != "" {
		cfg.Providers.You.SafeSearch = v
	}
	if v := firstEnv("YOU_API_KEYS", "YOU_API_KEY", "YDC_API_KEYS", "YDC_API_KEY"); v != "" {
		cfg.Providers.You.APIKeys = SplitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("DUCK_BASE_URL")); v != "" {
		cfg.Providers.Duck.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("DUCK_REGION")); v != "" {
		cfg.Providers.Duck.Region = v
	}
	if v := strings.TrimSpace(os.Getenv("DUCK_SAFE_SEARCH")); v != "" {
		cfg.Providers.Duck.SafeSearch = v
	}
	if v := strings.TrimSpace(os.Getenv("DUCK_USER_AGENT")); v != "" {
		cfg.Providers.Duck.UserAgent = v
	}
	if v := firstEnv("JINA_API_KEYS", "JINA_API_KEY"); v != "" {
		cfg.Providers.Jina.APIKeys = SplitKeys(v)
		cfg.Providers.Jina.APIKey = ""
	}
	if v := strings.TrimSpace(os.Getenv("JINA_KEY_STRATEGY")); v != "" {
		cfg.Providers.Jina.KeyStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("JINA_SEARCH_BASE_URL")); v != "" {
		cfg.Providers.Jina.SearchBaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("JINA_READER_BASE_URL")); v != "" {
		cfg.Providers.Jina.ReaderBaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("KEENABLE_ALLOW_PUBLIC")); v != "" {
		cfg.Providers.Keenable.AllowPublic = parseBoolEnv(v)
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_PROXY")); v != "" {
		cfg.Network.Proxy = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_TRANSPORT")); v != "" {
		cfg.Server.Transport = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_ADDR")); v != "" {
		cfg.Server.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_PATH")); v != "" {
		cfg.Server.Path = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_BEARER_TOKEN")); v != "" {
		cfg.Server.BearerToken = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_STATE_FILE")); v != "" {
		cfg.Server.StateFile = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_SEARCH_ORDER")); v != "" {
		cfg.Routing.SearchOrder = SplitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_IMAGE_SEARCH_ORDER")); v != "" {
		cfg.Routing.ImageSearchOrder = SplitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_FETCH_ORDER")); v != "" {
		cfg.Routing.FetchOrder = SplitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_POLICY")); v != "" {
		cfg.Routing.Policy = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_SEARCH_STRATEGY")); v != "" {
		cfg.Routing.SearchStrategy = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_ENABLED")); v != "" {
		cfg.Routing.DecisionRouter.Enabled = parseBoolEnv(v)
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_PROTOCOL")); v != "" {
		cfg.Routing.DecisionRouter.Protocol = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_BASE_URL")); v != "" {
		cfg.Routing.DecisionRouter.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_API_KEY")); v != "" {
		cfg.Routing.DecisionRouter.APIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_MODEL")); v != "" {
		cfg.Routing.DecisionRouter.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Routing.DecisionRouter.Timeout = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_FALLBACK_PROTOCOL")); v != "" {
		cfg.Routing.DecisionRouter.Fallback.Protocol = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_FALLBACK_BASE_URL")); v != "" {
		cfg.Routing.DecisionRouter.Fallback.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_FALLBACK_API_KEY")); v != "" {
		cfg.Routing.DecisionRouter.Fallback.APIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_FALLBACK_MODEL")); v != "" {
		cfg.Routing.DecisionRouter.Fallback.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("WEB_SEARCH_MCP_DECISION_FALLBACK_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Routing.DecisionRouter.Fallback.Timeout = d
		}
	}
}

func normalize(cfg *Config, configDir string) {
	cfg.Providers.Doubao.APIKeys = dedupeKeys(cfg.Providers.Doubao.APIKeys)
	cfg.Providers.Doubao.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Doubao.BaseURL), "/")
	if cfg.Providers.Doubao.BaseURL == "" {
		cfg.Providers.Doubao.BaseURL = "https://open.feedcoopapi.com/search_api/web_search"
	}
	cfg.Providers.Doubao.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Doubao.KeyStrategy)
	cfg.Providers.Yuanbao.APIKeys = dedupeKeys(cfg.Providers.Yuanbao.APIKeys)
	cfg.Providers.Yuanbao.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Yuanbao.BaseURL), "/")
	if cfg.Providers.Yuanbao.BaseURL == "" {
		cfg.Providers.Yuanbao.BaseURL = "https://api.wsa.cloud.tencent.com"
	}
	cfg.Providers.Yuanbao.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Yuanbao.KeyStrategy)
	cfg.Providers.Yuanbao.VersionID = strings.ToLower(strings.TrimSpace(cfg.Providers.Yuanbao.VersionID))
	cfg.Providers.Yuanbao.Switch = strings.ToLower(strings.TrimSpace(cfg.Providers.Yuanbao.Switch))
	if cfg.Providers.Yuanbao.Switch == "" {
		cfg.Providers.Yuanbao.Switch = "open_summary"
	}
	cfg.Providers.SearXNG.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.SearXNG.BaseURL), "/")
	if cfg.Providers.SearXNG.BaseURL == "" {
		cfg.Providers.SearXNG.BaseURL = "http://127.0.0.1:8888"
	}
	cfg.Providers.SearXNG.Categories = strings.TrimSpace(cfg.Providers.SearXNG.Categories)
	cfg.Providers.SearXNG.Language = strings.TrimSpace(cfg.Providers.SearXNG.Language)
	cfg.Providers.SearXNG.Engines = dedupeKeys(cfg.Providers.SearXNG.Engines)
	if cfg.Providers.SearXNG.SafeSearch < 0 || cfg.Providers.SearXNG.SafeSearch > 2 {
		cfg.Providers.SearXNG.SafeSearch = 1
	}
	cfg.Providers.Grok.APIKeys = dedupeKeys(cfg.Providers.Grok.APIKeys)
	cfg.Providers.Grok.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Grok.KeyStrategy)
	cfg.Providers.Grok.Protocol = strings.ToLower(strings.TrimSpace(cfg.Providers.Grok.Protocol))
	if cfg.Providers.Grok.Protocol == "" {
		cfg.Providers.Grok.Protocol = "auto"
	}
	cfg.Providers.Grok.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Grok.BaseURL), "/")
	if cfg.Providers.Grok.BaseURL == "" {
		cfg.Providers.Grok.BaseURL = "https://api.x.ai"
	}
	cfg.Providers.Grok.Model = strings.TrimSpace(cfg.Providers.Grok.Model)
	if cfg.Providers.Grok.Model == "" {
		cfg.Providers.Grok.Model = "grok-4"
	}
	cfg.Fetch.GitHubToken = strings.TrimSpace(cfg.Fetch.GitHubToken)

	cfg.Server.Transport = strings.ToLower(strings.TrimSpace(cfg.Server.Transport))
	if cfg.Server.Transport == "" {
		cfg.Server.Transport = "stdio"
	}
	cfg.Server.Path = strings.TrimSpace(cfg.Server.Path)
	if cfg.Server.Path == "" {
		cfg.Server.Path = "/mcp"
	}
	if !strings.HasPrefix(cfg.Server.Path, "/") {
		cfg.Server.Path = "/" + cfg.Server.Path
	}
	if cfg.Server.RequestTimeout <= 0 {
		cfg.Server.RequestTimeout = 45 * time.Second
	}
	if cfg.Server.ProviderTimeout <= 0 {
		cfg.Server.ProviderTimeout = 15 * time.Second
	}
	sf := strings.TrimSpace(cfg.Server.StateFile)
	if strings.EqualFold(sf, "off") || strings.EqualFold(sf, "none") {
		cfg.Server.StateFile = ""
	} else if sf != "" && !filepath.IsAbs(sf) && configDir != "" && configDir != "." {
		cfg.Server.StateFile = filepath.Join(configDir, sf)
	} else {
		cfg.Server.StateFile = sf
	}

	if cfg.Network.Proxy == "" {
		cfg.Network.Proxy = "auto"
	}

	cfg.Routing.Policy = strings.ToLower(strings.TrimSpace(cfg.Routing.Policy))
	if len(cfg.Routing.ChineseWeights) > 0 {
		norm := make(map[string]int, len(cfg.Routing.ChineseWeights))
		for k, w := range cfg.Routing.ChineseWeights {
			name := strings.ToLower(strings.TrimSpace(k))
			if name == "" {
				continue
			}
			norm[name] = w
		}
		if len(norm) == 0 {
			cfg.Routing.ChineseWeights = nil
		} else {
			cfg.Routing.ChineseWeights = norm
		}
	}
	if cfg.Routing.Policy == "" {
		cfg.Routing.Policy = "adaptive"
	}
	cfg.Routing.SearchStrategy = strings.ToLower(strings.TrimSpace(cfg.Routing.SearchStrategy))
	if cfg.Routing.SearchStrategy == "" {
		cfg.Routing.SearchStrategy = "single"
	}
	if cfg.Routing.HedgeDelay <= 0 {
		cfg.Routing.HedgeDelay = 1200 * time.Millisecond
	}
	if cfg.Routing.FusionGrace <= 0 {
		cfg.Routing.FusionGrace = 2500 * time.Millisecond
	}
	if cfg.Routing.SearchCacheTTL < 0 {
		cfg.Routing.SearchCacheTTL = 0
	}
	if cfg.Routing.CacheMaxBytes <= 0 {
		cfg.Routing.CacheMaxBytes = 32 << 20
	}
	if cfg.Routing.DefaultSearchCount <= 0 {
		cfg.Routing.DefaultSearchCount = 6
	}
	if cfg.Routing.DefaultSearchCount > 20 {
		cfg.Routing.DefaultSearchCount = 20
	}
	cfg.Routing.SearchOrder = normalizeProviderList(cfg.Routing.SearchOrder)
	cfg.Routing.ImageSearchOrder = normalizeProviderList(cfg.Routing.ImageSearchOrder)
	cfg.Routing.FetchOrder = normalizeProviderList(cfg.Routing.FetchOrder)

	dr := &cfg.Routing.DecisionRouter
	dr.Protocol = normalizeDecisionProtocol(dr.Protocol, "systemone")
	dr.BaseURL = strings.TrimRight(strings.TrimSpace(dr.BaseURL), "/")
	dr.APIKey = strings.TrimSpace(dr.APIKey)
	dr.Model = strings.TrimSpace(dr.Model)
	if dr.Timeout <= 0 {
		dr.Timeout = 1500 * time.Millisecond
	}
	if dr.CacheTTL < 0 {
		dr.CacheTTL = 0
	}
	if dr.MinConfidence <= 0 {
		dr.MinConfidence = 0.55
	}
	if dr.MinConfidence > 1 {
		dr.MinConfidence = 1
	}
	if dr.PrimaryFailureThreshold <= 0 {
		dr.PrimaryFailureThreshold = 3
	}
	if dr.PrimaryCooldown <= 0 {
		dr.PrimaryCooldown = 5 * time.Minute
	}
	fb := &dr.Fallback
	fb.Protocol = normalizeDecisionProtocol(fb.Protocol, "openai")
	fb.BaseURL = strings.TrimRight(strings.TrimSpace(fb.BaseURL), "/")
	fb.APIKey = strings.TrimSpace(fb.APIKey)
	fb.Model = strings.TrimSpace(fb.Model)
	if fb.Timeout <= 0 {
		fb.Timeout = dr.Timeout
	}

	if cfg.Fetch.DefaultMaxChars <= 0 {
		cfg.Fetch.DefaultMaxChars = 15000
	}
	if cfg.Fetch.MaxCharsLimit <= 0 {
		cfg.Fetch.MaxCharsLimit = 100000
	}
	if cfg.Fetch.DefaultMaxChars > cfg.Fetch.MaxCharsLimit {
		cfg.Fetch.DefaultMaxChars = cfg.Fetch.MaxCharsLimit
	}
	if cfg.Fetch.CacheTTL <= 0 {
		cfg.Fetch.CacheTTL = 10 * time.Minute
	}
	if cfg.Fetch.CacheMaxEntries <= 0 {
		cfg.Fetch.CacheMaxEntries = 128
	}

	if cfg.Providers.QuotaRefreshInterval <= 0 {
		cfg.Providers.QuotaRefreshInterval = 15 * time.Minute
	}
	if cfg.Providers.CooldownMax <= 0 {
		cfg.Providers.CooldownMax = 60 * time.Minute
	}

	cfg.Providers.Keenable.APIKeys = dedupeKeys(cfg.Providers.Keenable.APIKeys)
	cfg.Providers.Keenable.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Keenable.BaseURL), "/")
	if cfg.Providers.Keenable.BaseURL == "" {
		cfg.Providers.Keenable.BaseURL = "https://api.keenable.ai"
	}
	if cfg.Providers.Keenable.AppTitle == "" {
		cfg.Providers.Keenable.AppTitle = "web-search-mcp"
	}
	cfg.Providers.Keenable.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Keenable.KeyStrategy)
	cfg.Providers.Keenable.SearchMode = strings.ToLower(strings.TrimSpace(cfg.Providers.Keenable.SearchMode))
	if cfg.Providers.Keenable.SearchMode == "" {
		cfg.Providers.Keenable.SearchMode = "pro"
	}

	cfg.Providers.Tavily.APIKeys = dedupeKeys(cfg.Providers.Tavily.APIKeys)
	cfg.Providers.Tavily.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Tavily.BaseURL), "/")
	if cfg.Providers.Tavily.BaseURL == "" {
		cfg.Providers.Tavily.BaseURL = "https://api.tavily.com"
	}
	cfg.Providers.Tavily.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Tavily.KeyStrategy)
	cfg.Providers.Tavily.SearchDepth = strings.ToLower(strings.TrimSpace(cfg.Providers.Tavily.SearchDepth))
	if cfg.Providers.Tavily.SearchDepth == "" {
		cfg.Providers.Tavily.SearchDepth = "auto"
	}
	cfg.Providers.Tavily.ExtractDepth = strings.ToLower(strings.TrimSpace(cfg.Providers.Tavily.ExtractDepth))
	if cfg.Providers.Tavily.ExtractDepth == "" {
		cfg.Providers.Tavily.ExtractDepth = "basic"
	}

	cfg.Providers.Zhihu.AccessSecrets = cfg.Providers.Zhihu.Secrets()
	cfg.Providers.Zhihu.AccessSecret = ""
	cfg.Providers.Zhihu.APIKeys = nil
	cfg.Providers.Zhihu.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Zhihu.BaseURL), "/")
	if cfg.Providers.Zhihu.BaseURL == "" {
		cfg.Providers.Zhihu.BaseURL = "https://developer.zhihu.com"
	}
	cfg.Providers.Zhihu.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Zhihu.KeyStrategy)
	cfg.Providers.Zhihu.SearchDB = strings.ToLower(strings.TrimSpace(cfg.Providers.Zhihu.SearchDB))
	if cfg.Providers.Zhihu.SearchDB == "" {
		cfg.Providers.Zhihu.SearchDB = "all"
	}
	cfg.Providers.Exa.APIKeys = dedupeKeys(cfg.Providers.Exa.APIKeys)
	cfg.Providers.Exa.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Exa.BaseURL), "/")
	if cfg.Providers.Exa.BaseURL == "" {
		cfg.Providers.Exa.BaseURL = "https://api.exa.ai"
	}
	cfg.Providers.Exa.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Exa.KeyStrategy)
	cfg.Providers.Exa.SearchType = strings.ToLower(strings.TrimSpace(cfg.Providers.Exa.SearchType))
	if cfg.Providers.Exa.SearchType == "" {
		cfg.Providers.Exa.SearchType = "auto"
	}
	cfg.Providers.You.APIKeys = dedupeKeys(cfg.Providers.You.APIKeys)
	cfg.Providers.You.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.You.BaseURL), "/")
	if cfg.Providers.You.BaseURL == "" {
		cfg.Providers.You.BaseURL = "https://ydc-index.io"
	}
	cfg.Providers.You.KeyStrategy = normalizeKeyStrategy(cfg.Providers.You.KeyStrategy)
	cfg.Providers.You.Country = strings.ToUpper(strings.TrimSpace(cfg.Providers.You.Country))
	cfg.Providers.You.Language = strings.ToUpper(strings.TrimSpace(cfg.Providers.You.Language))
	cfg.Providers.You.SafeSearch = strings.ToLower(strings.TrimSpace(cfg.Providers.You.SafeSearch))
	if cfg.Providers.You.SafeSearch == "" {
		cfg.Providers.You.SafeSearch = "moderate"
	}
	cfg.Providers.Firecrawl.APIKeys = dedupeKeys(cfg.Providers.Firecrawl.APIKeys)
	cfg.Providers.Firecrawl.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Firecrawl.BaseURL), "/")
	if cfg.Providers.Firecrawl.BaseURL == "" {
		cfg.Providers.Firecrawl.BaseURL = "https://api.firecrawl.dev/v2"
	}
	cfg.Providers.Firecrawl.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Firecrawl.KeyStrategy)

	cfg.Providers.Duck.BaseURL = strings.TrimSpace(cfg.Providers.Duck.BaseURL)
	if cfg.Providers.Duck.BaseURL == "" {
		cfg.Providers.Duck.BaseURL = "https://html.duckduckgo.com/html/"
	}
	cfg.Providers.Duck.Region = strings.ToLower(strings.TrimSpace(cfg.Providers.Duck.Region))
	cfg.Providers.Duck.SafeSearch = strings.ToLower(strings.TrimSpace(cfg.Providers.Duck.SafeSearch))
	if cfg.Providers.Duck.SafeSearch == "" {
		cfg.Providers.Duck.SafeSearch = "moderate"
	}
	if strings.TrimSpace(cfg.Providers.Duck.UserAgent) == "" {
		cfg.Providers.Duck.UserAgent = defaultDuckUserAgent
	} else {
		cfg.Providers.Duck.UserAgent = strings.TrimSpace(cfg.Providers.Duck.UserAgent)
	}
	cfg.Providers.Jina.APIKeys = cfg.Providers.Jina.Keys()
	cfg.Providers.Jina.APIKey = ""
	cfg.Providers.Jina.KeyStrategy = normalizeKeyStrategy(cfg.Providers.Jina.KeyStrategy)
	cfg.Providers.Jina.SearchBaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Jina.SearchBaseURL), "/")
	if cfg.Providers.Jina.SearchBaseURL == "" {
		cfg.Providers.Jina.SearchBaseURL = "https://s.jina.ai"
	}
	cfg.Providers.Jina.ReaderBaseURL = strings.TrimRight(strings.TrimSpace(cfg.Providers.Jina.ReaderBaseURL), "/")
	if cfg.Providers.Jina.ReaderBaseURL == "" {
		cfg.Providers.Jina.ReaderBaseURL = "https://r.jina.ai"
	}
}

// Validate verifies enum fields and basic invariants.
func (c *Config) Validate() error {
	var errs []error
	rawPath := c.Server.Path
	path := strings.TrimSpace(rawPath)
	trimmedPath := strings.Trim(path, "/")
	invalidPathChar := strings.IndexFunc(rawPath, func(r rune) bool { return unicode.IsSpace(r) || r < 0x20 || r == 0x7f }) >= 0
	if rawPath != path || path == "" || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#{}") || invalidPathChar || strings.EqualFold(trimmedPath, "healthz") {
		errs = append(errs, fmt.Errorf("invalid server.path %q (must be an HTTP path other than /healthz)", c.Server.Path))
	}
	if err := validateProxyMode(c.Network.Proxy); err != nil {
		errs = append(errs, err)
	}
	switch c.Server.Transport {
	case "stdio", "http":
	default:
		errs = append(errs, fmt.Errorf("invalid server.transport %q (want stdio or http)", c.Server.Transport))
	}
	if c.Server.Transport == "http" && strings.TrimSpace(c.Server.BearerToken) == "" && !isLoopbackListenAddr(c.Server.Addr) {
		errs = append(errs, fmt.Errorf("server.bearer_token is required when server.transport is %q and server.addr (%q) listens on a non-loopback address", c.Server.Transport, c.Server.Addr))
	}
	switch c.Routing.Policy {
	case "adaptive", "ordered", "round_robin", "fastest", "cheapest":
	default:
		errs = append(errs, fmt.Errorf("invalid routing.policy %q (want adaptive, ordered, round_robin, fastest, or cheapest)", c.Routing.Policy))
	}
	switch c.Routing.SearchStrategy {
	case "single", "hedged", "fused", "auto":
	default:
		errs = append(errs, fmt.Errorf("invalid routing.search_strategy %q (want single, hedged, fused, or auto)", c.Routing.SearchStrategy))
	}
	switch c.Routing.DecisionRouter.Protocol {
	case "systemone", "gemini", "openai":
	default:
		errs = append(errs, fmt.Errorf("invalid routing.decision_router.protocol %q (want systemone, gemini, or openai)", c.Routing.DecisionRouter.Protocol))
	}
	if c.Routing.DecisionRouter.Enabled {
		if c.Routing.DecisionRouter.BaseURL == "" {
			errs = append(errs, errors.New("routing.decision_router.base_url is required when decision_router is enabled"))
		}
		if c.Routing.DecisionRouter.Model == "" {
			errs = append(errs, errors.New("routing.decision_router.model is required when decision_router is enabled"))
		}
		if c.Routing.DecisionRouter.Fallback.Configured() {
			switch c.Routing.DecisionRouter.Fallback.Protocol {
			case "systemone", "gemini", "openai":
			default:
				errs = append(errs, fmt.Errorf("invalid routing.decision_router.fallback.protocol %q (want systemone, gemini, or openai)", c.Routing.DecisionRouter.Fallback.Protocol))
			}
			if c.Routing.DecisionRouter.Fallback.BaseURL == "" {
				errs = append(errs, errors.New("routing.decision_router.fallback.base_url is required when decision_router.fallback is configured"))
			}
			if c.Routing.DecisionRouter.Fallback.Model == "" {
				errs = append(errs, errors.New("routing.decision_router.fallback.model is required when decision_router.fallback is configured"))
			}
		}
	}
	switch c.Providers.Keenable.SearchMode {
	case "pro", "realtime":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.keenable.search_mode %q (want pro or realtime)", c.Providers.Keenable.SearchMode))
	}
	switch c.Providers.Tavily.SearchDepth {
	case "auto", "basic", "fast", "ultra-fast", "advanced":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.tavily.search_depth %q", c.Providers.Tavily.SearchDepth))
	}
	switch c.Providers.Tavily.ExtractDepth {
	case "basic", "advanced":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.tavily.extract_depth %q (want basic or advanced)", c.Providers.Tavily.ExtractDepth))
	}
	switch c.Providers.Zhihu.SearchDB {
	case "all", "realtime", "static":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.zhihu.search_db %q (want all, realtime, or static)", c.Providers.Zhihu.SearchDB))
	}
	switch c.Providers.Exa.SearchType {
	case "auto", "lite", "deep-lite", "deep", "instant", "fast", "deep-reasoning":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.exa.search_type %q", c.Providers.Exa.SearchType))
	}
	switch c.Providers.You.SafeSearch {
	case "off", "moderate", "strict":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.you.safe_search %q", c.Providers.You.SafeSearch))
	}
	switch c.Providers.Duck.SafeSearch {
	case "off", "moderate", "strict":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.duck.safe_search %q", c.Providers.Duck.SafeSearch))
	}
	if c.Providers.SearXNG.Enabled {
		u, err := url.Parse(c.Providers.SearXNG.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("invalid providers.searxng.base_url %q (want http:// or https:// URL)", c.Providers.SearXNG.BaseURL))
		}
	}
	switch c.Providers.Yuanbao.VersionID {
	case "", "general", "flagship":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.yuanbao.version_id %q (want empty, general, or flagship)", c.Providers.Yuanbao.VersionID))
	}
	switch c.Providers.Yuanbao.Switch {
	case "open_summary", "close_summary":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.yuanbao.switch %q (want open_summary or close_summary)", c.Providers.Yuanbao.Switch))
	}
	if c.Providers.Doubao.MonthlyLimit < 0 {
		errs = append(errs, fmt.Errorf("invalid providers.doubao.monthly_limit %d (want >= 0)", c.Providers.Doubao.MonthlyLimit))
	}
	if c.Providers.Yuanbao.MonthlyLimit < 0 {
		errs = append(errs, fmt.Errorf("invalid providers.yuanbao.monthly_limit %d (want >= 0)", c.Providers.Yuanbao.MonthlyLimit))
	}
	if c.Routing.SearchMaxTotalChars < 0 {
		errs = append(errs, fmt.Errorf("invalid routing.search_max_total_chars %d (want >= 0)", c.Routing.SearchMaxTotalChars))
	}
	switch c.Providers.Grok.Protocol {
	case "auto", "responses", "chat":
	default:
		errs = append(errs, fmt.Errorf("invalid providers.grok.protocol %q (want auto, responses, or chat)", c.Providers.Grok.Protocol))
	}
	if c.Providers.Grok.Enabled {
		u, err := url.Parse(c.Providers.Grok.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("invalid providers.grok.base_url %q (want http:// or https:// URL)", redactProxyMode(c.Providers.Grok.BaseURL)))
		}
	}
	for _, p := range c.Routing.SearchOrder {
		switch p {
		case "keenable", "tavily", "doubao", "firecrawl", "zhihu_global", "zhihu", "yuanbao", "jina", "exa", "you", "searxng", "duck", "grok":
		default:
			errs = append(errs, fmt.Errorf("unknown search provider in routing.search_order: %q (want keenable, tavily, doubao, firecrawl, zhihu_global, zhihu, yuanbao, jina, exa, you, searxng, duck, or grok)", p))
		}
	}
	if len(c.Routing.ChineseWeights) > 0 {
		names := make([]string, 0, len(c.Routing.ChineseWeights))
		for p := range c.Routing.ChineseWeights {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			switch p {
			case "keenable", "tavily", "doubao", "firecrawl", "zhihu_global", "zhihu", "yuanbao", "jina", "exa", "you", "searxng", "duck", "grok":
			default:
				errs = append(errs, fmt.Errorf("unknown search provider in routing.chinese_weights: %q", p))
			}
			if w := c.Routing.ChineseWeights[p]; w <= 0 {
				errs = append(errs, fmt.Errorf("invalid routing.chinese_weights[%q] = %d (want > 0)", p, w))
			}
		}
	}
	for _, p := range c.Routing.ImageSearchOrder {
		switch p {
		case "tavily", "firecrawl", "doubao", "searxng", "duck":
		default:
			errs = append(errs, fmt.Errorf("unknown image search provider in routing.image_search_order: %q (want tavily, firecrawl, doubao, searxng, or duck)", p))
		}
	}
	for _, p := range c.Routing.FetchOrder {
		if p != "specialist" && p != "keenable" && p != "tavily" && p != "firecrawl" && p != "jina" && p != "local" {
			errs = append(errs, fmt.Errorf("unknown fetch provider in routing.fetch_order: %q", p))
		}
	}
	return errors.Join(errs...)
}

func validateProxyMode(raw string) error {
	mode := strings.TrimSpace(raw)
	switch strings.ToLower(mode) {
	case "", "auto", "system", "direct", "none", "off":
		return nil
	}
	target := mode
	if !strings.Contains(target, "://") {
		target = "http://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid network.proxy %q (want auto, direct, or http(s) proxy URL)", redactProxyMode(raw))
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid network.proxy %q (proxy URL must not include path, query, or fragment)", redactProxyMode(raw))
	}
	return nil
}

func redactProxyMode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	target := trimmed
	if !strings.Contains(target, "://") {
		target = "http://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return "<redacted>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	if !strings.Contains(trimmed, "://") {
		return strings.TrimPrefix(u.String(), "http://")
	}
	return u.String()
}

// SplitKeys splits comma/newline/semicolon-separated API keys and trims whitespace.
func SplitKeys(raw string) []string {
	f := func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';'
	}
	parts := strings.FieldsFunc(raw, f)
	return dedupeKeys(parts)
}

// SplitCSV splits comma-separated names and normalizes lowercase.
func SplitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	return normalizeProviderList(parts)
}

// MaskKey returns a safe redacted preview of an API key for logs and status output.
func isLoopbackListenAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		host = trimmed
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" || strings.EqualFold(host, "localhost") {
		return host != ""
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func MaskKey(key string) string {
	k := strings.TrimSpace(key)
	if len(k) == 0 {
		return "(empty)"
	}
	if len(k) <= 8 {
		return "***"
	}
	if len(k) <= 14 {
		return k[:2] + "…" + k[len(k)-3:]
	}
	return k[:5] + "…" + k[len(k)-4:]
}

func firstEnv(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

func parseBoolEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func normalizeDecisionProtocol(raw, defaultProto string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return defaultProto
	case "typesafe":
		return "systemone"
	case "gemini_decisions", "gemini-decisions":
		return "gemini"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeKeyStrategy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ordered", "order":
		return "ordered"
	case "round_robin", "round-robin", "turns":
		return "round_robin"
	case "least_used", "least-used", "quota":
		return "least_used"
	case "smart", "weighted", "":
		return "smart"
	default:
		return "smart"
	}
}

func normalizeProviderList(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		v := strings.ToLower(strings.TrimSpace(it))
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func dedupeKeys(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		for _, sub := range strings.Split(it, ",") {
			v := strings.TrimSpace(sub)
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}
