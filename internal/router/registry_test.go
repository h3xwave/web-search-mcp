package router

import (
	"strings"
	"testing"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestRouterUsesRegisteredProviderNamesInErrors(t *testing.T) {
	cfg := config.Default()
	searcher := &stubProvider{name: "custom-search", configured: true}
	fetcher := &stubProvider{name: "custom-fetch", configured: true}
	r := NewWithProviders(cfg, []provider.Searcher{searcher}, []provider.Fetcher{fetcher})

	if _, err := r.resolveSearchChain("missing-search"); err == nil ||
		!strings.Contains(err.Error(), "available: custom-search") {
		t.Fatalf("expected dynamic search provider list, got %v", err)
	}
	if _, err := r.resolveFetchChain("missing-fetch"); err == nil ||
		!strings.Contains(err.Error(), "available: custom-fetch") {
		t.Fatalf("expected dynamic fetch provider list, got %v", err)
	}

	searchChain, err := r.resolveSearchChain("custom-search")
	if err != nil || len(searchChain) != 1 || searchChain[0].Name() != "custom-search" {
		t.Fatalf("custom search provider was not resolvable: chain=%v err=%v", searchChain, err)
	}
	fetchChain, err := r.resolveFetchChain("custom-fetch")
	if err != nil || len(fetchChain) != 1 || fetchChain[0].Name() != "custom-fetch" {
		t.Fatalf("custom fetch provider was not resolvable: chain=%v err=%v", fetchChain, err)
	}
}

func TestDefaultSearchOrderUsesZhihuGlobalAndExplicitZhihuSite(t *testing.T) {
	cfg := config.Default()
	site := &stubProvider{name: "zhihu", configured: true}
	global := &stubProvider{name: "zhihu_global", configured: true}
	r := NewWithProviders(cfg, []provider.Searcher{site, global}, nil)

	chain, err := r.resolveSearchChain("")
	if err != nil {
		t.Fatalf("resolve default chain: %v", err)
	}
	if len(chain) != 1 || chain[0].Name() != "zhihu_global" {
		t.Fatalf("default chain = %v, want only zhihu_global (site search stays opt-in to avoid surprise cost)", chain)
	}

	siteChain, err := r.resolveSearchChain("zhihu")
	if err != nil || len(siteChain) != 1 || siteChain[0].Name() != "zhihu" {
		t.Fatalf("explicit zhihu site provider chain=%v err=%v", siteChain, err)
	}
}
