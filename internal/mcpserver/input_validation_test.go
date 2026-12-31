package mcpserver

import (
	"math"
	"strings"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestInputValidationRejectsOutOfRangeValues(t *testing.T) {
	cfg := config.Default()
	if err := validateWebSearchInput(webSearchInput{Count: 21}, cfg); err == nil {
		t.Fatal("expected web_search count validation error")
	}
	if err := validateImageSearchInput(imageSearchInput{SafeSearch: "unsafe"}); err == nil {
		t.Fatal("expected image safe_search validation error")
	}
	if err := validateWebFetchInput(webFetchInput{MaxAgeHours: func() *float64 { v := 721.0; return &v }()}, cfg); err == nil {
		t.Fatal("expected web_fetch max_age_hours validation error")
	}
}

func TestInputValidationAllowsOmittedOptionalValues(t *testing.T) {
	cfg := config.Default()
	if err := validateWebSearchInput(webSearchInput{}, cfg); err != nil {
		t.Fatalf("unexpected web_search validation error: %v", err)
	}
	if err := validateWebFetchInput(webFetchInput{}, cfg); err != nil {
		t.Fatalf("unexpected web_fetch validation error: %v", err)
	}
}

func TestInputValidationReportsEnumField(t *testing.T) {
	err := validateWebSearchInput(webSearchInput{SearchContextSize: "huge"}, config.Default())
	if err == nil || !strings.Contains(err.Error(), "search_context_size") {
		t.Fatalf("expected field-specific enum error, got %v", err)
	}
}

func TestInputValidationRejectsNaNAndCountsRunes(t *testing.T) {
	cfg := config.Default()
	nan := math.NaN()
	if err := validateWebFetchInput(webFetchInput{MaxAgeHours: &nan}, cfg); err == nil {
		t.Fatal("expected NaN max_age_hours validation error")
	}
	if err := validateWebSearchInput(webSearchInput{TimeRange: "d"}, cfg); err != nil {
		t.Fatalf("legacy time_range abbreviation rejected: %v", err)
	}
	if err := validateWebReadInput(webReadInput{URL: "https://example.com", Focus: strings.Repeat("中", 2000)}, cfg); err != nil {
		t.Fatalf("2000-rune focus rejected: %v", err)
	}
	cfg.Fetch.MaxCharsLimit = 0
	if err := validateWebReadInput(webReadInput{URL: "https://example.com", MaxChars: 100000}, cfg); err != nil {
		t.Fatalf("zero max_chars limit should not reject explicit value: %v", err)
	}
}
