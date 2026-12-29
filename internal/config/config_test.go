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
	if got, want := strings.Join(cfg.Routing.SearchOrder, ","), "keenable,tavily,zhihu_global"; got != want {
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
