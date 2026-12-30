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
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/provider"
)

type stubPoolSearchProvider struct {
	name string
	pool *keypool.Pool
}

func (s *stubPoolSearchProvider) Name() string                  { return s.name }
func (s *stubPoolSearchProvider) Configured() bool              { return s.pool.Len() > 0 }
func (s *stubPoolSearchProvider) Headroom() (int, int, float64) { return s.pool.Headroom() }
func (s *stubPoolSearchProvider) Status() provider.ProviderStatus {
	h, total, ratio := s.pool.Headroom()
	return provider.ProviderStatus{Name: s.name, Enabled: true, Configured: s.Configured(), Supports: []string{"search"}, HealthyKeys: h, TotalKeys: total, QuotaRatio: ratio, Keys: s.pool.Snapshot()}
}
func (s *stubPoolSearchProvider) Search(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	cands, err := s.pool.PickOrder()
	if err != nil {
		return nil, err
	}
	s.pool.RecordSuccess(cands[0].Index, 10*time.Millisecond)
	return &provider.SearchResponse{
		Provider: s.name,
		Query:    req.Query,
		Results:  []provider.SearchResult{{Title: s.name, URL: "https://example.com/" + s.name}},
	}, nil
}

func TestChineseWeightsSplitTrafficAndFallbackWhenMonthlyLimitExhausted(t *testing.T) {
	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "zhihu_global", "yuanbao"}
	cfg.Routing.ChineseWeights = map[string]int{
		"yuanbao":      50,
		"zhihu_global": 50,
	}

	ybPool := keypool.NewWithOptions("yuanbao", []string{"yb-1"}, "smart", time.Hour, time.Now)
	ybPool.ConfigureMonthlyLimit(2, keypool.BeijingLocation)
	zhPool := keypool.NewWithOptions("zhihu_global", []string{"zh-1"}, "smart", time.Hour, time.Now)
	knPool := keypool.NewWithOptions("keenable", []string{"kn-1"}, "smart", time.Hour, time.Now)

	r := NewWithProviders(cfg, []provider.Searcher{
		&stubPoolSearchProvider{name: "keenable", pool: knPool},
		&stubPoolSearchProvider{name: "zhihu_global", pool: zhPool},
		&stubPoolSearchProvider{name: "yuanbao", pool: ybPool},
	}, nil)

	// 4 Chinese general queries should alternate 50/50 between zhihu_global and yuanbao.
	var got []string
	for i := 0; i < 4; i++ {
		resp, err := r.Search(context.Background(), provider.SearchRequest{
			Query:   "北京周末公园推荐 " + string(rune('甲'+i)),
			Explain: true,
		})
		if err != nil {
			t.Fatalf("Chinese search %d error = %v", i, err)
		}
		got = append(got, resp.Provider)
		if resp.Trace == nil || !strings.Contains(resp.Trace.HintsApplied, "chinese_weight="+resp.Provider) {
			t.Fatalf("expected chinese_weight trace hint, got %+v", resp.Trace)
		}
	}
	if strings.Join(got, ",") != "zhihu_global,yuanbao,zhihu_global,yuanbao" {
		t.Fatalf("50/50 sequence = %v, want [zhihu_global yuanbao zhihu_global yuanbao]", got)
	}

	// yuanbao has now hit monthly_limit=2; next Chinese queries must go 100% to zhihu_global.
	for i := 0; i < 2; i++ {
		resp, err := r.Search(context.Background(), provider.SearchRequest{
			Query: "上海特色美食攻略 " + string(rune('甲'+i)),
		})
		if err != nil {
			t.Fatalf("post-cap Chinese search %d error = %v", i, err)
		}
		if resp.Provider != "zhihu_global" {
			t.Fatalf("expected zhihu_global once yuanbao hit monthly_limit, got %q", resp.Provider)
		}
	}

	// Non-Chinese / global-domain / code-docs queries must NOT be hijacked by chinese_weights.
	respCode, err := r.Search(context.Background(), provider.SearchRequest{
		Query: "PostgreSQL 17 JSON_TABLE 源码文档",
	})
	if err != nil {
		t.Fatalf("code query error = %v", err)
	}
	if respCode.Provider != "keenable" {
		t.Fatalf("code query should route to keenable, got %q", respCode.Provider)
	}

	// Status should expose configured chinese_weights.
	st := r.Status()
	if st.ChineseWeights["yuanbao"] != 50 || st.ChineseWeights["zhihu_global"] != 50 {
		t.Fatalf("Status().ChineseWeights = %+v", st.ChineseWeights)
	}
}

func TestChineseWeightsCooperateWithDecisionRouter(t *testing.T) {
	var mode atomic.Int32 // 0 => pick keenable + time_range=week; 1 => pick zhihu site search
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if mode.Load() == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": `{"provider":"zhihu","confidence":0.92,"strategy":"single","time_range":""}`,
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": `{"provider":"keenable","confidence":0.90,"strategy":"single","time_range":"week"}`,
				},
			}},
		})
	}))
	defer decSrv.Close()

	cfg := config.Default()
	cfg.Server.StateFile = ""
	cfg.Routing.Policy = "adaptive"
	cfg.Routing.SearchCacheTTL = 0
	cfg.Routing.SearchOrder = []string{"keenable", "zhihu_global", "yuanbao"}
	cfg.Routing.ChineseWeights = map[string]int{
		"yuanbao":      50,
		"zhihu_global": 50,
	}
	cfg.Routing.DecisionRouter.Enabled = true
	cfg.Routing.DecisionRouter.Protocol = "openai"
	cfg.Routing.DecisionRouter.BaseURL = decSrv.URL
	cfg.Routing.DecisionRouter.Model = "decision-test"
	cfg.Routing.DecisionRouter.Timeout = 2 * time.Second
	cfg.Routing.DecisionRouter.CacheTTL = 0

	var lastTimeRange string
	makeStub := func(name string) *stubProvider {
		return &stubProvider{
			name:       name,
			configured: true,
			searchFn: func(_ context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
				lastTimeRange = req.TimeRange
				return &provider.SearchResponse{
					Provider: name,
					Query:    req.Query,
					Results:  []provider.SearchResult{{Title: name, URL: "https://example.com/" + name}},
				}, nil
			},
		}
	}

	r := NewWithProviders(cfg, []provider.Searcher{
		makeStub("keenable"),
		makeStub("zhihu_global"),
		makeStub("yuanbao"),
		makeStub("zhihu"),
	}, nil)

	// General Chinese queries: chinese_weights overrides decision model's keenable preference
	// while preserving decision model's time_range enhancement.
	r1, err := r.Search(context.Background(), provider.SearchRequest{Query: "杭州春季赏花路线"})
	if err != nil || r1.Provider != "zhihu_global" || lastTimeRange != "week" {
		t.Fatalf("r1 = %+v timeRange=%q err=%v", r1, lastTimeRange, err)
	}
	r2, err := r.Search(context.Background(), provider.SearchRequest{Query: "成都周末短途旅游"})
	if err != nil || r2.Provider != "yuanbao" || lastTimeRange != "week" {
		t.Fatalf("r2 = %+v timeRange=%q err=%v", r2, lastTimeRange, err)
	}

	// Community query where decision model explicitly picks zhihu site search:
	// zhihu must stay primary and not be overridden by chinese_weights.
	mode.Store(1)
	r3, err := r.Search(context.Background(), provider.SearchRequest{Query: "小米汽车真实车主口碑怎么样"})
	if err != nil || r3.Provider != "zhihu" {
		t.Fatalf("community query should keep zhihu site search, got %+v err=%v", r3, err)
	}
}
