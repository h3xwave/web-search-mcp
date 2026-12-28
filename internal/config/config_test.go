package config

import (
	"os"
	"path/filepath"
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
