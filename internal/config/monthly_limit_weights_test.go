package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMonthlyLimitAndChineseWeightsConfigLoadAndValidate(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlBody := `
routing:
  chinese_weights:
    YuanBao: 50
    zhihu_global: 50
providers:
  doubao:
    enabled: true
    api_keys: ["db-1"]
    monthly_limit: 497
  yuanbao:
    enabled: true
    api_keys: ["yb-1"]
    monthly_limit: 1997
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Providers.Doubao.MonthlyLimit != 497 {
		t.Fatalf("Doubao.MonthlyLimit = %d, want 497", cfg.Providers.Doubao.MonthlyLimit)
	}
	if cfg.Providers.Yuanbao.MonthlyLimit != 1997 {
		t.Fatalf("Yuanbao.MonthlyLimit = %d, want 1997", cfg.Providers.Yuanbao.MonthlyLimit)
	}
	if cfg.Routing.ChineseWeights["yuanbao"] != 50 || cfg.Routing.ChineseWeights["zhihu_global"] != 50 {
		t.Fatalf("normalized ChineseWeights = %+v", cfg.Routing.ChineseWeights)
	}

	// Default config must keep monthly limits disabled (0).
	def := Default()
	if def.Providers.Doubao.MonthlyLimit != 0 || def.Providers.Yuanbao.MonthlyLimit != 0 {
		t.Fatalf("default monthly limits should be 0, got doubao=%d yuanbao=%d", def.Providers.Doubao.MonthlyLimit, def.Providers.Yuanbao.MonthlyLimit)
	}
}

func TestMonthlyLimitEnvOverridesAndValidationErrors(t *testing.T) {
	t.Setenv("DOUBAO_MONTHLY_LIMIT", "300")
	t.Setenv("YUANBAO_MONTHLY_LIMIT", "1500")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("providers:\n  doubao:\n    enabled: true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Providers.Doubao.MonthlyLimit != 300 || cfg.Providers.Yuanbao.MonthlyLimit != 1500 {
		t.Fatalf("env overrides = doubao:%d yuanbao:%d", cfg.Providers.Doubao.MonthlyLimit, cfg.Providers.Yuanbao.MonthlyLimit)
	}

	bad := Default()
	bad.Providers.Doubao.MonthlyLimit = -1
	bad.Providers.Yuanbao.MonthlyLimit = -5
	bad.Routing.ChineseWeights = map[string]int{
		"unknown_engine": 10,
		"yuanbao":        0,
	}
	err = bad.Validate()
	if err == nil {
		t.Fatal("expected Validate() error for negative limits and invalid chinese_weights")
	}
	msg := err.Error()
	for _, want := range []string{"providers.doubao.monthly_limit", "providers.yuanbao.monthly_limit", "unknown search provider in routing.chinese_weights", "routing.chinese_weights[\"yuanbao\"]"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Validate() error %q missing %q", msg, want)
		}
	}
}
