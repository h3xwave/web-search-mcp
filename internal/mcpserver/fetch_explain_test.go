package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/router"
)

type stubFetchProvider struct {
	name    string
	fetchFn func(context.Context, provider.FetchRequest) (*provider.FetchResponse, error)
}

func (s *stubFetchProvider) Name() string     { return s.name }
func (s *stubFetchProvider) Configured() bool { return true }
func (s *stubFetchProvider) Status() provider.ProviderStatus {
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: true, Supports: []string{"fetch"}}
}
func (s *stubFetchProvider) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return s.fetchFn(ctx, req)
}

func TestHandleWebFetchExplainFlagOutputsRoutingTrace(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.FetchOrder = []string{"keenable", "jina"}

	p1 := &stubFetchProvider{
		name: "keenable",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return &provider.FetchResponse{Provider: "keenable", URL: req.URL, Title: "安全验证", Content: "请完成安全验证"}, nil
		},
	}
	p2 := &stubFetchProvider{
		name: "jina",
		fetchFn: func(_ context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
			return &provider.FetchResponse{Provider: "jina", KeyHint: "jina_…9999", URL: req.URL, Title: "Docs", Content: "Real body"}, nil
		},
	}

	r := router.NewWithProviders(cfg, nil, []provider.Fetcher{p1, p2})
	s := New(cfg, r)

	res1, _, err := s.handleWebFetch(context.Background(), nil, webFetchInput{URL: "https://example.com/doc", Explain: false})
	if err != nil || res1.IsError {
		t.Fatalf("handleWebFetch(explain=false) err=%v res=%+v", err, res1)
	}
	txt1 := res1.Content[0].(*mcp.TextContent).Text
	if strings.Contains(txt1, "Routing-Trace:") {
		t.Fatalf("did not expect Routing-Trace when explain=false: %s", txt1)
	}

	res2, _, err := s.handleWebFetch(context.Background(), nil, webFetchInput{URL: "https://example.com/doc", Explain: true})
	if err != nil || res2.IsError {
		t.Fatalf("handleWebFetch(explain=true) err=%v res=%+v", err, res2)
	}
	txt2 := res2.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt2, "Routing-Trace:") || !strings.Contains(txt2, `"provider":"keenable"`) || !strings.Contains(txt2, `"cached":true`) {
		t.Fatalf("expected Routing-Trace with failover attempt and cached=true: %s", txt2)
	}
}
