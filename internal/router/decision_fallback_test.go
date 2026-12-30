package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
)

func TestDecisionRouterFastFailoverCrossProtocolFallbackShortCache(t *testing.T) {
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
		PrimaryFailureThreshold: 1,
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

	// A fallback result is cached only for a short TTL; the identical query
	// should avoid a second primary + fallback call while that entry is fresh.
	resp2, err := r.Search(context.Background(), provider.SearchRequest{Query: "could you explain golang context cancel best practices", Explain: true})
	if err != nil {
		t.Fatalf("Search 2 failed: %v", err)
	}
	if resp2.Provider != "tavily" || resp2.Trace == nil || resp2.Trace.Decision == nil || !resp2.Trace.Decision.Cached || !resp2.Trace.Decision.UsedFallbackModel {
		t.Fatalf("expected cached fallback decision, got resp=%+v trace=%+v", resp2, resp2.Trace)
	}
	if resp2.Trace.Decision.Fallback != "" {
		t.Fatalf("cached fallback decision must keep empty Fallback marker, got %q", resp2.Trace.Decision.Fallback)
	}
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected cached fallback without new upstream calls, got %d / %d", primaryCalls.Load(), fallbackCalls.Load())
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

func TestDecisionRouterFallbackCacheExpiresWithPrimaryCooldown(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int64
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if primaryCalls.Add(1) == 1 {
			http.Error(w, "primary unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "primary-model",
			"answers": map[string]any{"provider": map[string]any{"choice": "keenable", "confidence": 0.9}},
		})
	}))
	defer primarySrv.Close()
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "fallback-model",
			"choices": []map[string]any{{"message": map[string]string{"content": "{\"provider\":\"tavily\",\"confidence\":0.9}"}}},
		})
	}))
	defer fallbackSrv.Close()

	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	cfg := config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		Model:                   "primary-model",
		Timeout:                 time.Second,
		CacheTTL:                5 * time.Minute,
		MinConfidence:           0.55,
		PrimaryFailureThreshold: 1,
		PrimaryCooldown:         10 * time.Second,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			Model:    "fallback-model",
			Timeout:  time.Second,
		},
	}
	dr := newDecisionRouter(cfg, "", func() time.Time { return now })
	req := provider.SearchRequest{Query: "cooldown cache probe"}
	res1, tr1 := dr.Decide(context.Background(), req, query.Hints{}, []string{"keenable", "tavily"})
	if res1 == nil || tr1 == nil || !tr1.UsedFallbackModel || tr1.Fallback != "" {
		t.Fatalf("first fallback decision trace = %+v result=%+v", tr1, res1)
	}
	res2, tr2 := dr.Decide(context.Background(), req, query.Hints{}, []string{"keenable", "tavily"})
	if res2 == nil || tr2 == nil || !tr2.Cached || !tr2.UsedFallbackModel || tr2.Fallback != "" {
		t.Fatalf("cached fallback decision trace = %+v result=%+v", tr2, res2)
	}
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("unexpected calls before cooldown expiry: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// At the exact cooldown deadline the fallback cache must be expired so the primary half-open probe runs.
	now = now.Add(10 * time.Second)
	res3, tr3 := dr.Decide(context.Background(), req, query.Hints{}, []string{"keenable", "tavily"})
	if res3 == nil || res3.Provider != "keenable" || tr3 == nil || tr3.UsedFallbackModel || tr3.Cached {
		t.Fatalf("primary probe was hidden by fallback cache: result=%+v trace=%+v", res3, tr3)
	}
	if primaryCalls.Load() != 2 || fallbackCalls.Load() != 1 {
		t.Fatalf("unexpected calls after cooldown expiry: primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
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

func TestDecisionRouterGeminiDecisionsFailoverAndEndpoints(t *testing.T) {
	// 1. Verify endpoint resolution & auth header selection (Google AI Studio vs new-api gateway).
	if got := resolveGeminiDecisionsEndpoint("https://generativelanguage.googleapis.com"); got != "https://generativelanguage.googleapis.com/v1beta/decisions" {
		t.Fatalf("unexpected gemini endpoint: %q", got)
	}
	if got := resolveGeminiDecisionsEndpoint("http://127.0.0.1:3000/v1beta"); got != "http://127.0.0.1:3000/v1beta/decisions" {
		t.Fatalf("unexpected v1beta gemini endpoint: %q", got)
	}
	if got := resolveOpenAIEndpoint("https://generativelanguage.googleapis.com/v1beta/openai"); got != "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions" {
		t.Fatalf("unexpected Google AI Studio openai endpoint: %q", got)
	}

	reqAIStudio, _ := http.NewRequest(http.MethodPost, "https://generativelanguage.googleapis.com/v1beta/decisions", nil)
	applyDecisionAuthHeader(reqAIStudio, decisionEndpoint{protocol: "gemini", baseURL: "https://generativelanguage.googleapis.com", apiKey: "AIza-test"})
	if reqAIStudio.Header.Get("x-goog-api-key") != "AIza-test" || reqAIStudio.Header.Get("Authorization") != "" {
		t.Fatalf("expected x-goog-api-key for Google AI Studio, got headers=%v", reqAIStudio.Header)
	}

	reqGateway, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:3000/v1beta/decisions", nil)
	applyDecisionAuthHeader(reqGateway, decisionEndpoint{protocol: "gemini", baseURL: "http://127.0.0.1:3000", apiKey: "sk-newapi"})
	if reqGateway.Header.Get("Authorization") != "Bearer sk-newapi" || reqGateway.Header.Get("x-goog-api-key") != "" {
		t.Fatalf("expected Bearer auth for new-api gateway, got headers=%v", reqGateway.Header)
	}

	// 2. End-to-end systemone primary 500 -> gemini fallback (/v1beta/decisions).
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "drex down", http.StatusInternalServerError)
	}))
	defer primarySrv.Close()

	var gotPath, gotAuth string
	var gotBody map[string]any
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"provider": map[string]any{
					"type":       "choice",
					"choice":     "zhihu",
					"confidence": 0.78,
					"probabilities": map[string]float64{
						"zhihu":    0.78,
						"keenable": 0.22,
					},
				},
				"use_fused": map[string]any{"type": "noul", "noul": 0.12},
				"is_fresh":  map[string]any{"type": "noul", "noul": 0.85},
			},
			"usage": map[string]int{"total_input_tokens": 120, "total_output_tokens": 0},
		})
	}))
	defer geminiSrv.Close()

	cfg := config.Default()
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchOrder = []string{"keenable", "zhihu"}
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:       true,
		Protocol:      "systemone",
		BaseURL:       primarySrv.URL,
		Model:         "drex-latest",
		Timeout:       time.Second,
		MinConfidence: 0.55,
		AllowStrategy: true,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "gemini_decisions",
			BaseURL:  geminiSrv.URL,
			APIKey:   "sk-gw-key",
			Model:    "gemini-decision-1",
			Timeout:  time.Second,
		},
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "k", URL: "https://k.example"}}}, nil
	}}
	zh := &stubProvider{name: "zhihu", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "zhihu", Query: req.Query, Results: []provider.SearchResult{{Title: "z", URL: "https://zhihu.com/q/1"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{k, zh}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "最新 AI 搜索方案评价如何", Explain: true})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if resp.Provider != "zhihu" {
		t.Fatalf("expected gemini fallback to pick zhihu, got %q trace=%+v", resp.Provider, resp.Trace)
	}
	if gotPath != "/v1beta/decisions" || gotAuth != "Bearer sk-gw-key" {
		t.Fatalf("unexpected gemini request: path=%q auth=%q", gotPath, gotAuth)
	}
	if gotBody["input"] != "最新 AI 搜索方案评价如何" || gotBody["model"] != "gemini-decision-1" {
		t.Fatalf("expected input+model in gemini payload, got %+v", gotBody)
	}
	if _, hasState := gotBody["state"]; hasState {
		t.Fatalf("gemini payload must use input, not state: %+v", gotBody)
	}
	dec := resp.Trace.Decision
	if dec == nil || !dec.UsedFallbackModel || dec.Protocol != "gemini" || dec.Model != "gemini-decision-1" || !dec.Fresh {
		t.Fatalf("unexpected gemini decision trace: %+v", dec)
	}
}

func TestDecisionRouterCallerCancellationDoesNotTripCooldown(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 "http://127.0.0.1:1",
		Model:                   "drex-latest",
		Timeout:                 time.Second,
		PrimaryFailureThreshold: 1,
		PrimaryCooldown:         5 * time.Minute,
	}
	r := NewWithProviders(cfg, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, trace := r.decisionRouter.Decide(ctx, provider.SearchRequest{Query: "cancelled"}, query.Hints{}, []string{"keenable", "tavily"})
	if trace == nil || trace.Fallback == "" {
		t.Fatalf("expected cancellation fallback trace, got %+v", trace)
	}
	if r.decisionRouter.Status().PrimaryCoolingDown {
		t.Fatal("caller cancellation must not trip primary cooldown")
	}
}

func TestDecisionRouterStatusRedactsURLCredentials(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:  true,
		Protocol: "gemini",
		BaseURL:  "https://user:prim-pass@gateway.example/v1beta?key=prim-query-secret",
		APIKey:   "prim-header-secret",
		Model:    "gemini-decision-1",
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  "https://fbuser:fb-pass@api.example/v1?api_key=fb-query-secret",
			APIKey:   "fb-header-secret",
			Model:    "Qwen/Qwen2.5-7B-Instruct",
		},
	}
	dr := newDecisionRouter(cfg.Routing.DecisionRouter, "direct", time.Now)
	st := dr.Status()
	raw, _ := json.Marshal(st)
	for _, secret := range []string{"prim-pass", "prim-query-secret", "prim-header-secret", "fb-pass", "fb-query-secret", "fb-header-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("status leaked secret %q: %s", secret, string(raw))
		}
	}
	if st.BaseURL != "https://gateway.example/v1beta" || st.FallbackBaseURL != "https://api.example/v1" {
		t.Fatalf("unexpected redacted URLs: primary=%q fallback=%q", st.BaseURL, st.FallbackBaseURL)
	}
}

func TestDecisionRouterHTTP400DoesNotTripCooldownAndNoFallbackCooldownSkipsPrimary(t *testing.T) {
	var calls atomic.Int64
	var status atomic.Int32
	status.Store(http.StatusBadRequest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "err", int(status.Load()))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	dr := newDecisionRouter(config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 srv.URL,
		Model:                   "drex-latest",
		Timeout:                 time.Second,
		PrimaryFailureThreshold: 1,
		PrimaryCooldown:         5 * time.Minute,
	}, "direct", func() time.Time { return now })

	// 1. HTTP 400 (request/safety error) must NOT trip primary cooldown.
	_, tr := dr.Decide(context.Background(), provider.SearchRequest{Query: "bad input"}, query.Hints{}, []string{"keenable", "tavily"})
	if tr == nil || !strings.Contains(tr.Fallback, "400") || dr.Status().PrimaryCoolingDown {
		t.Fatalf("HTTP 400 must not trip cooldown: trace=%+v cooling=%v", tr, dr.Status().PrimaryCoolingDown)
	}

	// 2. HTTP 503 trips cooldown; even with no fallback model, next call skips primary -> local 0ms rules.
	status.Store(http.StatusServiceUnavailable)
	_, _ = dr.Decide(context.Background(), provider.SearchRequest{Query: "outage"}, query.Hints{}, []string{"keenable", "tavily"})
	if !dr.Status().PrimaryCoolingDown {
		t.Fatal("expected HTTP 503 to trip primary cooldown")
	}
	before := calls.Load()
	_, tr2 := dr.Decide(context.Background(), provider.SearchRequest{Query: "during cooldown"}, query.Hints{}, []string{"keenable", "tavily"})
	if calls.Load() != before || tr2 == nil || tr2.Fallback != "primary_cooldown" {
		t.Fatalf("expected primary skipped during cooldown without fallback: delta=%d trace=%+v", calls.Load()-before, tr2)
	}
}

func TestDecisionRouterHalfOpenAllowsOnlySingleConcurrentProbe(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int64
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	siblingHit := make(chan struct{}, 10)
	var failFirst atomic.Bool
	failFirst.Store(true)

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := primaryCalls.Add(1)
		if failFirst.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if n == 2 {
			close(probeEntered)
			<-releaseProbe
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "drex-latest",
			"answers": map[string]any{"provider": map[string]any{"choice": "keenable", "confidence": 0.9}},
		})
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		if !failFirst.Load() {
			siblingHit <- struct{}{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "Qwen/Qwen2.5-7B-Instruct",
			"choices": []map[string]any{{"message": map[string]string{"content": `{"provider":"tavily","confidence":0.85}`}}},
		})
	}))
	defer fallbackSrv.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	dr := newDecisionRouter(config.DecisionRouterConfig{
		Enabled:                 true,
		Protocol:                "systemone",
		BaseURL:                 primarySrv.URL,
		Model:                   "drex-latest",
		Timeout:                 2 * time.Second,
		PrimaryFailureThreshold: 1,
		PrimaryCooldown:         5 * time.Minute,
		Fallback: config.DecisionRouterFallbackConfig{
			Protocol: "openai",
			BaseURL:  fallbackSrv.URL,
			Model:    "Qwen/Qwen2.5-7B-Instruct",
			Timeout:  2 * time.Second,
		},
	}, "direct", clock)

	// Trip cooldown.
	_, _ = dr.Decide(context.Background(), provider.SearchRequest{Query: "trip"}, query.Hints{}, []string{"keenable", "tavily"})
	failFirst.Store(false)
	nowMu.Lock()
	now = now.Add(6 * time.Minute)
	nowMu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = dr.Decide(context.Background(), provider.SearchRequest{Query: "probe-1"}, query.Hints{}, []string{"keenable", "tavily"})
	}()
	<-probeEntered

	// While the single half-open probe is in flight, concurrent callers must bypass primary and hit fallback.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, tr := dr.Decide(context.Background(), provider.SearchRequest{Query: "sibling"}, query.Hints{}, []string{"keenable", "tavily"})
			if res == nil || res.Provider != "tavily" || tr == nil || !tr.UsedFallbackModel {
				t.Errorf("sibling %d expected fallback during half-open probe, got res=%+v tr=%+v", idx, res, tr)
			}
		}(i)
	}
	for i := 0; i < 3; i++ {
		<-siblingHit
	}
	close(releaseProbe)
	wg.Wait()

	if primaryCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 primary calls (1 trip + 1 single half-open probe), got %d", primaryCalls.Load())
	}
	if fallbackCalls.Load() < 4 {
		t.Fatalf("expected fallback calls for initial failover + 3 siblings, got %d", fallbackCalls.Load())
	}
}
