package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

func TestDecisionRouterFastFailoverCrossProtocolAndCache(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int64

	// Primary (systemone) fails fast with HTTP 503.
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer primarySrv.Close()

	// Fallback (openai) returns a valid routing JSON.
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer fb-secret-key" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "Qwen/Qwen2.5-7B-Instruct",
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"content": `{"provider":"tavily","confidence":0.86,"strategy":"single","rewritten_query":"golang context cancel best practices","time_range":"","fresh":false}`,
					},
				},
			},
		})
	}))
	defer fallbackSrv.Close()

	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.SearchCacheTTL = 0 // disable search cache so we test decision cache directly
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		APIKey:                  "prim-secret-key",
		Model:                   "drex-latest",
		Timeout:                 time.Second,
		CacheTTL:                5 * time.Minute,
		MinConfidence:           0.55,
		AllowStrategy:           true,
		PrimaryFailureThreshold: 3,
		PrimaryCooldown:         5 * time.Minute,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			APIKey:   "fb-secret-key",
			Model:    "Qwen/Qwen2.5-7B-Instruct",
			Timeout:  time.Second,
		},
	}

	var gotQuery string
	k := &stubProvider{name: "keenable", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "k", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		gotQuery = req.Query
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "t", URL: "https://t.example"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)

	resp1, err := r.Search(context.Background(), provider.SearchRequest{Query: "could you explain golang context cancel best practices", Explain: true})
	if err != nil {
		t.Fatalf("Search 1 failed: %v", err)
	}
	if resp1.Provider != "tavily" || gotQuery != "golang context cancel best practices" {
		t.Fatalf("expected fallback decision tavily + rewrite, got provider=%q query=%q trace=%+v", resp1.Provider, gotQuery, resp1.Trace)
	}
	if resp1.Trace == nil || resp1.Trace.Decision == nil {
		t.Fatalf("expected decision trace")
	}
	dec1 := resp1.Trace.Decision
	if !dec1.UsedFallbackModel || dec1.Protocol != "openai" || dec1.Model != "Qwen/Qwen2.5-7B-Instruct" || dec1.Fallback != "" || !strings.Contains(dec1.PrimaryError, "503") {
		t.Fatalf("unexpected fallback decision trace: %+v", dec1)
	}
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 primary + 1 fallback call, got %d / %d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Second call for same query should hit decision cache without calling primary or fallback.
	resp2, err := r.Search(context.Background(), provider.SearchRequest{Query: "could you explain golang context cancel best practices", Explain: true})
	if err != nil {
		t.Fatalf("Search 2 failed: %v", err)
	}
	if resp2.Provider != "tavily" || resp2.Trace == nil || resp2.Trace.Decision == nil || !resp2.Trace.Decision.Cached || !resp2.Trace.Decision.UsedFallbackModel {
		t.Fatalf("expected cached fallback decision, got resp=%+v trace=%+v", resp2, resp2.Trace)
	}
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected decision cache hit with 0 new calls, got %d / %d", primaryCalls.Load(), fallbackCalls.Load())
	}

	st := r.Status().DecisionRouter
	if st == nil || st.FallbackProtocol != "openai" || st.FallbackModelCalls != 1 || st.FallbackModelApplied != 1 {
		t.Fatalf("unexpected decision router status: %+v", st)
	}
	rawStatus, _ := json.Marshal(st)
	if strings.Contains(string(rawStatus), "secret-key") {
		t.Fatalf("status leaked API key: %s", string(rawStatus))
	}
}

func TestDecisionRouterTimeoutSkipsInlineFallbackAndCooldownRecovers(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int64
	var primaryShouldTimeout atomic.Bool
	primaryShouldTimeout.Store(true)

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		if primaryShouldTimeout.Load() {
			time.Sleep(150 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "drex-max-v2.5",
			"answers": map[string]any{
				"provider": map[string]any{"choice": "keenable", "confidence": 0.92},
			},
		})
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "Qwen/Qwen2.5-7B-Instruct",
			"choices": []map[string]any{
				{"message": map[string]string{"content": `{"provider":"tavily","confidence":0.85}`}},
			},
		})
	}))
	defer fallbackSrv.Close()

	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		Model:                   "drex-latest",
		Timeout:                 50 * time.Millisecond,
		CacheTTL:                0,
		MinConfidence:           0.55,
		PrimaryFailureThreshold: 2,
		PrimaryCooldown:         5 * time.Minute,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			Model:    "Qwen/Qwen2.5-7B-Instruct",
			Timeout:  time.Second,
		},
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "k", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "t", URL: "https://t.example"}}}, nil
	}}

	r := NewWithProvidersAndClock(cfg, []provider.Searcher{k, tv}, nil, clock)

	// Calls 1 & 2: primary times out -> must NOT stack fallback call; drops straight to local rules (keenable).
	for i := 1; i <= 2; i++ {
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "timeout probe", Explain: true})
		if err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
		if resp.Provider != "keenable" || resp.Trace.Decision.UsedFallbackModel || resp.Trace.Decision.Fallback == "" {
			t.Fatalf("call %d expected Tier 3 local rules after timeout, got provider=%q dec=%+v", i, resp.Provider, resp.Trace.Decision)
		}
	}
	if primaryCalls.Load() != 2 || fallbackCalls.Load() != 0 {
		t.Fatalf("timeouts must not stack inline fallback: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}
	if !r.Status().DecisionRouter.PrimaryCoolingDown {
		t.Fatalf("expected primary to enter cooldown after 2 consecutive timeouts")
	}

	// Call 3 (within 5m cooldown): skips primary completely and routes straight to fallback (tavily).
	now = now.Add(2 * time.Minute)
	resp3, err := r.Search(context.Background(), provider.SearchRequest{Query: "during cooldown", Explain: true})
	if err != nil {
		t.Fatalf("call 3 failed: %v", err)
	}
	if resp3.Provider != "tavily" || !resp3.Trace.Decision.UsedFallbackModel || resp3.Trace.Decision.PrimaryError != "primary_cooldown" {
		t.Fatalf("call 3 expected direct fallback during cooldown, got provider=%q dec=%+v", resp3.Provider, resp3.Trace.Decision)
	}
	if primaryCalls.Load() != 2 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected primary skipped during cooldown: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Call 4 (after cooldown expires, primary healthy again): probes primary and recovers.
	primaryShouldTimeout.Store(false)
	now = now.Add(4 * time.Minute) // total +6m > 5m cooldown
	resp4, err := r.Search(context.Background(), provider.SearchRequest{Query: "after recovery", Explain: true})
	if err != nil {
		t.Fatalf("call 4 failed: %v", err)
	}
	if resp4.Provider != "keenable" || resp4.Trace.Decision.UsedFallbackModel || resp4.Trace.Decision.Model != "drex-max-v2.5" {
		t.Fatalf("call 4 expected recovered primary, got provider=%q dec=%+v", resp4.Provider, resp4.Trace.Decision)
	}
	if r.Status().DecisionRouter.PrimaryCoolingDown {
		t.Fatalf("expected cooldown cleared after primary recovery")
	}
	if primaryCalls.Load() != 3 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected 3 primary + 1 fallback calls, got %d / %d", primaryCalls.Load(), fallbackCalls.Load())
	}
}

func TestDecisionRouterHalfOpenProbeReopensCooldownAndTier3Fallback(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int64
	var fallbackDown atomic.Bool

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		http.Error(w, "primary dead", http.StatusBadGateway)
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		if fallbackDown.Load() {
			http.Error(w, "fallback dead", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "Qwen/Qwen2.5-7B-Instruct",
			"choices": []map[string]any{
				{"message": map[string]string{"content": `{"provider":"tavily","confidence":0.88}`}},
			},
		})
	}))
	defer fallbackSrv.Close()

	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		Model:                   "drex-latest",
		Timeout:                 time.Second,
		CacheTTL:                0,
		MinConfidence:           0.55,
		PrimaryFailureThreshold: 1,
		PrimaryCooldown:         5 * time.Minute,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			Model:    "Qwen/Qwen2.5-7B-Instruct",
			Timeout:  time.Second,
		},
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "k", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "t", URL: "https://t.example"}}}, nil
	}}

	r := NewWithProvidersAndClock(cfg, []provider.Searcher{k, tv}, nil, clock)

	// 1st failure trips cooldown (threshold=1) and fails over to fallback.
	if resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "q1", Explain: true}); err != nil || resp.Provider != "tavily" {
		t.Fatalf("q1 expected fallback tavily, got resp=%+v err=%v", resp, err)
	}

	// Expire cooldown: half-open probe hits dead primary, fails over to fallback, and IMMEDIATELY re-opens cooldown.
	now = now.Add(6 * time.Minute)
	if resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "q2", Explain: true}); err != nil || resp.Provider != "tavily" {
		t.Fatalf("q2 expected fallback tavily, got resp=%+v err=%v", resp, err)
	}
	if !r.Status().DecisionRouter.PrimaryCoolingDown {
		t.Fatalf("expected cooldown re-opened after failed half-open probe")
	}

	// Next call while fallback is ALSO down -> skips primary (cooling down), fallback fails -> Tier 3 local rules (keenable).
	fallbackDown.Store(true)
	resp3, err := r.Search(context.Background(), provider.SearchRequest{Query: "q3", Explain: true})
	if err != nil {
		t.Fatalf("q3 must still succeed via Tier 3 local rules, got err=%v", err)
	}
	if resp3.Provider != "keenable" || !resp3.Trace.Decision.UsedFallbackModel || !strings.Contains(resp3.Trace.Decision.Fallback, "502") {
		t.Fatalf("q3 expected Tier 3 local rules after fallback 502, got provider=%q dec=%+v", resp3.Provider, resp3.Trace.Decision)
	}
	if primaryCalls.Load() != 2 || fallbackCalls.Load() != 3 {
		t.Fatalf("expected primary=2 fallback=3, got %d / %d", primaryCalls.Load(), fallbackCalls.Load())
	}
}

func TestDecisionRouterLowConfidenceDoesNotCallFallback(t *testing.T) {
	var fallbackCalls atomic.Int64
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "drex-max-v2.5",
			"answers": map[string]any{
				"provider": map[string]any{"choice": "tavily", "confidence": 0.25},
			},
		})
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer fallbackSrv.Close()

	cfg := config.Default()
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		Model:                   "drex-latest",
		Timeout:                 time.Second,
		MinConfidence:           0.55,
		PrimaryFailureThreshold: 1,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			Model:    "Qwen/Qwen2.5-7B-Instruct",
		},
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "k", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "t", URL: "https://t.example"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "ambiguous query", Explain: true})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if resp.Provider != "keenable" || resp.Trace.Decision.Fallback != "low_confidence" || fallbackCalls.Load() != 0 {
		t.Fatalf("low confidence must not call fallback or cool down primary: provider=%q dec=%+v fbCalls=%d", resp.Provider, resp.Trace.Decision, fallbackCalls.Load())
	}
	if r.Status().DecisionRouter.PrimaryCoolingDown {
		t.Fatalf("low confidence must not trigger primary cooldown")
	}
}
