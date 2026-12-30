package config

import (
	"slices"
	"testing"
)

func TestRoutingImageSearchOrderValidationAndEnv(t *testing.T) {
	cfg := Default()
	cfg.Routing.ImageSearchOrder = []string{"firecrawl", "tavily", "doubao", "searxng", "duck"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid image_search_order, got %v", err)
	}

	bad := Default()
	bad.Routing.ImageSearchOrder = []string{"keenable"}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid image_search_order provider to fail validation")
	}

	t.Setenv("WEB_SEARCH_MCP_IMAGE_SEARCH_ORDER", "Firecrawl, Tavily, firecrawl, duck")
	loaded, err := Load("")
	if err != nil {
		t.Fatalf("Load with env failed: %v", err)
	}
	want := []string{"firecrawl", "tavily", "duck"}
	if !slices.Equal(loaded.Routing.ImageSearchOrder, want) {
		t.Fatalf("ImageSearchOrder = %v, want %v", loaded.Routing.ImageSearchOrder, want)
	}
}
