package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
