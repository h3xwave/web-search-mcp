package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadFromYAMLAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlData := `
server:
  transport: http
  addr: 127.0.0.1:4444
  path: mcp
routing:
  search_order: [tavily, keenable]
  fetch_order: [keenable, tavily, local]
  search_strategy: hedged
providers:
  keenable:
    enabled: true
    api_keys:
      - "keen_file_key_1"
      - "keen_file_key_2"
  tavily:
    enabled: true
    api_keys:
      - "tvly-file-key-1, tvly-file-key-2"
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("KEENABLE_API_KEY", "")
	t.Setenv("KEENABLE_API_KEYS", "")
	t.Setenv("TAVILY_API_KEY", "")
	t.Setenv("TAVILY_API_KEYS", "")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.Server.Path != "/mcp" {
		t.Errorf("expected /mcp path normalization, got %q", cfg.Server.Path)
	}
	if len(cfg.Providers.Keenable.APIKeys) != 2 {
		t.Errorf("expected 2 keenable keys, got %d", len(cfg.Providers.Keenable.APIKeys))
	}
	if len(cfg.Providers.Tavily.APIKeys) != 2 {
		t.Errorf("expected 2 comma-split tavily keys, got %d", len(cfg.Providers.Tavily.APIKeys))
	}

	// Verify env override replaces keys cleanly with deduplication.
	t.Setenv("TAVILY_API_KEY", "tvly-env-1, tvly-env-2, tvly-env-1")
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() with env unexpected error: %v", err)
	}
	if len(cfg2.Providers.Tavily.APIKeys) != 2 || cfg2.Providers.Tavily.APIKeys[0] != "tvly-env-1" {
		t.Errorf("unexpected env override keys: %+v", cfg2.Providers.Tavily.APIKeys)
	}
}

func TestMaskKey(t *testing.T) {
	if got := MaskKey("tvly-dev-1234567890abcd"); got != "tvly-…abcd" {
		t.Errorf("MaskKey long = %q, want tvly-…abcd", got)
	}
	if got := MaskKey("short"); got != "***" {
		t.Errorf("MaskKey short = %q, want ***", got)
	}
	if got := MaskKey(""); got != "(empty)" {
		t.Errorf("MaskKey empty = %q, want (empty)", got)
	}
}

func TestZhihuConfigLoadNormalizationAndEnvOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlData := `
routing:
  search_order: [zhihu, zhihu_global, keenable]
providers:
  zhihu:
    enabled: true
    access_secret: "zh-single"
    access_secrets: ["zh-list-1", "zh-single"]
    key_strategy: round_robin
    base_url: https://developer.zhihu.com/
    search_db: REALTIME
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"ZHIHU_ACCESS_SECRET", "ZHIHU_ACCESS_SECRETS", "ZHIHU_API_KEY", "ZHIHU_API_KEYS",
		"ZHIHU_BASE_URL", "ZHIHU_KEY_STRATEGY", "ZHIHU_SEARCH_DB",
	} {
		t.Setenv(name, "")
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if got, want := strings.Join(cfg.Providers.Zhihu.AccessSecrets, ","), "zh-list-1,zh-single"; got != want {
		t.Errorf("Zhihu secrets = %q, want %q", got, want)
	}
	if cfg.Providers.Zhihu.AccessSecret != "" || cfg.Providers.Zhihu.APIKeys != nil {
		t.Errorf("expected singular/list aliases to be normalized away: %+v", cfg.Providers.Zhihu)
	}
	if cfg.Providers.Zhihu.BaseURL != "https://developer.zhihu.com" {
		t.Errorf("Zhihu base_url = %q", cfg.Providers.Zhihu.BaseURL)
	}
	if cfg.Providers.Zhihu.KeyStrategy != "round_robin" {
		t.Errorf("Zhihu key_strategy = %q", cfg.Providers.Zhihu.KeyStrategy)
	}
	if cfg.Providers.Zhihu.SearchDB != "realtime" {
		t.Errorf("Zhihu search_db = %q", cfg.Providers.Zhihu.SearchDB)
	}

	t.Setenv("ZHIHU_ACCESS_SECRET", "zh-env-1, zh-env-2, zh-env-1")
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() with env unexpected error: %v", err)
	}
	if got, want := strings.Join(cfg2.Providers.Zhihu.AccessSecrets, ","), "zh-env-1,zh-env-2"; got != want {
		t.Errorf("env-overridden Zhihu secrets = %q, want %q", got, want)
	}
}

func TestZhihuDefaultsAndValidation(t *testing.T) {
	cfg := Default()
	if cfg.Providers.Zhihu.BaseURL != "https://developer.zhihu.com" || cfg.Providers.Zhihu.SearchDB != "all" || cfg.Providers.Zhihu.KeyStrategy != "smart" {
		t.Errorf("unexpected Zhihu defaults: %+v", cfg.Providers.Zhihu)
	}
	if got, want := strings.Join(cfg.Routing.SearchOrder, ","), "keenable,tavily,doubao,firecrawl,zhihu_global,yuanbao,jina,exa,you,searxng,duck"; got != want {
		t.Errorf("default search_order = %q, want %q", got, want)
	}

	valid := Default()
	valid.Providers.Zhihu.SearchDB = "static"
	valid.Routing.SearchOrder = []string{"zhihu_global", "zhihu", "keenable", "tavily"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("zhihu provider names/search_db should validate: %v", err)
	}
	valid.Routing.FetchOrder = append(valid.Routing.FetchOrder, "zhihu")
	if err := valid.Validate(); err == nil || !strings.Contains(err.Error(), "fetch_order") {
		t.Errorf("expected fetch_order rejection for zhihu, got %v", err)
	}

	badDB := Default()
	badDB.Providers.Zhihu.SearchDB = "bogus"
	if err := badDB.Validate(); err == nil || !strings.Contains(err.Error(), "providers.zhihu.search_db") {
		t.Errorf("expected invalid zhihu search_db error, got %v", err)
	}
}

func TestExaYouDuckConfigLoadNormalizationAndEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlData := `
routing:
  search_order: [exa, you, duck, keenable, tavily]
providers:
  exa:
    enabled: true
    api_keys: ["exa-file-1", "exa-file-1"]
    search_type: LITE
    base_url: https://api.exa.ai/
  you:
    enabled: true
    api_keys: ["you-file-1"]
    safe_search: STRICT
    country: us
    language: zh-hans
    base_url: https://ydc-index.io/
  duck:
    enabled: true
    safe_search: OFF
    region: US-EN
    base_url: https://html.duckduckgo.com/html/
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"EXA_API_KEY", "EXA_API_KEYS", "EXA_BASE_URL", "EXA_KEY_STRATEGY", "EXA_SEARCH_TYPE",
		"YOU_API_KEY", "YOU_API_KEYS", "YDC_API_KEY", "YDC_API_KEYS", "YOU_BASE_URL",
		"YOU_KEY_STRATEGY", "YOU_COUNTRY", "YOU_LANGUAGE", "YOU_SAFE_SEARCH",
		"DUCK_BASE_URL", "DUCK_REGION", "DUCK_SAFE_SEARCH", "DUCK_USER_AGENT",
	} {
		t.Setenv(name, "")
	}

	defaults := Default()
	for _, name := range []string{"exa", "you", "duck"} {
		if !containsString(defaults.Routing.SearchOrder, name) {
			t.Errorf("default search_order is missing %q: %v", name, defaults.Routing.SearchOrder)
		}
	}
	if defaults.Providers.Exa.SearchType != "auto" || defaults.Providers.Duck.BaseURL == "" || defaults.Providers.Duck.UserAgent == "" {
		t.Errorf("unexpected new provider defaults: %+v", defaults.Providers)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if got, want := strings.Join(cfg.Providers.Exa.APIKeys, ","), "exa-file-1"; got != want {
		t.Errorf("Exa keys = %q, want %q", got, want)
	}
	if cfg.Providers.Exa.SearchType != "lite" || cfg.Providers.Exa.BaseURL != "https://api.exa.ai" {
		t.Errorf("unexpected Exa config: %+v", cfg.Providers.Exa)
	}
	if cfg.Providers.You.SafeSearch != "strict" || cfg.Providers.You.Country != "US" || cfg.Providers.You.Language != "ZH-HANS" {
		t.Errorf("unexpected You.com config: %+v", cfg.Providers.You)
	}
	if cfg.Providers.You.BaseURL != "https://ydc-index.io" {
		t.Errorf("You.com base_url = %q", cfg.Providers.You.BaseURL)
	}
	if cfg.Providers.Duck.SafeSearch != "off" || cfg.Providers.Duck.Region != "us-en" {
		t.Errorf("unexpected Duck config: %+v", cfg.Providers.Duck)
	}
	if cfg.Providers.Duck.UserAgent == "" {
		t.Errorf("Duck default user agent was not applied")
	}

	t.Setenv("EXA_API_KEY", "exa-env-1, exa-env-2, exa-env-1")
	t.Setenv("YOU_API_KEY", "you-env-1, you-env-2")
	t.Setenv("EXA_SEARCH_TYPE", "AUTO")
	t.Setenv("YOU_SAFE_SEARCH", "moderate")
	t.Setenv("DUCK_REGION", "CN-ZH")
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() with env unexpected error: %v", err)
	}
	if got, want := strings.Join(cfg2.Providers.Exa.APIKeys, ","), "exa-env-1,exa-env-2"; got != want {
		t.Errorf("env-overridden Exa keys = %q, want %q", got, want)
	}
	if got, want := strings.Join(cfg2.Providers.You.APIKeys, ","), "you-env-1,you-env-2"; got != want {
		t.Errorf("env-overridden You.com keys = %q, want %q", got, want)
	}
	if cfg2.Providers.Exa.SearchType != "auto" || cfg2.Providers.You.SafeSearch != "moderate" || cfg2.Providers.Duck.Region != "cn-zh" {
		t.Errorf("unexpected env-overridden providers: exa=%+v you=%+v duck=%+v", cfg2.Providers.Exa, cfg2.Providers.You, cfg2.Providers.Duck)
	}
}

func TestNewSearchProviderValidation(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{
			name: "invalid exa search_type",
			mut:  func(c *Config) { c.Providers.Exa.SearchType = "bogus" },
			want: "providers.exa.search_type",
		},
		{
			name: "invalid you safe_search",
			mut:  func(c *Config) { c.Providers.You.SafeSearch = "bogus" },
			want: "providers.you.safe_search",
		},
		{
			name: "invalid duck safe_search",
			mut:  func(c *Config) { c.Providers.Duck.SafeSearch = "bogus" },
			want: "providers.duck.safe_search",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mut(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestDecisionRouterFallbackConfigAndEnv(t *testing.T) {
	t.Setenv("WEB_SEARCH_MCP_DECISION_ENABLED", "true")
	t.Setenv("WEB_SEARCH_MCP_DECISION_PROTOCOL", "systemone")
	t.Setenv("WEB_SEARCH_MCP_DECISION_BASE_URL", "http://127.0.0.1:3000/")
	t.Setenv("WEB_SEARCH_MCP_DECISION_MODEL", "drex-latest")
	t.Setenv("WEB_SEARCH_MCP_DECISION_FALLBACK_PROTOCOL", "openai")
	t.Setenv("WEB_SEARCH_MCP_DECISION_FALLBACK_BASE_URL", "https://api.siliconflow.com/v1/")
	t.Setenv("WEB_SEARCH_MCP_DECISION_FALLBACK_API_KEY", "sk-fb-test")
	t.Setenv("WEB_SEARCH_MCP_DECISION_FALLBACK_MODEL", "Qwen/Qwen2.5-7B-Instruct")
	t.Setenv("WEB_SEARCH_MCP_DECISION_FALLBACK_TIMEOUT", "1800ms")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	dr := cfg.Routing.DecisionRouter
	if !dr.Fallback.Configured() || dr.Fallback.Protocol != "openai" || dr.Fallback.BaseURL != "https://api.siliconflow.com/v1" || dr.Fallback.APIKey != "sk-fb-test" || dr.Fallback.Model != "Qwen/Qwen2.5-7B-Instruct" || dr.Fallback.Timeout != 1800*time.Millisecond {
		t.Fatalf("unexpected fallback config: %+v", dr.Fallback)
	}
	if dr.PrimaryFailureThreshold != 3 || dr.PrimaryCooldown != 5*time.Minute {
		t.Fatalf("unexpected primary cooldown defaults: threshold=%d cooldown=%v", dr.PrimaryFailureThreshold, dr.PrimaryCooldown)
	}

	// Partial fallback config (base_url without model) must fail validation.
	bad := Default()
	bad.Routing.DecisionRouter.Enabled = true
	bad.Routing.DecisionRouter.BaseURL = "http://127.0.0.1:3000"
	bad.Routing.DecisionRouter.Model = "drex-latest"
	bad.Routing.DecisionRouter.Fallback.BaseURL = "https://api.siliconflow.com/v1"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "fallback.model") {
		t.Fatalf("expected fallback.model validation error, got %v", err)
	}

	// Alias gemini_decisions must normalize to gemini and pass validation for both primary and fallback.
	gem := Default()
	gem.Routing.DecisionRouter.Enabled = true
	gem.Routing.DecisionRouter.Protocol = "gemini_decisions"
	gem.Routing.DecisionRouter.BaseURL = "https://generativelanguage.googleapis.com/"
	gem.Routing.DecisionRouter.Model = "gemini-decision-1"
	gem.Routing.DecisionRouter.Fallback.Protocol = "systemone"
	gem.Routing.DecisionRouter.Fallback.BaseURL = "http://127.0.0.1:3000/"
	gem.Routing.DecisionRouter.Fallback.Model = "drex-latest"
	normalize(gem, "")
	if err := gem.Validate(); err != nil {
		t.Fatalf("expected gemini decision config to validate, got %v", err)
	}
	if gem.Routing.DecisionRouter.Protocol != "gemini" {
		t.Fatalf("expected normalized protocol gemini, got %q", gem.Routing.DecisionRouter.Protocol)
	}

	// Invalid fallback protocol must fail validation when fallback is configured.
	badProto := Default()
	badProto.Routing.DecisionRouter.Enabled = true
	badProto.Routing.DecisionRouter.BaseURL = "http://127.0.0.1:3000"
	badProto.Routing.DecisionRouter.Model = "drex-latest"
	badProto.Routing.DecisionRouter.Fallback.Protocol = "bogus"
	badProto.Routing.DecisionRouter.Fallback.BaseURL = "https://api.siliconflow.com/v1"
	badProto.Routing.DecisionRouter.Fallback.Model = "Qwen/Qwen2.5-7B-Instruct"
	if err := badProto.Validate(); err == nil || !strings.Contains(err.Error(), "fallback.protocol") {
		t.Fatalf("expected fallback.protocol validation error, got %v", err)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestJinaEnvKeyEnablesDefaultProvider(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JINA_API_KEYS", "")
	t.Setenv("JINA_API_KEY", "jina-env-key")
	t.Setenv("JINA_KEY_STRATEGY", "")
	t.Setenv("JINA_SEARCH_BASE_URL", "")
	t.Setenv("JINA_READER_BASE_URL", "")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !cfg.Providers.Jina.Enabled || strings.Join(cfg.Providers.Jina.APIKeys, ",") != "jina-env-key" || cfg.Providers.Jina.APIKey != "" || cfg.Providers.Jina.KeyStrategy != "smart" {
		t.Fatalf("Jina should be enabled/configured from the environment: %+v", cfg.Providers.Jina)
	}
}

func TestJinaMultiKeyConfigBackwardCompatAndEnvOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlData := `
providers:
  jina:
    enabled: true
    api_key: "jina_legacy_1"
    api_keys:
      - "jina_pool_1, jina_pool_2"
      - "jina_legacy_1"
    key_strategy: round_robin
    search_base_url: https://s.jina.ai/
    reader_base_url: https://r.jina.ai/
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"JINA_API_KEYS", "JINA_API_KEY", "JINA_KEY_STRATEGY", "JINA_SEARCH_BASE_URL", "JINA_READER_BASE_URL"} {
		t.Setenv(name, "")
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if got, want := strings.Join(cfg.Providers.Jina.APIKeys, ","), "jina_pool_1,jina_pool_2,jina_legacy_1"; got != want {
		t.Fatalf("Jina APIKeys = %q, want %q", got, want)
	}
	if cfg.Providers.Jina.APIKey != "" {
		t.Fatalf("expected legacy singular api_key to be normalized away, got %q", cfg.Providers.Jina.APIKey)
	}
	if cfg.Providers.Jina.KeyStrategy != "round_robin" {
		t.Fatalf("Jina KeyStrategy = %q, want round_robin", cfg.Providers.Jina.KeyStrategy)
	}

	// Legacy YAML with only api_key still works.
	legacyPath := filepath.Join(dir, "legacy.yaml")
	if err := os.WriteFile(legacyPath, []byte("providers:\n  jina:\n    api_key: jina_only_legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyCfg, err := Load(legacyPath)
	if err != nil {
		t.Fatalf("Load(legacy) unexpected error: %v", err)
	}
	if got, want := strings.Join(legacyCfg.Providers.Jina.APIKeys, ","), "jina_only_legacy"; got != want {
		t.Fatalf("legacy Jina APIKeys = %q, want %q", got, want)
	}

	// JINA_API_KEY overrides YAML (including legacy api_key) and splits comma-separated keys.
	t.Setenv("JINA_API_KEY", "jina_env_1, jina_env_2, jina_env_1")
	cfgEnv1, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() with JINA_API_KEY error: %v", err)
	}
	if got, want := strings.Join(cfgEnv1.Providers.Jina.APIKeys, ","), "jina_env_1,jina_env_2"; got != want {
		t.Fatalf("JINA_API_KEY override = %q, want %q", got, want)
	}

	// JINA_API_KEYS takes precedence over JINA_API_KEY; JINA_KEY_STRATEGY overrides strategy.
	t.Setenv("JINA_API_KEYS", "jina_multi_1, jina_multi_2")
	t.Setenv("JINA_KEY_STRATEGY", "ordered")
	cfgEnv2, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() with JINA_API_KEYS error: %v", err)
	}
	if got, want := strings.Join(cfgEnv2.Providers.Jina.APIKeys, ","), "jina_multi_1,jina_multi_2"; got != want {
		t.Fatalf("JINA_API_KEYS override = %q, want %q", got, want)
	}
	if cfgEnv2.Providers.Jina.KeyStrategy != "ordered" {
		t.Fatalf("JINA_KEY_STRATEGY override = %q, want ordered", cfgEnv2.Providers.Jina.KeyStrategy)
	}
}

func TestSearXNGConfigEnvAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEARXNG_ENABLED", "true")
	t.Setenv("SEARXNG_BASE_URL", "https://searx.example:8888/")
	t.Setenv("SEARXNG_ENGINES", "google, Torznab EZTV, google")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !cfg.Providers.SearXNG.Enabled || cfg.Providers.SearXNG.BaseURL != "https://searx.example:8888" {
		t.Fatalf("unexpected SearXNG env config: %+v", cfg.Providers.SearXNG)
	}
	if got := strings.Join(cfg.Providers.SearXNG.Engines, ","); got != "google,Torznab EZTV" {
		t.Fatalf("SearXNG engines should preserve case and dedupe, got %q", got)
	}

	bad := Default()
	bad.Providers.SearXNG.Enabled = true
	bad.Providers.SearXNG.BaseURL = "ftp://searx.local"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "providers.searxng.base_url") {
		t.Fatalf("expected invalid searxng base_url error, got %v", err)
	}
}

func TestProxyConfigValidation(t *testing.T) {
	for _, proxy := range []string{"auto", "direct", "system", "http://proxy.example:8080", "proxy.example:8080"} {
		cfg := Default()
		cfg.Network.Proxy = proxy
		if err := cfg.Validate(); err != nil {
			t.Errorf("proxy %q should validate, got %v", proxy, err)
		}
	}
	for _, proxy := range []string{"http://", "http://%gh&", "ftp://proxy.example:8080", "http://proxy.example/path?secret=1"} {
		cfg := Default()
		cfg.Network.Proxy = proxy
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "network.proxy") {
			t.Errorf("proxy %q should fail network.proxy validation, got %v", proxy, err)
		}
	}
	if err := func() error {
		cfg := Default()
		cfg.Network.Proxy = "http://user:supersecret@proxy.example/path?token=private"
		return cfg.Validate()
	}(); err == nil || strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "token=private") {
		t.Fatalf("proxy validation leaked credentials or query: %v", err)
	}
}

func TestHTTPNonLoopbackRequiresBearerToken(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:3430", ":3430", "[::]:3430", "192.168.1.5:3430"} {
		cfg := Default()
		cfg.Server.Transport = "http"
		cfg.Server.Addr = addr
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "bearer_token") {
			t.Errorf("addr=%q without token: expected bearer_token validation error, got %v", addr, err)
		}
		cfg.Server.BearerToken = "secret-token"
		if err := cfg.Validate(); err != nil {
			t.Errorf("addr=%q with token: expected valid config, got %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:3430", "localhost:3430", "[::1]:3430"} {
		cfg := Default()
		cfg.Server.Transport = "http"
		cfg.Server.Addr = addr
		if err := cfg.Validate(); err != nil {
			t.Errorf("loopback addr=%q without token should remain valid, got %v", addr, err)
		}
	}
}

func TestYuanbaoConfigValidation(t *testing.T) {
	badVer := Default()
	badVer.Providers.Yuanbao.VersionID = "invalid"
	if err := badVer.Validate(); err == nil || !strings.Contains(err.Error(), "providers.yuanbao.version_id") {
		t.Fatalf("expected yuanbao.version_id validation error, got %v", err)
	}
	badSwitch := Default()
	badSwitch.Providers.Yuanbao.Switch = "bogus"
	if err := badSwitch.Validate(); err == nil || !strings.Contains(err.Error(), "providers.yuanbao.switch") {
		t.Fatalf("expected yuanbao.switch validation error, got %v", err)
	}
}

func TestSpecialistBudgetAndGrokConfigDefaultsAndValidation(t *testing.T) {
	cfg := Default()
	if !cfg.Fetch.SpecialistsEnabled() {
		t.Fatal("fetch.specialists should default to enabled")
	}
	if cfg.Routing.SearchMaxTotalChars != 32000 {
		t.Fatalf("default search_max_total_chars = %d, want 32000", cfg.Routing.SearchMaxTotalChars)
	}
	if cfg.Providers.Grok.Enabled {
		t.Fatal("providers.grok should default to disabled")
	}
	for _, p := range cfg.Routing.SearchOrder {
		if p == "grok" {
			t.Fatal("grok must not be in default routing.search_order")
		}
	}

	cfgBadBudget := Default()
	cfgBadBudget.Routing.SearchMaxTotalChars = -1
	if err := cfgBadBudget.Validate(); err == nil || !strings.Contains(err.Error(), "search_max_total_chars") {
		t.Fatalf("expected negative search_max_total_chars validation error, got %v", err)
	}

	cfgBadGrok := Default()
	cfgBadGrok.Providers.Grok.Enabled = true
	cfgBadGrok.Providers.Grok.Protocol = "unknown"
	cfgBadGrok.Providers.Grok.BaseURL = "ftp://user:secret@bad.example"
	err := cfgBadGrok.Validate()
	if err == nil || !strings.Contains(err.Error(), "providers.grok.protocol") || !strings.Contains(err.Error(), "providers.grok.base_url") {
		t.Fatalf("expected grok protocol and base_url validation errors, got %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("grok base_url validation error leaked credential: %v", err)
	}

	t.Setenv("GROK_ENABLED", "true")
	t.Setenv("GROK_API_KEY", "xai-env-1,xai-env-2")
	t.Setenv("GROK_BASE_URL", "http://127.0.0.1:8000")
	t.Setenv("GROK_MODEL", "grok-4.2")
	t.Setenv("GROK_PROTOCOL", "chat")
	t.Setenv("GROK_AUTO_ON_X_QUERY", "false")
	t.Setenv("WEB_SEARCH_MCP_FETCH_SPECIALISTS", "false")
	t.Setenv("GITHUB_TOKEN", "ghp_env_tok")
	t.Setenv("WEB_SEARCH_MCP_SEARCH_MAX_TOTAL_CHARS", "16000")
	cfgEnv := Default()
	applyEnvOverrides(cfgEnv)
	normalize(cfgEnv, "")
	if !cfgEnv.Providers.Grok.Enabled || len(cfgEnv.Providers.Grok.APIKeys) != 2 ||
		cfgEnv.Providers.Grok.Protocol != "chat" || cfgEnv.Providers.Grok.Model != "grok-4.2" ||
		cfgEnv.Providers.Grok.AutoOnXQueryEnabled() {
		t.Fatalf("Grok env overrides failed: %+v", cfgEnv.Providers.Grok)
	}
	if cfgEnv.Fetch.SpecialistsEnabled() || cfgEnv.Fetch.GitHubToken != "ghp_env_tok" {
		t.Fatalf("Fetch env overrides failed: %+v", cfgEnv.Fetch)
	}
	if cfgEnv.Routing.SearchMaxTotalChars != 16000 {
		t.Fatalf("SearchMaxTotalChars env override = %d, want 16000", cfgEnv.Routing.SearchMaxTotalChars)
	}
}

func TestServerPathCannotShadowHealthEndpoint(t *testing.T) {
	for _, path := range []string{"", "healthz", "/healthz", "/healthz/", " /mcp ", "/mcp?x=1", "/mcp#frag", "/mcp/{bad"} {
		cfg := Default()
		cfg.Server.Path = path
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "server.path") {
			t.Errorf("path %q should be rejected, got %v", path, err)
		}
	}
}
