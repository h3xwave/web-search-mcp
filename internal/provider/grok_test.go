package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestGrokProtocolResolution(t *testing.T) {
	g1 := NewGrok(config.GrokConfig{Enabled: true, Protocol: "auto", BaseURL: "https://api.x.ai", Model: "grok-4", APIKeys: []string{"k1"}}, http.DefaultClient, time.Hour)
	if got := g1.effectiveProtocol(); got != "responses" {
		t.Fatalf("api.x.ai auto protocol = %q, want responses", got)
	}
	if ep := g1.resolveEndpoint("responses"); ep != "https://api.x.ai/v1/responses" {
		t.Fatalf("responses endpoint = %q", ep)
	}

	g2 := NewGrok(config.GrokConfig{Enabled: true, Protocol: "auto", BaseURL: "http://127.0.0.1:8000", Model: "grok-4", APIKeys: []string{"k1"}}, http.DefaultClient, time.Hour)
	if got := g2.effectiveProtocol(); got != "chat" {
		t.Fatalf("custom relay auto protocol = %q, want chat", got)
	}
	if ep := g2.resolveEndpoint("chat"); ep != "http://127.0.0.1:8000/v1/chat/completions" {
		t.Fatalf("chat endpoint = %q", ep)
	}

	g3 := NewGrok(config.GrokConfig{Enabled: true, Protocol: "chat", BaseURL: "http://127.0.0.1:3000/v1", Model: "grok-4", APIKeys: []string{"k1"}}, http.DefaultClient, time.Hour)
	if ep := g3.resolveEndpoint("chat"); ep != "http://127.0.0.1:3000/v1/chat/completions" {
		t.Fatalf("/v1 chat endpoint should not double /v1: %q", ep)
	}

	g4 := NewGrok(config.GrokConfig{Enabled: true, Protocol: "auto", BaseURL: "https://api.x.ai/v1/chat/completions", Model: "grok-4", APIKeys: []string{"k1"}}, http.DefaultClient, time.Hour)
	if got := g4.effectiveProtocol(); got != "chat" {
		t.Fatalf("explicit /v1/chat/completions on api.x.ai should resolve to chat, got %q", got)
	}
	if ep := g4.resolveEndpoint(g4.effectiveProtocol()); ep != "https://api.x.ai/v1/chat/completions" {
		t.Fatalf("chat endpoint on api.x.ai = %q", ep)
	}

	longUTF8 := "https://example.com/" + strings.Repeat("中文路径", 25)
	if title := grokFallbackTitle(longUTF8); !strings.HasSuffix(title, "...") || strings.ContainsRune(title, '\uFFFD') {
		t.Fatalf("grokFallbackTitle corrupted UTF-8 path: %q", title)
	}
}

func TestGrokResponsesSearchExtractsWebAndXCitations(t *testing.T) {
	var seenPath string
	var seenTools []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		var reqBody struct {
			Tools []map[string]string `json:"tools"`
		}
		_ = json.Unmarshal(raw, &reqBody)
		seenTools = reqBody.Tools

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output": [
				{
					"type": "message",
					"content": [{
						"type": "output_text",
						"text": "xAI announced updates on X [Official Post](https://x.com/xai/status/123456) and [Docs](https://docs.x.ai/release).",
						"annotations": [
							{"type": "url_citation", "url": "https://x.com/xai/status/123456", "title": "xAI Release Tweet"}
						]
					}]
				},
				{
					"type": "web_search_call",
					"action": {
						"sources": [
							{"url": "https://docs.x.ai/release", "title": "xAI Release Notes", "snippet": "Detailed changelog."}
						]
					}
				}
			]
		}`))
	}))
	defer srv.Close()

	g := NewGrok(config.GrokConfig{
		Enabled:  true,
		Protocol: "responses",
		BaseURL:  srv.URL,
		Model:    "grok-4",
		APIKeys:  []string{"xai-test-key"},
	}, srv.Client(), time.Hour)

	resp, err := g.Search(context.Background(), SearchRequest{Query: "xAI latest update on twitter", Count: 5})
	if err != nil {
		t.Fatalf("Grok Responses search failed: %v", err)
	}
	if seenPath != "/v1/responses" {
		t.Fatalf("path = %q, want /v1/responses", seenPath)
	}
	if len(seenTools) != 2 || seenTools[0]["type"] != "web_search" || seenTools[1]["type"] != "x_search" {
		t.Fatalf("expected web_search + x_search tools, got %+v", seenTools)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 deduplicated results, got %d: %+v", len(resp.Results), resp.Results)
	}
	if resp.Results[0].URL != "https://x.com/xai/status/123456" || resp.Results[0].Title != "xAI Release Tweet" || !strings.Contains(resp.Results[0].Meta, "X/Twitter") {
		t.Fatalf("unexpected lead X result: %+v", resp.Results[0])
	}
	if resp.Results[1].URL != "https://docs.x.ai/release" || resp.Results[1].Snippet != "Detailed changelog." {
		t.Fatalf("unexpected second result: %+v", resp.Results[1])
	}
}

func TestGrokChatSearchDomainFiltersAndSummaryFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "no-urls") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Direct factual answer without citations."}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"choices":[{"message":{"content":"See [Allowed](https://x.com/dev/status/1) and [Blocked](https://spam.example/post)."}}],
			"citations":["https://x.com/dev/status/1","https://spam.example/post"]
		}`))
	}))
	defer srv.Close()

	g := NewGrok(config.GrokConfig{
		Enabled:  true,
		Protocol: "chat",
		BaseURL:  srv.URL,
		Model:    "grok-4",
		APIKeys:  []string{"sk-relay-key"},
	}, srv.Client(), time.Hour)

	resp, err := g.Search(context.Background(), SearchRequest{
		Query:          "dev post",
		AllowedDomains: []string{"x.com"},
		BlockedDomains: []string{"spam.example"},
		Count:          5,
	})
	if err != nil {
		t.Fatalf("Grok chat search failed: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://x.com/dev/status/1" {
		t.Fatalf("domain filtering failed: %+v", resp.Results)
	}

	// Summary-only fallback when no URLs are returned and no allowed_domains lock is active.
	sumResp, err := g.Search(context.Background(), SearchRequest{Query: "no-urls query", Count: 3})
	if err != nil {
		t.Fatalf("Grok summary-only fallback failed: %v", err)
	}
	if len(sumResp.Results) != 1 || !strings.Contains(sumResp.Results[0].Snippet, "Direct factual answer") {
		t.Fatalf("unexpected summary-only response: %+v", sumResp.Results)
	}
}

func TestGrokBlockedDomainsDisableSummaryFallback(t *testing.T) {
	answer := "The blocked answer cites https://spam.example/post but no allowed source."
	results := buildGrokSearchResults(
		SearchRequest{Query: "blocked", BlockedDomains: []string{"spam.example"}},
		answer,
		[]grokCitation{{URL: "https://spam.example/post", Title: "Blocked"}},
		3,
	)
	if len(results) != 0 {
		t.Fatalf("blocked-only citations must not produce summary fallback: %+v", results)
	}
}

func TestGrokCancelDoesNotCoolKeys(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	g := NewGrok(config.GrokConfig{
		Enabled:  true,
		Protocol: "chat",
		BaseURL:  srv.URL,
		Model:    "grok-4",
		APIKeys:  []string{"k1", "k2"},
	}, srv.Client(), time.Hour)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := g.Search(ctx, SearchRequest{Query: "slow query"})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	healthy, total, _ := g.Headroom()
	if healthy != 2 || total != 2 {
		t.Fatalf("caller cancel must not cool Grok keys: healthy=%d total=%d", healthy, total)
	}
}
