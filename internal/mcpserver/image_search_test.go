package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/router"
)

type stubImageOnlyProvider struct {
	name string
}

func (s *stubImageOnlyProvider) Name() string     { return s.name }
func (s *stubImageOnlyProvider) Configured() bool { return true }
func (s *stubImageOnlyProvider) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: true, Supports: []string{"search", "image_search"}}
}
func (s *stubImageOnlyProvider) Search(context.Context, provider.SearchRequest) (*provider.SearchResponse, error) {
	return &provider.SearchResponse{Provider: s.name}, nil
}
func (s *stubImageOnlyProvider) SearchImages(_ context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
	return &provider.ImageSearchResponse{
		Provider: s.name,
		Query:    req.Query,
		Results:  []provider.ImageResult{{Title: "Img", ImageURL: "https://img.example/a.png"}},
	}, nil
}

func TestHandleImageSearchExplainFlagControlsTrace(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.ImageSearchOrder = []string{"firecrawl"}
	r := router.NewWithProviders(cfg, []provider.Searcher{&stubImageOnlyProvider{name: "firecrawl"}}, nil)
	s := New(cfg, r)

	res1, _, err := s.handleImageSearch(context.Background(), nil, imageSearchInput{Query: "gopher", Explain: false})
	if err != nil || res1.IsError {
		t.Fatalf("handleImageSearch(explain=false) failed: err=%v res=%+v", err, res1)
	}
	var out1 provider.ImageSearchResponse
	txt1 := res1.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(txt1), &out1); err != nil {
		t.Fatalf("unmarshal response 1: %v", err)
	}
	if out1.Trace != nil {
		t.Fatalf("expected nil Trace when explain=false, got %+v", out1.Trace)
	}

	res2, _, err := s.handleImageSearch(context.Background(), nil, imageSearchInput{Query: "gopher", Explain: true})
	if err != nil || res2.IsError {
		t.Fatalf("handleImageSearch(explain=true) failed: err=%v res=%+v", err, res2)
	}
	var out2 provider.ImageSearchResponse
	txt2 := res2.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(txt2), &out2); err != nil {
		t.Fatalf("unmarshal response 2: %v", err)
	}
	if out2.Trace == nil || !out2.Cached || !out2.Trace.Cached {
		t.Fatalf("expected cached Trace when explain=true, got %+v", out2)
	}
}
