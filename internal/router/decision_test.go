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

func TestRuleBasedCNENIntentRouting(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "tavily", "zhihu_global"}

	makeStub := func(name string) *stubProvider {
		return &stubProvider{
			name:       name,
			configured: true,
			searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				return &provider.SearchResponse{
					Provider: name,
					Query:    req.Query,
					Results:  []provider.SearchResult{{Title: name + " hit", URL: "https://" + name + ".example/1"}},
				}, nil
			},
		}
	}

	r := NewWithProviders(cfg, []provider.Searcher{makeStub("keenable"), makeStub("tavily"), makeStub("zhihu_global")}, nil)

	// Pure Chinese query promotes zhihu_global ahead of keenable/tavily under adaptive policy.
	zhResp, err := r.Search(context.Background(), provider.SearchRequest{Query: "北京今天限行规定", Explain: true})
	if err != nil {
		t.Fatalf("CN search failed: %v", err)
	}
	if zhResp.Provider != "zhihu_global" {
		t.Fatalf("expected zhihu_global for CN query, got %q (trace=%+v)", zhResp.Provider, zhResp.Trace)
	}
	if zhResp.Trace == nil || zhResp.Trace.Language != "zh" {
		t.Fatalf("expected trace.Language=zh, got %+v", zhResp.Trace)
	}

	// English code/docs query prefers keenable ahead of zhihu_global.
	enResp, err := r.Search(context.Background(), provider.SearchRequest{Query: "golang context cancel leak", Explain: true})
	if err != nil {
		t.Fatalf("EN search failed: %v", err)
	}
	if enResp.Provider != "keenable" {
		t.Fatalf("expected keenable for EN code query, got %q (trace=%+v)", enResp.Provider, enResp.Trace)
	}
	if enResp.Trace == nil || enResp.Trace.Language != "en" {
		t.Fatalf("expected trace.Language=en, got %+v", enResp.Trace)
	}

	// Ordered policy must ignore intent affinity bonuses.
	cfgOrdered := config.Default()
	cfgOrdered.Server.StateFile = ""
	cfgOrdered.Routing.Policy = "ordered"
	cfgOrdered.Routing.SearchCacheTTL = 0
	cfgOrdered.Routing.SearchOrder = []string{"keenable", "zhihu_global"}
	rOrdered := NewWithProviders(cfgOrdered, []provider.Searcher{makeStub("keenable"), makeStub("zhihu_global")}, nil)
	ordResp, err := rOrdered.Search(context.Background(), provider.SearchRequest{Query: "北京今天限行规定"})
	if err != nil || ordResp.Provider != "keenable" {
		t.Fatalf("ordered policy must stay keenable, got %+v err=%v", ordResp, err)
	}
}

func TestDecisionRouterSystemOneRoutesFusesCachesAndBypasses(t *testing.T) {
	var decCalls atomic.Int32
	var mode atomic.Int32 // 0 = pick zhihu, 1 = pick keenable + use_fused

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decCalls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected System One path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-dec-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch mode.Load() {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "drex-max-v2.5",
				"answers": map[string]any{
					"provider": map[string]any{
						"choice":     "tavily",
						"confidence": 0.88,
						"probabilities": map[string]float64{
							"tavily":       0.58,
							"keenable":     0.38,
							"zhihu_global": 0.03,
							"zhihu":        0.01,
						},
					},
					"use_fused": map[string]any{"noul": 0.82},
					"is_fresh":  map[string]any{"noul": 0.10},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "drex-max-v2.5",
				"answers": map[string]any{
					"provider": map[string]any{
						"choice":     "zhihu",
						"confidence": 0.99,
						"probabilities": map[string]float64{
							"zhihu":        0.99,
							"zhihu_global": 0.005,
							"keenable":     0.003,
							"tavily":       0.002,
						},
					},
					"use_fused": map[string]any{"noul": 0.02},
					"is_fresh":  map[string]any{"noul": 0.20},
				},
			})
		}
	}))
	defer decSrv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "tavily", "zhihu_global"} // zhihu deliberately NOT in default search_order
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:       true,
		Protocol:      "systemone",
		BaseURL:       decSrv.URL,
		APIKey:        "test-dec-key",
		Model:         "drex-latest",
		Timeout:       2 * time.Second,
		CacheTTL:      5 * time.Minute,
		MinConfidence: 0.55,
		AllowStrategy: true,
	}

	makeStub := func(name string) *stubProvider {
		return &stubProvider{
			name:       name,
			configured: true,
			searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				return &provider.SearchResponse{
					Provider: name,
					Query:    req.Query,
					Results:  []provider.SearchResult{{Title: name + " hit", URL: "https://" + name + ".example/1"}},
				}, nil
			},
		}
	}

	r := NewWithProviders(cfg, []provider.Searcher{
		makeStub("keenable"),
		makeStub("tavily"),
		makeStub("zhihu_global"),
		makeStub("zhihu"),
	}, nil)

	// 1. Decision model selects zhihu (not in search_order) -> router pulls zhihu to #1.
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "Claude Code 和 Codex 哪个写 Go 更好用", Explain: true})
	if err != nil {
		t.Fatalf("decision-routed search failed: %v", err)
	}
	if resp.Provider != "zhihu" {
		t.Fatalf("expected zhihu from decision model, got %q (trace=%+v)", resp.Provider, resp.Trace)
	}
	if resp.Trace == nil || resp.Trace.Decision == nil || resp.Trace.Decision.Model != "drex-max-v2.5" || resp.Trace.Decision.Cached {
		t.Fatalf("unexpected decision trace: %+v", resp.Trace)
	}
	if decCalls.Load() != 1 {
		t.Fatalf("expected 1 decision HTTP call, got %d", decCalls.Load())
	}

	// 2. Identical query hits decision cache (0 additional HTTP calls to decision model).
	resp2, err := r.Search(context.Background(), provider.SearchRequest{Query: "Claude Code 和 Codex 哪个写 Go 更好用", NoCache: true, Explain: true})
	if err != nil || resp2.Provider != "zhihu" {
		t.Fatalf("cached decision search failed: %+v err=%v", resp2, err)
	}
	if decCalls.Load() != 1 || resp2.Trace == nil || resp2.Trace.Decision == nil || !resp2.Trace.Decision.Cached {
		t.Fatalf("expected cached decision hit, calls=%d trace=%+v", decCalls.Load(), resp2.Trace)
	}

	// 3. use_fused >= 0.70 promotes strategy to fused across top-2 probability-ranked providers (tavily + keenable).
	mode.Store(1)
	fusedResp, err := r.Search(context.Background(), provider.SearchRequest{Query: "compare Go vs Rust async runtimes", Explain: true})
	if err != nil {
		t.Fatalf("fused decision search failed: %v", err)
	}
	if len(fusedResp.FusedProviders) != 2 || fusedResp.Trace == nil || fusedResp.Trace.Strategy != "fused" {
		t.Fatalf("expected decision-promoted fused search, got provider=%q fused=%v trace=%+v", fusedResp.Provider, fusedResp.FusedProviders, fusedResp.Trace)
	}
	if fusedResp.Trace.CandidateOrder[0] != "tavily" || fusedResp.Trace.CandidateOrder[1] != "keenable" {
		t.Fatalf("expected probability-ranked [tavily, keenable], got %v", fusedResp.Trace.CandidateOrder)
	}

	// 4. site: domain-pinned query bypasses decision model completely.
	beforeCalls := decCalls.Load()
	domResp, err := r.Search(context.Background(), provider.SearchRequest{Query: "site:github.com modelcontextprotocol go-sdk", Explain: true})
	if err != nil {
		t.Fatalf("domain-pinned search failed: %v", err)
	}
	if decCalls.Load() != beforeCalls {
		t.Fatalf("expected domain-pinned query to bypass decision model, calls grew %d -> %d", beforeCalls, decCalls.Load())
	}
	if domResp.Trace == nil || domResp.Trace.Decision == nil || domResp.Trace.Decision.Fallback != "domain_pinned" {
		t.Fatalf("expected domain_pinned fallback marker, got %+v", domResp.Trace)
	}

	st := r.Status()
	if st.DecisionRouter == nil || st.DecisionRouter.CacheHits != 1 || st.DecisionRouter.Applied != 3 {
		t.Fatalf("unexpected DecisionRouter status: %+v", st.DecisionRouter)
	}
}

func TestDecisionRouterOpenAIRewriteAndTimeRange(t *testing.T) {
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "qwen-fast",
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": "```json\n{\"provider\":\"tavily\",\"confidence\":0.91,\"strategy\":\"single\",\"rewritten_query\":\"Go 1.25 release notes\",\"time_range\":\"week\",\"fresh\":true}\n```",
				},
			}},
		})
	}))
	defer decSrv.Close()

	var gotReq provider.SearchRequest
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:       true,
		Protocol:      "openai",
		BaseURL:       decSrv.URL,
		Model:         "qwen-fast",
		Timeout:       2 * time.Second,
		CacheTTL:      time.Minute,
		MinConfidence: 0.55,
		AllowStrategy: true,
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable"}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		gotReq = req
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "Go 1.25", URL: "https://go.dev"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "帮我查一下最近刚发的 Go 1.25 有啥新东西", Explain: true})
	if err != nil {
		t.Fatalf("openai decision search failed: %v", err)
	}
	if resp.Provider != "tavily" || gotReq.Query != "Go 1.25 release notes" || gotReq.TimeRange != "week" || gotReq.RecencyDays != 7 {
		t.Fatalf("unexpected rewritten search request: provider=%q gotReq=%+v", resp.Provider, gotReq)
	}
	if resp.Trace == nil || resp.Trace.Decision == nil || resp.Trace.Decision.Rewritten != "Go 1.25 release notes" {
		t.Fatalf("unexpected decision trace: %+v", resp.Trace)
	}
}

func TestDecisionRouterTimeoutAndLowConfidenceFallback(t *testing.T) {
	var mode atomic.Int32 // 0 = timeout, 1 = low confidence
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode.Load() == 0 {
			time.Sleep(250 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "drex-max-v2.5",
			"answers": map[string]any{
				"provider": map[string]any{
					"choice":     "tavily",
					"confidence": 0.40,
				},
			},
		})
	}))
	defer decSrv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:       true,
		Protocol:      "systemone",
		BaseURL:       decSrv.URL,
		Model:         "drex-latest",
		Timeout:       50 * time.Millisecond,
		CacheTTL:      0,
		MinConfidence: 0.60,
	}

	k := &stubProvider{name: "keenable", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "keenable", Results: []provider.SearchResult{{Title: "K", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		return &provider.SearchResponse{Provider: "tavily", Results: []provider.SearchResult{{Title: "T", URL: "https://t.example"}}}, nil
	}}

	r := NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)

	// 1. Timeout silently falls back to local rule routing (keenable).
	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "golang timeout test", Explain: true})
	if err != nil {
		t.Fatalf("search should not fail when decision model times out: %v", err)
	}
	if resp.Provider != "keenable" || resp.Trace == nil || resp.Trace.Decision == nil || resp.Trace.Decision.Fallback == "" {
		t.Fatalf("expected silent fallback to keenable on timeout, got %+v trace=%+v", resp, resp.Trace)
	}

	// 2. Low confidence (< 0.60) also falls back to local rule routing.
	mode.Store(1)
	resp2, err := r.Search(context.Background(), provider.SearchRequest{Query: "golang low confidence", Explain: true})
	if err != nil {
		t.Fatalf("low-confidence search failed: %v", err)
	}
	if resp2.Provider != "keenable" || resp2.Trace == nil || resp2.Trace.Decision == nil || resp2.Trace.Decision.Fallback != "low_confidence" {
		t.Fatalf("expected low_confidence fallback, got %+v trace=%+v", resp2, resp2.Trace)
	}
	if st := r.Status().DecisionRouter; st == nil || st.Fallbacks != 2 {
		t.Fatalf("expected 2 recorded fallbacks, got %+v", st)
	}
}

func TestDecisionRouterConfigValidation(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.DecisionRouter.Enabled = true
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error when decision_router enabled without base_url/model")
	}

	cfg.Routing.DecisionRouter.BaseURL = "http://127.0.0.1:3000"
	cfg.Routing.DecisionRouter.Model = "drex-latest"
	cfg.Routing.DecisionRouter.Protocol = "bogus"
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error on invalid decision_router.protocol")
	}

	cfg.Routing.DecisionRouter.Protocol = "systemone"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid decision_router config rejected: %v", err)
	}
}

func TestApplyDecisionToChainDeterministicOnTie(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	r := NewWithProviders(cfg, nil, nil)

	ruleChain := []provider.Searcher{
		&stubProvider{name: "keenable", configured: true},
		&stubProvider{name: "tavily", configured: true},
	}
	extraA := &stubProvider{name: "alpha", configured: true}
	extraB := &stubProvider{name: "beta", configured: true}
	candProviders := map[string]provider.Searcher{
		"keenable": ruleChain[0],
		"tavily":   ruleChain[1],
		"alpha":    extraA,
		"beta":     extraB,
	}
	candNames := []string{"keenable", "tavily", "alpha", "beta"}
	dec := &DecisionResult{
		Provider: "keenable",
		Probabilities: map[string]float64{
			"keenable": 0.50,
			"alpha":    0.25,
			"beta":     0.25,
			"tavily":   0.25,
		},
	}

	want := []string{"keenable", "tavily", "alpha", "beta"}
	for iter := 0; iter < 50; iter++ {
		gotChain := r.applyDecisionToChain(ruleChain, candProviders, candNames, dec)
		if len(gotChain) != len(want) {
			t.Fatalf("iter %d len=%d want=%d", iter, len(gotChain), len(want))
		}
		for i, name := range want {
			if gotChain[i].Name() != name {
				t.Fatalf("iter %d non-deterministic tie order at %d: got %q, want %q", iter, i, gotChain[i].Name(), name)
			}
		}
	}
}

func TestDecisionRouterValidatesBoundsEnumsAndRewriteSafety(t *testing.T) {
	var respPayload atomic.Value
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(respPayload.Load().(string)))
	}))
	defer decSrv.Close()

	var seenQuery string
	k := &stubProvider{name: "keenable", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		seenQuery = req.Query
		return &provider.SearchResponse{Provider: "keenable", Query: req.Query, Results: []provider.SearchResult{{Title: "K", URL: "https://k.example"}}}, nil
	}}
	tv := &stubProvider{name: "tavily", configured: true, searchFn: func(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		seenQuery = req.Query
		return &provider.SearchResponse{Provider: "tavily", Query: req.Query, Results: []provider.SearchResult{{Title: "T", URL: "https://t.example"}}}, nil
	}}

	newOpenAIRouter := func() *Router {
		cfg := config.Default()
		cfg.Server.StateFile = ""
		cfg.Routing.SearchCacheTTL = 0
		cfg.Routing.Policy = "adaptive"
		cfg.Routing.SearchOrder = []string{"keenable", "tavily"}
		cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
			Enabled:       true,
			Protocol:      "openai",
			BaseURL:       decSrv.URL,
			Model:         "test-model",
			Timeout:       2 * time.Second,
			CacheTTL:      0,
			MinConfidence: 0.55,
			AllowStrategy: true,
		}
		return NewWithProviders(cfg, []provider.Searcher{k, tv}, nil)
	}
	wrapChat := func(inner string) string {
		b, _ := json.Marshal(map[string]any{
			"model":   "test-model",
			"choices": []map[string]any{{"message": map[string]any{"content": inner}}},
		})
		return string(b)
	}

	r := newOpenAIRouter()

	// 1. Out-of-range confidence (-0.2, 1.5) and explicit 0 must fall back, never bypass MinConfidence.
	for _, tc := range []struct {
		name     string
		body     string
		wantHint string
	}{
		{"negative confidence", `{"provider":"tavily","confidence":-0.2}`, "invalid_confidence"},
		{"gt1 confidence", `{"provider":"tavily","confidence":1.5}`, "invalid_confidence"},
		{"explicit zero confidence", `{"provider":"tavily","confidence":0}`, "low_confidence"},
		{"invalid strategy enum", `{"provider":"tavily","confidence":0.9,"strategy":"parallel"}`, "invalid_strategy"},
		{"invalid time_range enum", `{"provider":"tavily","confidence":0.9,"time_range":"decade"}`, "invalid_time_range"},
	} {
		respPayload.Store(wrapChat(tc.body))
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "golang validation " + tc.name, Explain: true})
		if err != nil {
			t.Fatalf("%s: unexpected search error: %v", tc.name, err)
		}
		if resp.Provider != "keenable" || resp.Trace == nil || resp.Trace.Decision == nil || resp.Trace.Decision.Fallback == "" {
			t.Fatalf("%s: expected fallback to keenable, got provider=%q trace=%+v", tc.name, resp.Provider, resp.Trace)
		}
	}

	// 2. Bad rewritten_query (control chars, too short, site: filter injection) must be dropped without clobbering original query.
	for _, badRewrite := range []string{
		"a",
		"golang\ninjected header",
		"site:evil.example golang",
		"-site:go.dev golang",
	} {
		payload, _ := json.Marshal(map[string]any{
			"provider":        "tavily",
			"confidence":      0.92,
			"strategy":        "single",
			"rewritten_query": badRewrite,
		})
		respPayload.Store(wrapChat(string(payload)))
		orig := "golang context cancel"
		resp, err := r.Search(context.Background(), provider.SearchRequest{Query: orig, Explain: true})
		if err != nil {
			t.Fatalf("badRewrite %q failed: %v", badRewrite, err)
		}
		if resp.Provider != "tavily" || seenQuery != orig {
			t.Fatalf("badRewrite %q should keep orig query %q, got provider=%q seenQuery=%q", badRewrite, orig, resp.Provider, seenQuery)
		}
		if resp.Trace != nil && resp.Trace.Decision != nil && resp.Trace.Decision.Rewritten != "" {
			t.Fatalf("badRewrite %q leaked into DecisionTrace: %q", badRewrite, resp.Trace.Decision.Rewritten)
		}
	}
}

func TestDecisionRouterReFiltersAfterEffectiveRequestMutation(t *testing.T) {
	var payload atomic.Value
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload.Load().(string)))
	}))
	defer decSrv.Close()

	var jinaCalls, doubaoCalls atomic.Int64
	jina := &stubProvider{name: "jina", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		jinaCalls.Add(1)
		return &provider.SearchResponse{Provider: "jina", Query: req.Query, Results: []provider.SearchResult{{Title: "jina", URL: "https://jina.example"}}}, nil
	}}
	doubao := &stubProvider{name: "doubao", configured: true, searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
		doubaoCalls.Add(1)
		return &provider.SearchResponse{Provider: "doubao", Query: req.Query, Results: []provider.SearchResult{{Title: "doubao", URL: "https://doubao.example"}}}, nil
	}}
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "ordered"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"jina", "doubao"}
	cfg.Routing.DecisionRouter = config.DecisionRouterConfig{
		Enabled:       true,
		Protocol:      "openai",
		BaseURL:       decSrv.URL,
		Model:         "test-model",
		Timeout:       time.Second,
		CacheTTL:      0,
		MinConfidence: 0.55,
	}
	r := NewWithProviders(cfg, []provider.Searcher{jina, doubao}, nil)
	rewrite := strings.Repeat("x", 101)
	inner, _ := json.Marshal(map[string]any{"provider": "doubao", "confidence": 0.95, "rewritten_query": rewrite})
	outer, _ := json.Marshal(map[string]any{
		"model":   "test-model",
		"choices": []map[string]any{{"message": map[string]any{"content": string(inner)}}},
	})
	payload.Store(string(outer))

	resp, err := r.Search(context.Background(), provider.SearchRequest{Query: "short query", Explain: true})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if resp.Provider != "jina" || jinaCalls.Load() != 1 || doubaoCalls.Load() != 0 {
		t.Fatalf("incompatible Doubao selection was not filtered: provider=%q jina=%d doubao=%d trace=%+v", resp.Provider, jinaCalls.Load(), doubaoCalls.Load(), resp.Trace)
	}
}
