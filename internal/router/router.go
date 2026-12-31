package router

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
	"github.com/h3xwave/web-search-mcp/internal/provider"
	"github.com/h3xwave/web-search-mcp/internal/query"
	"github.com/h3xwave/web-search-mcp/internal/reader"
	"github.com/h3xwave/web-search-mcp/internal/state"
	"github.com/h3xwave/web-search-mcp/internal/stats"
)

// Router coordinates multi-provider Search and Fetch with 5 routing policies,
// 4 retrieval strategies (single/hedged/fused/auto), bilingual query hints,
// singleflight request coalescing, TTL caches, 24h rolling telemetry, live quota sync,
// and atomic non-secret state persistence.
type Router struct {
	cfg           *config.Config
	registry      *provider.Registry
	store         *state.Store
	stateReadOnly atomic.Bool

	searchCoordinator *SearchCoordinator
	fetchCoordinator  *FetchCoordinator
	decisionRouter    *DecisionRouter

	searchStats *stats.Tracker
	imageStats  *stats.Tracker
	fetchStats  *stats.Tracker

	rrSearch atomic.Uint64
	rrImage  atomic.Uint64
	rrFetch  atomic.Uint64

	cnWeightMu  sync.Mutex
	cnWeightCur map[string]int

	coalescedCount atomic.Int64
	searchCacheHit atomic.Int64
	imageCacheHit  atomic.Int64
	fetchCacheHit  atomic.Int64

	searchSF singleflight.Group
	imageSF  singleflight.Group
	fetchSF  singleflight.Group

	cacheMu     sync.Mutex
	fetchCache  map[string]fetchCacheEntry
	searchCache map[string]searchCacheEntry
	imageCache  map[string]imageCacheEntry
	cacheBytes  int64

	saveMu    sync.Mutex
	saveTimer *time.Timer

	imageFlightMu sync.Mutex
	imageFlight   map[string]*imageFlightRef

	now func() time.Time

	flightMu     sync.Mutex
	searchFlight map[string]*flightRef
	fetchFlight  map[string]*flightRef
}

func (r *Router) SetStateReadOnly() {
	r.stateReadOnly.Store(true)
}

type flightRef struct {
	ctx    context.Context
	cancel context.CancelFunc
	refs   int
}

type imageFlightRef struct {
	ctx    context.Context
	cancel context.CancelFunc
	refs   int
}

type imageCacheEntry struct {
	resp      provider.ImageSearchResponse
	expiresAt time.Time
	sizeBytes int64
}

type fetchCacheEntry struct {
	resp      provider.FetchResponse
	createdAt time.Time
	expiresAt time.Time
	sizeBytes int64
}

type searchCacheEntry struct {
	resp      provider.SearchResponse
	expiresAt time.Time
	sizeBytes int64
}

// New constructs a Router using the given Config, real HTTP clients, and optional state persistence.
func New(cfg *config.Config) *Router {
	apiClient := netutil.NewAPIClient(cfg.Network.Proxy, cfg.Server.ProviderTimeout)
	keenable := provider.NewKeenableWithCooldown(cfg.Providers.Keenable, apiClient, cfg.Providers.CooldownMax)
	tavily := provider.NewTavilyWithCooldown(cfg.Providers.Tavily, apiClient, cfg.Providers.CooldownMax)
	zhihu := provider.NewZhihu(cfg.Providers.Zhihu, apiClient, cfg.Providers.CooldownMax)
	zhihuGlobal := provider.NewZhihuGlobal(cfg.Providers.Zhihu, apiClient, cfg.Providers.CooldownMax)
	exa := provider.NewExa(cfg.Providers.Exa, apiClient, cfg.Providers.CooldownMax)
	you := provider.NewYou(cfg.Providers.You, apiClient, cfg.Providers.CooldownMax)
	duck := provider.NewDuck(cfg.Providers.Duck, apiClient)
	jina := provider.NewJina(cfg.Providers.Jina, apiClient, cfg.Providers.CooldownMax)
	firecrawl := provider.NewFirecrawl(cfg.Providers.Firecrawl, apiClient, cfg.Providers.CooldownMax)
	searxng := provider.NewSearXNG(cfg.Providers.SearXNG, apiClient)
	yuanbao := provider.NewYuanbao(cfg.Providers.Yuanbao, apiClient, cfg.Providers.CooldownMax)
	doubao := provider.NewDoubao(cfg.Providers.Doubao, apiClient, cfg.Providers.CooldownMax)
	grok := provider.NewGrok(cfg.Providers.Grok, apiClient, cfg.Providers.CooldownMax)
	specialist := provider.NewSpecialistFetcher(cfg.Fetch, apiClient)
	local := provider.NewLocalFetcher(cfg.Fetch, cfg.Network.Proxy, cfg.Server.ProviderTimeout)

	return NewWithProviders(
		cfg,
		[]provider.Searcher{keenable, tavily, doubao, firecrawl, zhihu, zhihuGlobal, yuanbao, jina, exa, you, searxng, duck, grok},
		[]provider.Fetcher{specialist, keenable, tavily, firecrawl, jina, local},
	)
}

// NewWithProviders builds a Router with injected Searcher/Fetcher implementations.
func NewWithProviders(cfg *config.Config, searchers []provider.Searcher, fetchers []provider.Fetcher) *Router {
	return NewWithProvidersAndClock(cfg, searchers, fetchers, time.Now)
}

// NewWithProvidersAndClock builds a Router with injectable clock for deterministic testing.
func NewWithProvidersAndClock(cfg *config.Config, searchers []provider.Searcher, fetchers []provider.Fetcher, now func() time.Time) *Router {
	if now == nil {
		now = time.Now
	}
	r := &Router{
		cfg:          cfg,
		registry:     provider.NewRegistry(searchers, fetchers),
		store:        state.NewStore(cfg.Server.StateFile),
		searchStats:  stats.NewTracker(now),
		imageStats:   stats.NewTracker(now),
		fetchStats:   stats.NewTracker(now),
		fetchCache:   make(map[string]fetchCacheEntry),
		searchCache:  make(map[string]searchCacheEntry),
		imageCache:   make(map[string]imageCacheEntry),
		imageFlight:  make(map[string]*imageFlightRef),
		searchFlight: make(map[string]*flightRef),
		fetchFlight:  make(map[string]*flightRef),
		now:          now,
	}

	r.searchCoordinator = &SearchCoordinator{router: r}
	r.fetchCoordinator = &FetchCoordinator{router: r}
	r.decisionRouter = newDecisionRouter(cfg.Routing.DecisionRouter, cfg.Network.Proxy, now)

	r.loadState()

	if r.store.Path() != "" {
		r.searchStats.SetOnChange(r.scheduleSave)
		r.imageStats.SetOnChange(r.scheduleSave)
		r.fetchStats.SetOnChange(r.scheduleSave)
		for _, p := range r.allProviders() {
			if pa, ok := p.(provider.PoolAware); ok {
				pa.SetOnKeyStateChange(r.scheduleSave)
			}
		}
	}

	return r
}

// StartBackground kicks off initial and periodic live quota sync until ctx is canceled.
func (r *Router) StartBackground(ctx context.Context) {
	interval := r.cfg.Providers.QuotaRefreshInterval
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	go func() {
		// Initial lightweight sync right after startup.
		syncCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = r.RefreshQuotas(syncCtx)
		cancel()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tCtx, tCancel := context.WithTimeout(ctx, 10*time.Second)
				_ = r.RefreshQuotas(tCtx)
				tCancel()
			}
		}
	}()
}

// Close cancels any pending debounce timer and flushes state atomically to disk.
func (r *Router) Close() error {
	r.saveMu.Lock()
	if r.saveTimer != nil {
		r.saveTimer.Stop()
		r.saveTimer = nil
	}
	r.saveMu.Unlock()
	return r.FlushState()
}

// RefreshQuotas concurrently syncs live usage/balance for every QuotaSyncer provider.
func (r *Router) RefreshQuotas(ctx context.Context) map[string]string {
	errs := make(map[string]string)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, p := range r.allProviders() {
		if !p.Configured() {
			continue
		}
		syncer, ok := p.(provider.QuotaSyncer)
		if !ok {
			continue
		}
		wg.Add(1)
		go func(name string, s provider.QuotaSyncer) {
			defer wg.Done()
			if err := s.SyncQuota(ctx); err != nil {
				mu.Lock()
				errs[name] = provider.RedactAttemptError(err)
				mu.Unlock()
			}
		}(p.Name(), syncer)
	}
	wg.Wait()
	_ = r.FlushState()
	return errs
}

// FlushState writes the current non-secret key pools and rolling stats to disk.
func (r *Router) FlushState() error {
	if r.stateReadOnly.Load() || r.store == nil || r.store.Path() == "" {
		return nil
	}
	f := &state.File{
		Version:     1,
		Keys:        make(map[string]map[string]state.KeySnapshot),
		SearchStats: r.searchStats.Export(),
		ImageStats:  r.imageStats.Export(),
		FetchStats:  r.fetchStats.Export(),
	}
	for _, p := range r.allProviders() {
		if pa, ok := p.(provider.PoolAware); ok {
			f.Keys[p.Name()] = pa.ExportKeyState()
		}
	}
	return r.store.Save(f)
}

func (r *Router) loadState() {
	if r.store == nil || r.store.Path() == "" {
		return
	}
	f, err := r.store.Load()
	if err != nil || f == nil {
		return
	}
	r.searchStats.Import(f.SearchStats)
	r.imageStats.Import(f.ImageStats)
	r.fetchStats.Import(f.FetchStats)
	for _, p := range r.allProviders() {
		if pa, ok := p.(provider.PoolAware); ok {
			if saved, exists := f.Keys[p.Name()]; exists {
				pa.ImportKeyState(saved)
			}
		}
	}
}

func (r *Router) scheduleSave() {
	if r.stateReadOnly.Load() || r.store == nil || r.store.Path() == "" {
		return
	}
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	if r.saveTimer != nil {
		return
	}
	r.saveTimer = time.AfterFunc(1500*time.Millisecond, func() {
		r.saveMu.Lock()
		r.saveTimer = nil
		r.saveMu.Unlock()
		_ = r.FlushState()
	})
}

// StatusReport summarizes routing policy, retrieval strategy, cache/coalescing counters,
// 24h rolling search/fetch metrics, and redacted per-key pool health.
type StatusReport struct {
	Policy           string                    `json:"policy"`
	SearchStrategy   string                    `json:"search_strategy"`
	AdaptiveHedge    bool                      `json:"adaptive_hedge"`
	SearchOrder      []string                  `json:"search_order"`
	ImageSearchOrder []string                  `json:"image_search_order,omitempty"`
	FetchOrder       []string                  `json:"fetch_order"`
	ChineseWeights   map[string]int            `json:"chinese_weights,omitempty"`
	ProxyMode        string                    `json:"proxy_mode"`
	StateEnabled     bool                      `json:"state_enabled"`
	SearchCache      int                       `json:"search_cache_entries"`
	ImageCache       int                       `json:"image_cache_entries"`
	FetchCache       int                       `json:"fetch_cache_entries"`
	SearchCacheHit   int64                     `json:"search_cache_hits"`
	ImageCacheHit    int64                     `json:"image_cache_hits"`
	FetchCacheHit    int64                     `json:"fetch_cache_hits"`
	CacheBytes       int64                     `json:"cache_bytes"`
	CacheBudget      int64                     `json:"cache_budget_bytes"`
	CoalescedHits    int64                     `json:"singleflight_coalesced_hits"`
	DecisionRouter   *DecisionRouterStatus     `json:"decision_router,omitempty"`
	SearchStats24h   map[string]stats.Summary  `json:"search_stats_24h,omitempty"`
	ImageStats24h    map[string]stats.Summary  `json:"image_stats_24h,omitempty"`
	FetchStats24h    map[string]stats.Summary  `json:"fetch_stats_24h,omitempty"`
	Providers        []provider.ProviderStatus `json:"providers"`
	SyncErrors       map[string]string         `json:"quota_sync_errors,omitempty"`
}

func (r *Router) Status() StatusReport {
	provs := r.allProviders()
	list := make([]provider.ProviderStatus, 0, len(provs))
	var searchNames, imageNames, fetchNames []string
	for _, p := range provs {
		st := p.Status()
		st.BaseURL = netutil.RedactURL(st.BaseURL)
		if len(st.Keys) > 0 {
			strictHealthy := 0
			for i := range st.Keys {
				if st.Keys[i].State == "healthy" {
					strictHealthy++
				}
				if st.Keys[i].LastError != "" {
					st.Keys[i].LastError = provider.RedactAttemptError(errors.New(st.Keys[i].LastError))
				}
			}
			st.HealthyKeys = strictHealthy
		}
		list = append(list, st)
		if _, ok := r.registry.Searcher(p.Name()); ok {
			searchNames = append(searchNames, p.Name())
		}
		if _, ok := p.(provider.ImageSearcher); ok {
			imageNames = append(imageNames, p.Name())
		}
		if _, ok := r.registry.Fetcher(p.Name()); ok {
			fetchNames = append(fetchNames, p.Name())
		}
	}

	r.cacheMu.Lock()
	scCount := len(r.searchCache)
	icCount := len(r.imageCache)
	fcCount := len(r.fetchCache)
	cacheBytes := r.cacheBytes
	r.cacheMu.Unlock()

	var cnWeights map[string]int
	if len(r.cfg.Routing.ChineseWeights) > 0 {
		cnWeights = make(map[string]int, len(r.cfg.Routing.ChineseWeights))
		for k, v := range r.cfg.Routing.ChineseWeights {
			cnWeights[k] = v
		}
	}

	return StatusReport{
		Policy:           r.cfg.Routing.Policy,
		SearchStrategy:   r.cfg.Routing.SearchStrategy,
		AdaptiveHedge:    r.cfg.Routing.AdaptiveHedge,
		SearchOrder:      append([]string(nil), r.cfg.Routing.SearchOrder...),
		ImageSearchOrder: r.effectiveImageSearchOrder(),
		FetchOrder:       append([]string(nil), r.cfg.Routing.FetchOrder...),
		ChineseWeights:   cnWeights,
		ProxyMode:        netutil.RedactURL(r.cfg.Network.Proxy),
		StateEnabled:     r.store.Path() != "",
		SearchCache:      scCount,
		ImageCache:       icCount,
		FetchCache:       fcCount,
		SearchCacheHit:   r.searchCacheHit.Load(),
		ImageCacheHit:    r.imageCacheHit.Load(),
		FetchCacheHit:    r.fetchCacheHit.Load(),
		CacheBytes:       cacheBytes,
		CacheBudget:      r.cfg.Routing.CacheMaxBytes,
		CoalescedHits:    r.coalescedCount.Load(),
		DecisionRouter:   r.decisionRouter.Status(),
		SearchStats24h:   r.searchStats.AllSummaries(searchNames),
		ImageStats24h:    r.imageStats.AllSummaries(imageNames),
		FetchStats24h:    r.fetchStats.AllSummaries(fetchNames),
		Providers:        list,
	}
}

// Search executes a web search with bilingual query hint parsing, short-TTL caching,
// singleflight deduplication, policy-based provider ranking, and single/hedged/fused execution.
// Search delegates to the dedicated search coordinator.
func (r *Router) Search(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	return r.searchCoordinator.Search(ctx, req)
}

const (
	// MaxBatchFetchURLs caps the number of URLs fetched in a single concurrent
	// batch call to protect upstream quotas and client context budgets.
	MaxBatchFetchURLs            = 5
	defaultBatchFetchConcurrency = 3
)

// Fetch delegates to the dedicated fetch coordinator.
func (r *Router) Fetch(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	return r.fetchCoordinator.Fetch(ctx, req)
}

// FetchBatch concurrently fetches up to MaxBatchFetchURLs URLs with bounded
// concurrency, preserving input order and isolating per-URL failures so partial
// results are still returned.
func (r *Router) FetchBatch(ctx context.Context, reqs []provider.FetchRequest) ([]provider.BatchFetchItem, error) {
	return r.fetchCoordinator.FetchBatch(ctx, reqs)
}

func (r *Router) searchInternal(ctx context.Context, req provider.SearchRequest) (*provider.SearchResponse, error) {
	req.Query = strings.TrimSpace(req.Query)
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.Strategy = strings.ToLower(strings.TrimSpace(req.Strategy))
	req.ContextSize = strings.ToLower(strings.TrimSpace(req.ContextSize))
	if req.ContextSize != "" && req.ContextSize != "low" && req.ContextSize != "medium" && req.ContextSize != "high" {
		return nil, fmt.Errorf("invalid search_context_size %q (want low, medium, or high)", req.ContextSize)
	}
	if req.ContextSize == "" {
		req.ContextSize = "medium"
	}
	if req.Query == "" {
		return nil, errors.New("query is required")
	}
	if req.Count <= 0 {
		req.Count = r.cfg.Routing.DefaultSearchCount
	}
	if req.Count > 20 {
		req.Count = 20
	}

	// 1. Bilingual query hints (non-destructive; explicit args always win).
	var hints query.Hints
	var hintsSummary []string
	if r.cfg.Routing.QueryHints {
		hints = query.ParseHints(req.Query, r.now())
		if len(hints.AllowedDomains) > 0 {
			req.AllowedDomains = mergeUniqueStrings(req.AllowedDomains, hints.AllowedDomains)
			req.Query = hints.CleanQuery
			hintsSummary = append(hintsSummary, "site="+strings.Join(hints.AllowedDomains, ","))
		}
		if len(hints.BlockedDomains) > 0 {
			req.BlockedDomains = mergeUniqueStrings(req.BlockedDomains, hints.BlockedDomains)
			req.Query = hints.CleanQuery
			hintsSummary = append(hintsSummary, "-site="+strings.Join(hints.BlockedDomains, ","))
		}
		if req.RecencyDays <= 0 && strings.TrimSpace(req.TimeRange) == "" && hints.TimeRange != "" {
			req.TimeRange = hints.TimeRange
			req.RecencyDays = hints.RecencyDays
			hintsSummary = append(hintsSummary, "time_range="+hints.TimeRange)
		}
	} else {
		hints.Intent = query.IntentGeneral
	}

	strategy := r.resolveStrategy(req.Strategy, hints.Intent, req.Provider)
	cacheKey := buildSearchCacheKey(req, strategy)

	if !req.NoCache && r.cfg.Routing.SearchCacheTTL > 0 {
		if cached, ok := r.getCachedSearch(cacheKey); ok {
			r.searchCacheHit.Add(1)
			cached.Cached = true
			if cached.Trace != nil {
				tr := *cached.Trace
				tr.Cached = true
				cached.Trace = &tr
			}
			return &cached, nil
		}
	}

	// 2. Singleflight coalescing for identical concurrent searches (context-aware).
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workCtx, flight, releaseFlight := r.acquireFlight(ctx, cacheKey, true)
	defer releaseFlight()
	var ranAsLeader atomic.Bool
	ch := r.searchSF.DoChan(cacheKey, func() (result any, err error) {
		defer r.finishFlight(cacheKey, true, flight)
		defer func() {
			if recovered := recover(); recovered != nil {
				result = nil
				err = fmt.Errorf("search pipeline panic: %v", recovered)
			}
		}()
		ranAsLeader.Store(true)
		effectiveHints := hints
		effectiveHints.AllowedDomains = req.AllowedDomains
		chain, err := r.resolveSearchChainWithHints(req.Provider, effectiveHints)
		if err != nil {
			return nil, err
		}

		effectiveReq := req
		effectiveStrategy := strategy
		chain = r.filterSearchersForRequest(chain, effectiveReq, req.Provider)
		if len(chain) == 0 {
			return nil, errors.New("no search provider supports the requested constraints")
		}
		preDecisionReq := effectiveReq
		preDecisionStrategy := effectiveStrategy
		preDecisionChain := append([]provider.Searcher(nil), chain...)
		var decTrace *provider.DecisionTrace
		keepDecisionPrimary := false
		grokPinnedOnX := false

		if r.cfg.Providers.Grok.AutoOnXQueryEnabled() &&
			(req.Provider == "" || strings.EqualFold(req.Provider, "auto")) &&
			isExplicitXTwitterQuery(effectiveReq) {
			if g, ok := r.registry.Searcher("grok"); ok && g.Configured() &&
				!r.searchStats.IsCircuitOpen(g.Name()) && r.hasHealthyCapacity(g) {
				chain = prependSearcher(chain, g)
				grokPinnedOnX = true
				hintsSummary = append(hintsSummary, "x_query=grok")
			}
		}

		if !grokPinnedOnX && r.decisionRouter != nil && (req.Provider == "" || strings.EqualFold(req.Provider, "auto")) {
			candProviders, candNames := r.decisionCandidates(chain, effectiveHints)
			dec, tr := r.decisionRouter.Decide(workCtx, effectiveReq, hints, candNames)
			decTrace = tr
			if dec != nil {
				protectTechChain := (effectiveHints.Intent == query.IntentCodeDocs ||
					effectiveHints.Intent == query.IntentAcademic ||
					prefersGlobalOverChinese(effectiveHints.AllowedDomains)) &&
					!locksChineseDomains(effectiveHints.AllowedDomains) &&
					isChineseGeneralProvider(dec.Provider) &&
					r.chainHasHealthyGlobalTechProvider(chain)
				if !protectTechChain {
					chain = r.applyDecisionToChain(chain, candProviders, candNames, dec)
				} else if decTrace != nil {
					decTrace.Fallback = "tech_guard"
					r.decisionRouter.MarkDecisionDiscarded(decTrace.UsedFallbackModel && !decTrace.Cached)
				}
				if protectTechChain {
					// A Chinese-general model selection is intentionally ignored for an explicit
					// technical/academic query. Do not keep any coupled decision fields: a rewrite,
					// freshness hint, time range, or strategy would otherwise silently change the
					// user's request while retaining the pre-guard provider chain.
					chain = preDecisionChain
					effectiveReq = preDecisionReq
					effectiveStrategy = preDecisionStrategy
				} else {
					if dec.Fresh && !hints.FreshHint {
						hints.FreshHint = true
						if (req.Strategy == "" || strings.EqualFold(req.Strategy, "auto")) && r.cfg.Routing.SearchStrategy == "auto" {
							effectiveStrategy = "hedged"
						}
					}
					if dec.TimeRange != "" && effectiveReq.RecencyDays <= 0 && strings.TrimSpace(effectiveReq.TimeRange) == "" {
						effectiveReq.TimeRange = dec.TimeRange
						effectiveReq.RecencyDays = timeRangeToDays(dec.TimeRange)
					}
					if dec.Strategy == "fused" && r.cfg.Routing.DecisionRouter.AllowStrategy &&
						(req.Strategy == "" || strings.EqualFold(req.Strategy, "auto")) && len(chain) >= 2 {
						effectiveStrategy = "fused"
					}
					if dec.RewrittenQuery != "" {
						effectiveReq.Query = dec.RewrittenQuery
					}
					// Decision-model rewrites can introduce constraints that the initially
					// compatible chain did not have (for example a long query for Doubao or
					// a time range for Jina). Re-filter after mutation; if the decision leaves
					// no compatible provider, ignore the incompatible rewrite/selection and
					// keep the chain and request that were valid before the decision.
					filtered := r.filterSearchersForRequest(chain, effectiveReq, req.Provider)
					if len(filtered) == 0 {
						// The decision was generated and counted, but none of its
						// mutations are applicable to the remaining providers.
						// Restore the full pre-decision state and keep telemetry honest.
						if decTrace != nil {
							decTrace.Fallback = "decision_incompatible"
						}
						r.decisionRouter.MarkDecisionDiscarded(decTrace != nil && decTrace.UsedFallbackModel && !decTrace.Cached)
						chain = preDecisionChain
						effectiveReq = preDecisionReq
						effectiveStrategy = preDecisionStrategy
					} else {
						chain = filtered
						// Let decision-model routing keep Zhihu site search on community queries
						// unless zhihu itself is managed by chinese_weights.
						if dec.Provider == "zhihu" && r.cfg.Routing.ChineseWeights["zhihu"] <= 0 && len(chain) > 0 && chain[0].Name() == "zhihu" {
							keepDecisionPrimary = true
						}
					}
				}
			}
		}

		if !grokPinnedOnX && len(r.cfg.Routing.ChineseWeights) > 0 &&
			(req.Provider == "" || strings.EqualFold(req.Provider, "auto")) &&
			isChineseGeneralQuery(effectiveHints) {
			if !keepDecisionPrimary {
				var picked string
				chain, picked = r.applyChineseWeights(chain)
				if picked != "" {
					hintsSummary = append(hintsSummary, "chinese_weight="+picked)
				}
			} else if effectiveStrategy == "fused" && len(chain) >= 2 {
				// Keep community zhihu primary at slot 0, and pick slot 1 from chinese_weights
				// so fused pairs include yuanbao/zhihu_global instead of slower unweighted engines.
				tail, picked := r.applyChineseWeights(chain[1:])
				if picked != "" {
					reordered := make([]provider.Searcher, 0, len(chain))
					reordered = append(reordered, chain[0])
					reordered = append(reordered, tail...)
					chain = reordered
					hintsSummary = append(hintsSummary, "chinese_weight_secondary="+picked)
				}
			}
		}

		names := make([]string, len(chain))
		for i, c := range chain {
			names[i] = c.Name()
		}

		trace := &provider.RoutingTrace{
			RequestID:      req.RequestID,
			DeadlineUnixMs: deadlineUnixMs(workCtx),
			Policy:         r.cfg.Routing.Policy,
			Strategy:       effectiveStrategy,
			Intent:         string(hints.Intent),
			Language:       hints.Language,
			CandidateOrder: names,
			HintsApplied:   strings.Join(hintsSummary, " "),
			Decision:       decTrace,
		}

		var resp *provider.SearchResponse
		switch {
		case effectiveStrategy == "fused" && len(chain) >= 2 && (req.Provider == "" || req.Provider == "auto"):
			resp, err = r.searchFused(workCtx, effectiveReq, chain, trace)
		case effectiveStrategy == "hedged" && len(chain) >= 2 && (req.Provider == "" || req.Provider == "auto"):
			resp, err = r.searchHedged(workCtx, effectiveReq, chain, trace)
		default:
			resp, err = r.searchSequential(workCtx, effectiveReq, chain, trace)
		}
		if err != nil {
			return nil, err
		}
		applySearchContextSize(resp, req.Query, req.ContextSize)
		postprocessSearchResponse(resp, effectiveHints, req.Query)
		if req.Count > 0 && len(resp.Results) > req.Count {
			resp.Results = resp.Results[:req.Count]
		}
		resp.Trace = trace
		if !req.NoCache && r.cfg.Routing.SearchCacheTTL > 0 && (len(resp.Results) > 0 || !traceHasAttemptErrors(trace)) {
			r.putCachedSearch(cacheKey, cloneSearchResponse(*resp))
		}
		return resp, nil
	})

	var sfRes singleflight.Result
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case sfRes = <-ch:
	}
	if sfRes.Err != nil {
		return nil, sfRes.Err
	}

	out := cloneSearchResponse(*(sfRes.Val.(*provider.SearchResponse)))
	if sfRes.Shared && !ranAsLeader.Load() {
		r.coalescedCount.Add(1)
		if out.Trace != nil {
			out.Trace.Coalesced = true
		}
	}
	return &out, nil
}

func deadlineUnixMs(ctx context.Context) int64 {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline.UnixMilli()
	}
	return 0
}

func (r *Router) acquireFlight(parent context.Context, key string, search bool) (context.Context, *flightRef, func()) {
	r.flightMu.Lock()
	defer r.flightMu.Unlock()
	flights := r.fetchFlight
	if search {
		flights = r.searchFlight
	}
	if flight, ok := flights[key]; ok {
		flight.refs++
		return flight.ctx, flight, func() { r.releaseFlight(key, search, flight) }
	}
	timeout := r.cfg.Server.RequestTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
	flight := &flightRef{ctx: ctx, cancel: cancel, refs: 1}
	flights[key] = flight
	return ctx, flight, func() { r.releaseFlight(key, search, flight) }
}

func (r *Router) releaseFlight(key string, search bool, target *flightRef) {
	r.flightMu.Lock()
	defer r.flightMu.Unlock()
	flights := r.fetchFlight
	if search {
		flights = r.searchFlight
	}
	flight, ok := flights[key]
	if !ok || flight != target {
		return
	}
	flight.refs--
	if flight.refs <= 0 {
		if search {
			r.searchSF.Forget(key)
		} else {
			r.fetchSF.Forget(key)
		}
		delete(flights, key)
		flight.cancel()
	}
}

func (r *Router) finishFlight(key string, search bool, target *flightRef) {
	// The flightRef is owned by the callers acquired through acquireFlight.
	// releaseFlight performs the final map removal, cancellation, and Forget when
	// the last caller leaves. DoChan removes its completed call after the callback
	// returns, so normal callback completion must not cancel or delete the shared
	// flight before delayed waiters have registered their DoChan call.
}

func (r *Router) filterSearchersForRequest(chain []provider.Searcher, req provider.SearchRequest, requested string) []provider.Searcher {
	if requested != "" && !strings.EqualFold(requested, "auto") {
		return chain
	}
	out := make([]provider.Searcher, 0, len(chain))
	for _, p := range chain {
		if p.Name() == "jina" && (len(req.AllowedDomains) > 0 || len(req.BlockedDomains) > 0 || req.RecencyDays > 0 || strings.TrimSpace(req.TimeRange) != "" || strings.TrimSpace(req.SearchDepth) != "" || strings.TrimSpace(req.Mode) != "") {
			continue
		}
		if p.Name() == "doubao" && len([]rune(req.Query)) > 100 {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (r *Router) resolveStrategy(override string, intent query.Intent, explicitProvider string) string {
	if explicitProvider != "" && !strings.EqualFold(explicitProvider, "auto") {
		return "single"
	}
	st := strings.ToLower(strings.TrimSpace(override))
	if st == "" {
		st = r.cfg.Routing.SearchStrategy
	}
	if st == "auto" {
		if intent == query.IntentFreshNews {
			return "hedged"
		}
		return "single"
	}
	return st
}

func (r *Router) searchSequential(ctx context.Context, req provider.SearchRequest, chain []provider.Searcher, trace *provider.RoutingTrace) (*provider.SearchResponse, error) {
	var failures []string
	var emptyResp *provider.SearchResponse
	for _, p := range chain {
		start := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, r.cfg.Server.ProviderTimeout)
		resp, err := p.Search(attemptCtx, req)
		cancel()
		elapsed := time.Since(start)

		if err == nil && resp != nil {
			r.searchStats.RecordSuccess(p.Name(), elapsed)
			trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
				Provider:  p.Name(),
				KeyHint:   resp.KeyHint,
				ElapsedMs: elapsed.Milliseconds(),
				Hits:      len(resp.Results),
			})
			if len(resp.Results) > 0 {
				return resp, nil
			}
			if emptyResp == nil {
				emptyResp = resp
			}
			continue
		}
		if ctx.Err() == nil && provider.IsProviderFault(err) {
			r.searchStats.RecordFailure(p.Name())
		}
		errMsg := "nil response"
		if err != nil {
			errMsg = provider.RedactAttemptError(err)
		}
		trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
			Provider:  p.Name(),
			ElapsedMs: elapsed.Milliseconds(),
			Error:     errMsg,
		})
		failures = append(failures, fmt.Sprintf("%s: %s", p.Name(), errMsg))
		if ctx.Err() != nil {
			break
		}
	}
	if emptyResp != nil {
		return emptyResp, nil
	}
	return nil, fmt.Errorf("all search providers failed (%s)", strings.Join(failures, "; "))
}

func (r *Router) searchHedged(ctx context.Context, req provider.SearchRequest, chain []provider.Searcher, trace *provider.RoutingTrace) (*provider.SearchResponse, error) {
	if len(chain) <= 1 {
		return r.searchSequential(ctx, req, chain, trace)
	}
	type outcome struct {
		idx     int
		name    string
		resp    *provider.SearchResponse
		err     error
		elapsed time.Duration
	}

	delay := r.cfg.Routing.HedgeDelay
	if r.cfg.Routing.AdaptiveHedge {
		delay = r.searchStats.DynamicHedgeDelay(chain[0].Name(), r.cfg.Routing.HedgeDelay)
	}
	trace.HedgeDelayMs = delay.Milliseconds()

	hedgeCtx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	ch := make(chan outcome, 2)
	launch := func(idx int, p provider.Searcher) {
		go func() {
			start := time.Now()
			name := p.Name()
			defer func() {
				if recovered := recover(); recovered != nil {
					ch <- outcome{idx: idx, name: name, err: fmt.Errorf("provider panic: %v", recovered), elapsed: time.Since(start)}
				}
			}()
			pCtx, cancel := context.WithTimeout(hedgeCtx, r.cfg.Server.ProviderTimeout)
			defer cancel()
			resp, err := p.Search(pCtx, req)
			ch <- outcome{idx: idx, name: name, resp: resp, err: err, elapsed: time.Since(start)}
		}()
	}

	launch(0, chain[0])
	started := 1
	timer := time.NewTimer(delay)
	defer timer.Stop()

	var failures []string
	var emptyResp *provider.SearchResponse
	finished := 0

	for finished < started {
		select {
		case res := <-ch:
			finished++
			if res.err == nil && res.resp != nil {
				r.searchStats.RecordSuccess(res.name, res.elapsed)
				trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
					Provider:  res.name,
					KeyHint:   res.resp.KeyHint,
					ElapsedMs: res.elapsed.Milliseconds(),
					Hits:      len(res.resp.Results),
				})
				if len(res.resp.Results) > 0 {
					cancelAll()
					return res.resp, nil
				}
				if emptyResp == nil {
					emptyResp = res.resp
				}
				if started < 2 && ctx.Err() == nil {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					launch(1, chain[1])
					started = 2
				}
				continue
			}
			// Only penalize real provider faults, not sibling cancellation or 400 input errors.
			if hedgeCtx.Err() == nil && ctx.Err() == nil && provider.IsProviderFault(res.err) {
				r.searchStats.RecordFailure(res.name)
			}
			errMsg := "nil response"
			if res.err != nil {
				errMsg = provider.RedactAttemptError(res.err)
			}
			trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
				Provider:  res.name,
				ElapsedMs: res.elapsed.Milliseconds(),
				Error:     errMsg,
			})
			failures = append(failures, fmt.Sprintf("%s: %s", res.name, errMsg))

			if started < 2 && ctx.Err() == nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				launch(1, chain[1])
				started = 2
			}
		case <-timer.C:
			if started < 2 && ctx.Err() == nil {
				launch(1, chain[1])
				started = 2
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if len(chain) > 2 && ctx.Err() == nil {
		resp, err := r.searchSequential(ctx, req, chain[2:], trace)
		if err == nil && resp != nil {
			if len(resp.Results) > 0 || emptyResp == nil {
				return resp, nil
			}
			return emptyResp, nil
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	if emptyResp != nil {
		return emptyResp, nil
	}

	return nil, fmt.Errorf("all search providers failed (%s)", strings.Join(failures, "; "))
}

func (r *Router) searchFused(ctx context.Context, req provider.SearchRequest, chain []provider.Searcher, trace *provider.RoutingTrace) (*provider.SearchResponse, error) {
	type outcome struct {
		name    string
		resp    *provider.SearchResponse
		err     error
		elapsed time.Duration
	}

	fanout := min(2, len(chain))
	startAll := time.Now()
	fuseCtx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	ch := make(chan outcome, fanout)
	weights := make(map[string]float64, fanout)

	for i := 0; i < fanout; i++ {
		p := chain[i]
		_, _, headroom := r.providerHeadroom(p)
		w := r.searchStats.AdaptiveScore(p.Name(), headroom)
		if w < 0.2 {
			w = 0.2
		}
		weights[p.Name()] = w

		go func(s provider.Searcher) {
			start := time.Now()
			name := s.Name()
			defer func() {
				if recovered := recover(); recovered != nil {
					ch <- outcome{name: name, err: fmt.Errorf("provider panic: %v", recovered), elapsed: time.Since(start)}
				}
			}()
			pCtx, cancel := context.WithTimeout(fuseCtx, r.cfg.Server.ProviderTimeout)
			defer cancel()
			resp, err := s.Search(pCtx, req)
			ch <- outcome{name: name, resp: resp, err: err, elapsed: time.Since(start)}
		}(p)
	}

	var (
		good       []*provider.SearchResponse
		emptyResp  *provider.SearchResponse
		failures   []string
		graceTimer *time.Timer
		graceCh    <-chan time.Time
	)
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	received := 0
	for received < fanout {
		select {
		case res := <-ch:
			received++
			if res.err == nil && res.resp != nil {
				r.searchStats.RecordSuccess(res.name, res.elapsed)
				trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
					Provider:  res.name,
					KeyHint:   res.resp.KeyHint,
					ElapsedMs: res.elapsed.Milliseconds(),
					Hits:      len(res.resp.Results),
				})
				good = append(good, res.resp)
				if len(res.resp.Results) == 0 && emptyResp == nil {
					emptyResp = res.resp
				}
				// Once the first provider returns results, bound waiting for stragglers by fusion_grace.
				if len(res.resp.Results) > 0 && graceTimer == nil && received < fanout && r.cfg.Routing.FusionGrace > 0 {
					graceTimer = time.NewTimer(r.cfg.Routing.FusionGrace)
					graceCh = graceTimer.C
				}
			} else {
				if fuseCtx.Err() == nil && ctx.Err() == nil && provider.IsProviderFault(res.err) {
					r.searchStats.RecordFailure(res.name)
				}
				errMsg := "nil response"
				if res.err != nil {
					errMsg = provider.RedactAttemptError(res.err)
				}
				trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
					Provider:  res.name,
					ElapsedMs: res.elapsed.Milliseconds(),
					Error:     errMsg,
				})
				failures = append(failures, fmt.Sprintf("%s: %s", res.name, errMsg))
			}
		case <-graceCh:
			cancelAll()
			received = fanout // stop waiting for straggler
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if len(good) > 0 {
		hasResults := false
		for _, resp := range good {
			if len(resp.Results) > 0 {
				hasResults = true
				break
			}
		}
		if hasResults {
			return query.FuseRRF(req.Query, good, weights, 0, time.Since(startAll)), nil
		}
	}

	if len(chain) > fanout && ctx.Err() == nil {
		resp, err := r.searchSequential(ctx, req, chain[fanout:], trace)
		if err == nil && resp != nil {
			if len(resp.Results) > 0 || emptyResp == nil {
				return resp, nil
			}
			return emptyResp, nil
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}

	if len(good) > 0 {
		return query.FuseRRF(req.Query, good, weights, 0, time.Since(startAll)), nil
	}

	return nil, fmt.Errorf("all search providers failed (%s)", strings.Join(failures, "; "))
}

// Fetch retrieves clean Markdown/text for a URL via policy-ranked providers with SSRF guard,
// singleflight deduplication, and TTL caching.
func (r *Router) fetchInternal(ctx context.Context, req provider.FetchRequest) (*provider.FetchResponse, error) {
	req.URL = strings.TrimSpace(req.URL)
	if _, _, err := netutil.ValidateTargetURL(ctx, req.URL, r.cfg.Fetch.AllowPrivateURLs, false); err != nil {
		return nil, err
	}
	presentationMax := req.MaxChars
	if presentationMax > 0 && r.cfg.Fetch.MaxCharsLimit > 0 && presentationMax > r.cfg.Fetch.MaxCharsLimit {
		presentationMax = r.cfg.Fetch.MaxCharsLimit
	}
	req.MaxChars = r.cfg.Fetch.MaxCharsLimit

	bypassCache := req.MaxAgeHours != nil && *req.MaxAgeHours <= 0
	cacheKey := buildFetchCacheKey(req)
	if !bypassCache {
		if cached, ok := r.getCachedFetch(cacheKey, req.MaxAgeHours); ok {
			r.fetchCacheHit.Add(1)
			cached = cloneFetchResponse(cached)
			cached.Cached = true
			if cached.Trace != nil {
				cached.Trace.Cached = true
			}
			applyFetchPresentationLimit(&cached, presentationMax)
			return &cached, nil
		}
	}
	if !r.cfg.Fetch.AllowPrivateURLs {
		if _, _, err := netutil.ValidateTargetURL(ctx, req.URL, false, true); err != nil {
			return nil, err
		}
	}

	sfKey := cacheKey
	if bypassCache {
		sfKey = fmt.Sprintf("live:%d:%s", time.Now().UnixNano(), cacheKey)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workCtx, flight, releaseFlight := r.acquireFlight(ctx, sfKey, false)
	defer releaseFlight()
	var ranAsLeader atomic.Bool
	ch := r.fetchSF.DoChan(sfKey, func() (result any, err error) {
		defer r.finishFlight(sfKey, false, flight)
		defer func() {
			if recovered := recover(); recovered != nil {
				result = nil
				err = fmt.Errorf("fetch pipeline panic: %v", recovered)
			}
		}()
		ranAsLeader.Store(true)
		chain, err := r.resolveFetchChain(req.Provider)
		if err != nil {
			return nil, err
		}
		chain = r.prependMatchingSpecialist(chain, req)

		names := make([]string, len(chain))
		for i, c := range chain {
			names[i] = c.Name()
		}
		trace := &provider.RoutingTrace{
			RequestID:      req.RequestID,
			DeadlineUnixMs: deadlineUnixMs(workCtx),
			Policy:         r.cfg.Routing.Policy,
			Strategy:       "single",
			CandidateOrder: names,
		}

		var failures []string
		for _, p := range chain {
			start := time.Now()
			attemptCtx, cancel := context.WithTimeout(workCtx, r.cfg.Server.ProviderTimeout)
			resp, err := p.Fetch(attemptCtx, req)
			cancel()
			elapsed := time.Since(start)

			if err == nil && resp != nil && strings.TrimSpace(resp.Content) != "" {
				if blockReason := detectFetchBlockPage(req.URL, resp); blockReason != "" {
					trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
						Provider:  p.Name(),
						KeyHint:   resp.KeyHint,
						ElapsedMs: elapsed.Milliseconds(),
						Error:     blockReason,
					})
					failures = append(failures, fmt.Sprintf("%s: %s", p.Name(), blockReason))
					continue
				}
				r.fetchStats.RecordSuccess(p.Name(), elapsed)
				trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
					Provider:  p.Name(),
					KeyHint:   resp.KeyHint,
					ElapsedMs: elapsed.Milliseconds(),
					Hits:      1,
				})
				if r.cfg.Fetch.MaxCharsLimit > 0 {
					resp.Content = truncateRunes(resp.Content, r.cfg.Fetch.MaxCharsLimit)
				}
				resp.Trace = trace
				if !bypassCache {
					r.putCachedFetch(cacheKey, cloneFetchResponse(*resp))
				}
				applyFetchPresentationLimit(resp, presentationMax)
				return resp, nil
			}
			if workCtx.Err() == nil && provider.IsProviderFault(err) {
				r.fetchStats.RecordFailure(p.Name())
			}
			errMsg := "empty content"
			if err != nil {
				errMsg = provider.RedactAttemptError(err)
			}
			trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
				Provider:  p.Name(),
				ElapsedMs: elapsed.Milliseconds(),
				Error:     errMsg,
			})
			failures = append(failures, fmt.Sprintf("%s: %s", p.Name(), errMsg))
			if workCtx.Err() != nil {
				break
			}
		}
		return nil, &FetchError{
			Err:   fmt.Errorf("all fetch providers failed for %s (%s)", netutil.RedactURL(req.URL), strings.Join(failures, "; ")),
			Trace: trace,
		}
	})

	var sfRes singleflight.Result
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case sfRes = <-ch:
	}
	if sfRes.Err != nil {
		return nil, sfRes.Err
	}
	out := cloneFetchResponse(*(sfRes.Val.(*provider.FetchResponse)))
	if sfRes.Shared && !ranAsLeader.Load() {
		r.coalescedCount.Add(1)
		if out.Trace != nil {
			out.Trace.Coalesced = true
		}
	}
	return &out, nil
}

func applyFetchPresentationLimit(resp *provider.FetchResponse, maxChars int) {
	if resp == nil || maxChars <= 0 {
		return
	}
	runes := []rune(resp.Content)
	if len(runes) > maxChars {
		resp.Content = string(runes[:maxChars])
	}
}

func (r *Router) fetchBatchInternal(ctx context.Context, reqs []provider.FetchRequest) ([]provider.BatchFetchItem, error) {
	if len(reqs) == 0 {
		return nil, errors.New("at least one URL is required")
	}
	if len(reqs) > MaxBatchFetchURLs {
		return nil, fmt.Errorf("batch fetch accepts at most %d URLs (got %d)", MaxBatchFetchURLs, len(reqs))
	}

	results := make([]provider.BatchFetchItem, len(reqs))
	concurrency := defaultBatchFetchConcurrency
	if len(reqs) < concurrency {
		concurrency = len(reqs)
	}
	sem := make(chan struct{}, concurrency)

	var wg sync.WaitGroup
	for i, req := range reqs {
		req.URL = strings.TrimSpace(req.URL)
		wg.Add(1)
		go func(idx int, sub provider.FetchRequest) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = provider.BatchFetchItem{
					URL: sub.URL, Err: ctx.Err(), Provider: sub.Provider,
					Prompt: sub.Prompt, ExtractDepth: sub.ExtractDepth, MaxAgeHours: sub.MaxAgeHours,
				}
				return
			}
			resp, err := r.fetchInternal(ctx, sub)
			var trace *provider.RoutingTrace
			if err != nil {
				var fetchErr *FetchError
				if errors.As(err, &fetchErr) {
					trace = fetchErr.Trace
				}
			}
			results[idx] = provider.BatchFetchItem{
				URL:          sub.URL,
				Response:     resp,
				Err:          err,
				Provider:     sub.Provider,
				Prompt:       sub.Prompt,
				ExtractDepth: sub.ExtractDepth,
				MaxAgeHours:  sub.MaxAgeHours,
				Trace:        trace,
			}
		}(i, req)
	}
	wg.Wait()

	succeeded := 0
	for _, item := range results {
		if item.Err == nil && item.Response != nil {
			succeeded++
		}
	}
	if succeeded == 0 {
		return results, fmt.Errorf("all %d URLs failed to fetch", len(results))
	}
	return results, nil
}

func (r *Router) resolveSearchChain(requested string) ([]provider.Searcher, error) {
	return r.resolveSearchChainWithHints(requested, query.Hints{})
}

func (r *Router) resolveSearchChainWithHints(requested string, hints query.Hints) ([]provider.Searcher, error) {
	reqName := strings.ToLower(strings.TrimSpace(requested))
	if reqName != "" && reqName != "auto" {
		p, ok := r.registry.Searcher(reqName)
		if !ok {
			return nil, fmt.Errorf("unknown search provider %q (available: %s)", requested, strings.Join(r.registry.SearcherNames(), ", "))
		}
		if !p.Configured() {
			return nil, fmt.Errorf("search provider %q is not configured (missing API key or disabled)", requested)
		}
		return []provider.Searcher{p}, nil
	}

	base := r.registry.Searchers(r.cfg.Routing.SearchOrder)
	if len(base) == 0 {
		return nil, errors.New("no search provider is configured (configure a provider API key or enable duck/searxng in config.yaml or environment)")
	}
	return r.rankSearchersWithHints(base, hints), nil
}

func (r *Router) resolveFetchChain(requested string) ([]provider.Fetcher, error) {
	reqName := strings.ToLower(strings.TrimSpace(requested))
	if reqName != "" && reqName != "auto" {
		p, ok := r.registry.Fetcher(reqName)
		if !ok {
			return nil, fmt.Errorf("unknown fetch provider %q (available: %s)", requested, strings.Join(r.registry.FetcherNames(), ", "))
		}
		if !p.Configured() {
			return nil, fmt.Errorf("fetch provider %q is not configured (missing API key or disabled)", requested)
		}
		return []provider.Fetcher{p}, nil
	}

	base := r.registry.Fetchers(r.cfg.Routing.FetchOrder)
	if len(base) == 0 {
		return nil, errors.New("no fetch provider is configured")
	}
	return r.rankFetchers(base), nil
}

func (r *Router) rankSearchers(base []provider.Searcher) []provider.Searcher {
	return r.rankSearchersWithHints(base, query.Hints{})
}

func (r *Router) rankSearchersWithHints(base []provider.Searcher, hints query.Hints) []provider.Searcher {
	if len(base) <= 1 {
		return base
	}
	orderIdx := make(map[string]int, len(base))
	for i, p := range base {
		orderIdx[p.Name()] = i
	}

	// Keep keyless fallback searchers (e.g. DuckDuckGo) behind healthy primary API
	// providers unless the user explicitly placed a fallback first or chose ordered policy.
	if r.cfg.Routing.Policy == "ordered" || isFallbackProvider(base[0]) {
		return r.sortSearchersOrdered(base, orderIdx)
	}

	var activePrimary, fallbacks, degradedPrimary []provider.Searcher
	for _, p := range base {
		if isFallbackProvider(p) {
			fallbacks = append(fallbacks, p)
			continue
		}
		if r.searchStats.IsCircuitOpen(p.Name()) || !r.hasHealthyCapacity(p) {
			degradedPrimary = append(degradedPrimary, p)
			continue
		}
		activePrimary = append(activePrimary, p)
	}
	if len(fallbacks) == 0 {
		return r.rankSearcherGroupWithHints(base, orderIdx, hints)
	}

	out := make([]provider.Searcher, 0, len(base))
	out = append(out, r.rankSearcherGroupWithHints(activePrimary, orderIdx, hints)...)
	out = append(out, r.rankSearcherGroupWithHints(fallbacks, orderIdx, hints)...)
	out = append(out, r.rankSearcherGroupWithHints(degradedPrimary, orderIdx, hints)...)
	return out
}

func (r *Router) sortSearchersOrdered(group []provider.Searcher, orderIdx map[string]int) []provider.Searcher {
	out := append([]provider.Searcher(nil), group...)
	sort.SliceStable(out, func(i, j int) bool {
		oi := r.searchStats.IsCircuitOpen(out[i].Name())
		oj := r.searchStats.IsCircuitOpen(out[j].Name())
		if oi != oj {
			return !oi
		}
		return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
	})
	return out
}

func (r *Router) rankSearcherGroup(group []provider.Searcher, orderIdx map[string]int) []provider.Searcher {
	return r.rankSearcherGroupWithHints(group, orderIdx, query.Hints{})
}

func (r *Router) rankSearcherGroupWithHints(group []provider.Searcher, orderIdx map[string]int, hints query.Hints) []provider.Searcher {
	if len(group) <= 1 {
		return append([]provider.Searcher(nil), group...)
	}

	out := append([]provider.Searcher(nil), group...)
	switch r.cfg.Routing.Policy {
	case "ordered":
		return r.sortSearchersOrdered(out, orderIdx)

	case "round_robin":
		shift := int((r.rrSearch.Add(1) - 1) % uint64(len(out)))
		rotated := make([]provider.Searcher, len(out))
		for i := range out {
			rotated[i] = out[(i+shift)%len(out)]
		}
		out = rotated

	case "fastest":
		sort.SliceStable(out, func(i, j int) bool {
			si := r.searchStats.Summary(out[i].Name())
			sj := r.searchStats.Summary(out[j].Name())
			if (si.CircuitState == "open") != (sj.CircuitState == "open") {
				return si.CircuitState != "open"
			}
			li := effectiveLatencyMs(si)
			lj := effectiveLatencyMs(sj)
			if li != lj {
				return li < lj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})

	case "cheapest":
		sort.SliceStable(out, func(i, j int) bool {
			hi, _, ri := r.providerHeadroom(out[i])
			hj, _, rj := r.providerHeadroom(out[j])
			if (hi > 0) != (hj > 0) {
				return hi > 0
			}
			if math.Abs(ri-rj) > 1e-6 {
				return ri > rj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})

	default: // adaptive
		sort.SliceStable(out, func(i, j int) bool {
			_, _, ri := r.providerHeadroom(out[i])
			_, _, rj := r.providerHeadroom(out[j])
			si := r.searchStats.AdaptiveScore(out[i].Name(), ri) + intentAffinityBonus(out[i].Name(), hints)
			sj := r.searchStats.AdaptiveScore(out[j].Name(), rj) + intentAffinityBonus(out[j].Name(), hints)
			if math.Abs(si-sj) > 1e-4 {
				return si > sj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})
	}
	return out
}

func isChineseGeneralQuery(hints query.Hints) bool {
	if hints.Language == "" && hints.Intent == "" && len(hints.AllowedDomains) == 0 {
		return false
	}
	if prefersGlobalOverChinese(hints.AllowedDomains) {
		return false
	}
	if locksChineseDomains(hints.AllowedDomains) {
		return true
	}
	return hints.Intent != query.IntentCodeDocs &&
		hints.Intent != query.IntentAcademic &&
		(hints.Language == "zh" || hints.Language == "mixed")
}

// applyChineseWeights reorders chain using smooth weighted round-robin (Nginx SWRR)
// across healthy weighted providers, keeping remaining weighted providers next for failover
// and all other providers after them in their existing order.
func (r *Router) applyChineseWeights(chain []provider.Searcher) ([]provider.Searcher, string) {
	weights := r.cfg.Routing.ChineseWeights
	if len(weights) == 0 || len(chain) == 0 {
		return chain, ""
	}
	orderIdx := make(map[string]int, len(r.cfg.Routing.SearchOrder))
	for i, name := range r.cfg.Routing.SearchOrder {
		orderIdx[name] = i
	}
	rankOf := func(name string) int {
		if idx, ok := orderIdx[name]; ok {
			return idx
		}
		return len(orderIdx)
	}

	var eligible []provider.Searcher
	eligibleSet := make(map[string]struct{}, len(weights))
	for _, p := range chain {
		if p == nil || weights[p.Name()] <= 0 {
			continue
		}
		if r.searchStats.IsCircuitOpen(p.Name()) || !r.hasHealthyCapacity(p) {
			continue
		}
		eligible = append(eligible, p)
		eligibleSet[p.Name()] = struct{}{}
	}
	if len(eligible) == 0 {
		return chain, ""
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		ri, rj := rankOf(eligible[i].Name()), rankOf(eligible[j].Name())
		if ri != rj {
			return ri < rj
		}
		return eligible[i].Name() < eligible[j].Name()
	})

	r.cnWeightMu.Lock()
	if r.cnWeightCur == nil {
		r.cnWeightCur = make(map[string]int, len(weights))
	}
	totalWeight := 0
	for _, p := range eligible {
		w := weights[p.Name()]
		totalWeight += w
		r.cnWeightCur[p.Name()] += w
	}
	bestIdx := 0
	bestCur := r.cnWeightCur[eligible[0].Name()]
	for i := 1; i < len(eligible); i++ {
		if cur := r.cnWeightCur[eligible[i].Name()]; cur > bestCur {
			bestCur = cur
			bestIdx = i
		}
	}
	bestName := eligible[bestIdx].Name()
	r.cnWeightCur[bestName] -= totalWeight

	curSnapshot := make(map[string]int, len(eligible))
	for _, p := range eligible {
		curSnapshot[p.Name()] = r.cnWeightCur[p.Name()]
	}
	r.cnWeightMu.Unlock()

	orderedWeighted := make([]provider.Searcher, 0, len(eligible))
	orderedWeighted = append(orderedWeighted, eligible[bestIdx])
	restWeighted := make([]provider.Searcher, 0, len(eligible)-1)
	for i, p := range eligible {
		if i != bestIdx {
			restWeighted = append(restWeighted, p)
		}
	}
	sort.SliceStable(restWeighted, func(i, j int) bool {
		ci, cj := curSnapshot[restWeighted[i].Name()], curSnapshot[restWeighted[j].Name()]
		if ci != cj {
			return ci > cj
		}
		ri, rj := rankOf(restWeighted[i].Name()), rankOf(restWeighted[j].Name())
		if ri != rj {
			return ri < rj
		}
		return restWeighted[i].Name() < restWeighted[j].Name()
	})
	orderedWeighted = append(orderedWeighted, restWeighted...)

	out := make([]provider.Searcher, 0, len(chain))
	out = append(out, orderedWeighted...)
	for _, p := range chain {
		if _, ok := eligibleSet[p.Name()]; !ok {
			out = append(out, p)
		}
	}
	return out, bestName
}

// intentAffinityBonus applies a modest CN/EN language and intent boost in adaptive mode
// without overriding circuit breakers, exhausted pools, or explicit provider selection.
func intentAffinityBonus(providerName string, hints query.Hints) float64 {
	if hints.Language == "" && hints.Intent == "" && len(hints.AllowedDomains) == 0 {
		return 0
	}
	globalDomainLocked := prefersGlobalOverChinese(hints.AllowedDomains)
	chineseDomainLocked := locksChineseDomains(hints.AllowedDomains)
	if isChineseGeneralQuery(hints) {
		switch providerName {
		case "zhihu":
			if hints.CommunityHint {
				return 0.16
			}
			return 0.04
		case "zhihu_global":
			return 0.12
		case "doubao", "yuanbao":
			return 0.10
		default:
			return 0
		}
	}
	if globalDomainLocked || (!chineseDomainLocked && (hints.Language == "en" || hints.Intent == query.IntentCodeDocs || hints.Intent == query.IntentAcademic)) {
		switch providerName {
		case "keenable", "tavily", "exa", "firecrawl":
			return 0.08
		case "zhihu_global", "zhihu":
			return -0.08
		}
	}
	return 0
}

// prefersGlobalOverChinese reports whether allowed_domains exclusively targets
// non-Chinese sites (for example github.com or docs.python.org) where Zhihu
// indices are sparse and global engines should lead even for Chinese queries.
func prefersGlobalOverChinese(domains []string) bool {
	hasDomain, hasChinese := domainAffinity(domains)
	return hasDomain && !hasChinese
}

// locksChineseDomains reports whether allowed_domains includes a known Chinese site.
func locksChineseDomains(domains []string) bool {
	_, hasChinese := domainAffinity(domains)
	return hasChinese
}

func domainAffinity(domains []string) (hasDomain, hasChinese bool) {
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "www.")
		if d == "" {
			continue
		}
		hasDomain = true
		if isChineseSiteDomain(d) {
			hasChinese = true
		}
	}
	return hasDomain, hasChinese
}

func isChineseSiteDomain(d string) bool {
	return strings.HasSuffix(d, ".cn") ||
		d == "zhihu.com" || strings.HasSuffix(d, ".zhihu.com") ||
		d == "csdn.net" || strings.HasSuffix(d, ".csdn.net") ||
		d == "cnblogs.com" || strings.HasSuffix(d, ".cnblogs.com") ||
		d == "jianshu.com" || strings.HasSuffix(d, ".jianshu.com") ||
		d == "oschina.net" || strings.HasSuffix(d, ".oschina.net") ||
		d == "segmentfault.com" || strings.HasSuffix(d, ".segmentfault.com") ||
		d == "bilibili.com" || strings.HasSuffix(d, ".bilibili.com") ||
		d == "weibo.com" || strings.HasSuffix(d, ".weibo.com") ||
		d == "baidu.com" || strings.HasSuffix(d, ".baidu.com") ||
		d == "douban.com" || strings.HasSuffix(d, ".douban.com") ||
		d == "qq.com" || strings.HasSuffix(d, ".qq.com") ||
		d == "163.com" || strings.HasSuffix(d, ".163.com") ||
		d == "gitee.com" || strings.HasSuffix(d, ".gitee.com") ||
		d == "aliyun.com" || strings.HasSuffix(d, ".aliyun.com") ||
		d == "tencent.com" || strings.HasSuffix(d, ".tencent.com")
}

func isChineseGeneralProvider(name string) bool {
	switch name {
	case "zhihu", "zhihu_global", "yuanbao", "doubao":
		return true
	default:
		return false
	}
}

func (r *Router) chainHasHealthyGlobalTechProvider(chain []provider.Searcher) bool {
	for _, p := range chain {
		if p == nil {
			continue
		}
		switch p.Name() {
		case "keenable", "tavily", "exa", "firecrawl":
			if !r.searchStats.IsCircuitOpen(p.Name()) && r.hasHealthyCapacity(p) {
				return true
			}
		}
	}
	return false
}

func traceHasAttemptErrors(trace *provider.RoutingTrace) bool {
	if trace == nil {
		return false
	}
	for _, attempt := range trace.Attempts {
		if attempt.Error != "" {
			return true
		}
	}
	return false
}

// decisionCandidates returns healthy primary searchers eligible for decision-model routing,
// including configured Zhihu site search for general/community queries (not code/docs,
// academic, or global-domain-locked queries).
func (r *Router) decisionCandidates(ruleChain []provider.Searcher, hints query.Hints) (map[string]provider.Searcher, []string) {
	byName := make(map[string]provider.Searcher, len(ruleChain)+1)
	var names []string
	add := func(p provider.Searcher) {
		if p == nil || !p.Configured() || isFallbackProvider(p) {
			return
		}
		if r.searchStats.IsCircuitOpen(p.Name()) || !r.hasHealthyCapacity(p) {
			return
		}
		if _, exists := byName[p.Name()]; exists {
			return
		}
		byName[p.Name()] = p
		names = append(names, p.Name())
	}
	for _, p := range ruleChain {
		add(p)
	}
	allowZhihuSite := hints.Intent != query.IntentCodeDocs &&
		hints.Intent != query.IntentAcademic &&
		!prefersGlobalOverChinese(hints.AllowedDomains)
	if allowZhihuSite {
		if zh, ok := r.registry.Searcher("zhihu"); ok {
			add(zh)
		}
	}
	return byName, names
}

func (r *Router) applyDecisionToChain(ruleChain []provider.Searcher, candProviders map[string]provider.Searcher, candNames []string, dec *DecisionResult) []provider.Searcher {
	if dec == nil || dec.Provider == "" {
		return ruleChain
	}
	inRule := make(map[string]int, len(ruleChain))
	for i, p := range ruleChain {
		inRule[p.Name()] = i
	}

	var ranked []provider.Searcher
	seen := make(map[string]struct{}, len(ruleChain)+1)
	for _, name := range candNames {
		p, ok := candProviders[name]
		if !ok {
			continue
		}
		_, wasInRule := inRule[name]
		// Only pull non-search_order providers (like zhihu site search) into the execution chain
		// when the decision model actively selected them or gave them meaningful probability.
		if !wasInRule && name != dec.Provider && dec.Probabilities[name] < 0.20 {
			continue
		}
		ranked = append(ranked, p)
		seen[name] = struct{}{}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		ni, nj := ranked[i].Name(), ranked[j].Name()
		if (ni == dec.Provider) != (nj == dec.Provider) {
			return ni == dec.Provider
		}
		pi, pj := dec.Probabilities[ni], dec.Probabilities[nj]
		if math.Abs(pi-pj) > 1e-6 {
			return pi > pj
		}
		idxI, okI := inRule[ni]
		if !okI {
			idxI = len(ruleChain)
		}
		idxJ, okJ := inRule[nj]
		if !okJ {
			idxJ = len(ruleChain)
		}
		if idxI != idxJ {
			return idxI < idxJ
		}
		return ni < nj
	})

	for _, p := range ruleChain {
		if _, ok := seen[p.Name()]; ok {
			continue
		}
		ranked = append(ranked, p)
	}
	return ranked
}

func timeRangeToDays(tr string) int {
	switch tr {
	case "day":
		return 1
	case "week":
		return 7
	case "month":
		return 30
	case "year":
		return 365
	default:
		return 0
	}
}

func (r *Router) rankFetchers(base []provider.Fetcher) []provider.Fetcher {
	if len(base) <= 1 {
		return base
	}
	// Separate API extractors from fallback fetchers (e.g. local) unless explicitly ordered first.
	if isFallbackProvider(base[0]) || r.cfg.Routing.Policy == "ordered" {
		return base
	}

	var apis []provider.Fetcher
	var local []provider.Fetcher
	for _, f := range base {
		if isFallbackProvider(f) {
			local = append(local, f)
		} else {
			apis = append(apis, f)
		}
	}
	if len(apis) <= 1 {
		return append(apis, local...)
	}

	orderIdx := make(map[string]int, len(apis))
	for i, p := range apis {
		orderIdx[p.Name()] = i
	}

	switch r.cfg.Routing.Policy {
	case "round_robin":
		shift := int((r.rrFetch.Add(1) - 1) % uint64(len(apis)))
		rotated := make([]provider.Fetcher, len(apis))
		for i := range apis {
			rotated[i] = apis[(i+shift)%len(apis)]
		}
		apis = rotated

	case "fastest":
		sort.SliceStable(apis, func(i, j int) bool {
			si := r.fetchStats.Summary(apis[i].Name())
			sj := r.fetchStats.Summary(apis[j].Name())
			if (si.CircuitState == "open") != (sj.CircuitState == "open") {
				return si.CircuitState != "open"
			}
			li := effectiveLatencyMs(si)
			lj := effectiveLatencyMs(sj)
			if li != lj {
				return li < lj
			}
			return orderIdx[apis[i].Name()] < orderIdx[apis[j].Name()]
		})

	case "cheapest":
		sort.SliceStable(apis, func(i, j int) bool {
			hi, _, ri := r.providerHeadroom(apis[i])
			hj, _, rj := r.providerHeadroom(apis[j])
			if (hi > 0) != (hj > 0) {
				return hi > 0
			}
			if math.Abs(ri-rj) > 1e-6 {
				return ri > rj
			}
			return orderIdx[apis[i].Name()] < orderIdx[apis[j].Name()]
		})

	default: // adaptive
		sort.SliceStable(apis, func(i, j int) bool {
			_, _, ri := r.providerHeadroom(apis[i])
			_, _, rj := r.providerHeadroom(apis[j])
			si := r.fetchStats.AdaptiveScore(apis[i].Name(), ri)
			sj := r.fetchStats.AdaptiveScore(apis[j].Name(), rj)
			if math.Abs(si-sj) > 1e-4 {
				return si > sj
			}
			return orderIdx[apis[i].Name()] < orderIdx[apis[j].Name()]
		})
	}
	return append(apis, local...)
}

func (r *Router) providerHeadroom(p provider.Provider) (int, int, float64) {
	if pa, ok := p.(provider.PoolAware); ok {
		return pa.Headroom()
	}
	if p.Configured() {
		if isFallbackProvider(p) {
			return 1, 1, 0.2
		}
		return 1, 1, 0.8
	}
	return 0, 0, 0
}

func (r *Router) hasHealthyCapacity(p provider.Provider) bool {
	healthy, total, _ := r.providerHeadroom(p)
	return total == 0 || healthy > 0
}

func isFallbackProvider(p provider.Provider) bool {
	fb, ok := p.(provider.FallbackProvider)
	return ok && fb.IsFallback()
}

func (r *Router) allProviders() []provider.Provider {
	return r.registry.Providers()
}

func effectiveLatencyMs(s stats.Summary) int64 {
	if s.Samples == 0 || s.P50Ms <= 0 {
		return 1500 // neutral prior so unseen providers remain eligible
	}
	return s.P50Ms
}

func buildSearchCacheKey(req provider.SearchRequest, strategy string) string {
	allowed := append([]string(nil), req.AllowedDomains...)
	blocked := append([]string(nil), req.BlockedDomains...)
	sort.Strings(allowed)
	sort.Strings(blocked)
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(req.Provider)),
		strategy,
		req.Query,
		fmt.Sprintf("%d", req.Count),
		strings.Join(allowed, ","),
		strings.Join(blocked, ","),
		fmt.Sprintf("%d", req.RecencyDays),
		strings.ToLower(strings.TrimSpace(req.TimeRange)),
		strings.ToLower(strings.TrimSpace(req.SearchDepth)),
		strings.ToLower(strings.TrimSpace(req.Mode)),
		strings.ToLower(strings.TrimSpace(req.ContextSize)),
	}, "\x00")
}

func buildFetchCacheKey(req provider.FetchRequest) string {
	maxAge := "nil"
	if req.MaxAgeHours != nil {
		maxAge = strconv.FormatFloat(*req.MaxAgeHours, 'g', -1, 64)
	}
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(req.Provider)),
		req.URL,
		strings.TrimSpace(req.Prompt),
		strings.ToLower(strings.TrimSpace(req.ExtractDepth)),
		maxAge,
	}, "\x00")
}

func (r *Router) getCachedSearch(key string) (provider.SearchResponse, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	ent, ok := r.searchCache[key]
	if !ok {
		return provider.SearchResponse{}, false
	}
	if r.now().After(ent.expiresAt) {
		delete(r.searchCache, key)
		r.cacheBytes -= ent.sizeBytes
		return provider.SearchResponse{}, false
	}
	return cloneSearchResponse(ent.resp), true
}

func (r *Router) getCachedFetch(key string, maxAgeHours *float64) (provider.FetchResponse, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	ent, ok := r.fetchCache[key]
	if !ok {
		return provider.FetchResponse{}, false
	}
	now := r.now()
	if now.After(ent.expiresAt) || (maxAgeHours != nil && *maxAgeHours > 0 && now.Sub(ent.createdAt) > time.Duration(*maxAgeHours*float64(time.Hour))) {
		delete(r.fetchCache, key)
		r.cacheBytes -= ent.sizeBytes
		return provider.FetchResponse{}, false
	}
	// Keep the cache TTL fixed from insertion time. A hit must not keep stale
	// content alive indefinitely under repeated access.
	return ent.resp, true
}

func (r *Router) putCachedSearch(key string, resp provider.SearchResponse) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	r.removeExpiredCachesLocked()
	if old, ok := r.searchCache[key]; ok {
		r.cacheBytes -= old.sizeBytes
		delete(r.searchCache, key)
	}
	size := searchResponseSize(resp)
	if size > r.cfg.Routing.CacheMaxBytes {
		return
	}
	for len(r.searchCache) >= 128 || r.cacheBytes+size > r.cfg.Routing.CacheMaxBytes {
		if !r.evictOldestCacheLocked() {
			return
		}
	}
	r.searchCache[key] = searchCacheEntry{
		resp:      resp,
		expiresAt: r.now().Add(r.cfg.Routing.SearchCacheTTL),
		sizeBytes: size,
	}
	r.cacheBytes += size
}

func (r *Router) putCachedFetch(key string, resp provider.FetchResponse) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	r.removeExpiredCachesLocked()
	if old, ok := r.fetchCache[key]; ok {
		r.cacheBytes -= old.sizeBytes
		delete(r.fetchCache, key)
	}
	size := fetchResponseSize(resp)
	if size > r.cfg.Routing.CacheMaxBytes {
		return
	}
	for len(r.fetchCache) >= r.cfg.Fetch.CacheMaxEntries || r.cacheBytes+size > r.cfg.Routing.CacheMaxBytes {
		if !r.evictOldestCacheLocked() {
			return
		}
	}
	now := r.now()
	r.fetchCache[key] = fetchCacheEntry{
		resp:      resp,
		createdAt: now,
		expiresAt: now.Add(r.cfg.Fetch.CacheTTL),
		sizeBytes: size,
	}
	r.cacheBytes += size
}

func (r *Router) removeExpiredCachesLocked() {
	now := r.now()
	for key, ent := range r.searchCache {
		if now.After(ent.expiresAt) {
			delete(r.searchCache, key)
			r.cacheBytes -= ent.sizeBytes
		}
	}
	for key, ent := range r.imageCache {
		if now.After(ent.expiresAt) {
			delete(r.imageCache, key)
			r.cacheBytes -= ent.sizeBytes
		}
	}
	for key, ent := range r.fetchCache {
		if now.After(ent.expiresAt) {
			delete(r.fetchCache, key)
			r.cacheBytes -= ent.sizeBytes
		}
	}
	if r.cacheBytes < 0 {
		r.cacheBytes = 0
	}
}

func (r *Router) evictOldestCacheLocked() bool {
	var (
		kind      string
		searchKey string
		imageKey  string
		fetchKey  string
		oldest    time.Time
	)
	for key, ent := range r.searchCache {
		if kind == "" || ent.expiresAt.Before(oldest) {
			kind, searchKey, oldest = "search", key, ent.expiresAt
		}
	}
	for key, ent := range r.imageCache {
		if kind == "" || ent.expiresAt.Before(oldest) {
			kind, imageKey, oldest = "image", key, ent.expiresAt
		}
	}
	for key, ent := range r.fetchCache {
		if kind == "" || ent.expiresAt.Before(oldest) {
			kind, fetchKey, oldest = "fetch", key, ent.expiresAt
		}
	}
	switch kind {
	case "search":
		ent := r.searchCache[searchKey]
		delete(r.searchCache, searchKey)
		r.cacheBytes -= ent.sizeBytes
	case "image":
		ent := r.imageCache[imageKey]
		delete(r.imageCache, imageKey)
		r.cacheBytes -= ent.sizeBytes
	case "fetch":
		ent := r.fetchCache[fetchKey]
		delete(r.fetchCache, fetchKey)
		r.cacheBytes -= ent.sizeBytes
	default:
		return false
	}
	if r.cacheBytes < 0 {
		r.cacheBytes = 0
	}
	return true
}

func searchResponseSize(resp provider.SearchResponse) int64 {
	size := int64(len(resp.Provider) + len(resp.KeyHint) + len(resp.Query) + 64)
	for _, result := range resp.Results {
		size += int64(len(result.Title) + len(result.URL) + len(result.Snippet) + len(result.PublishedAt) + 64)
		for _, source := range result.Sources {
			size += int64(len(source))
		}
	}
	return size
}

func fetchResponseSize(resp provider.FetchResponse) int64 {
	return int64(len(resp.Provider) + len(resp.KeyHint) + len(resp.URL) + len(resp.Title) + len(resp.Content) + 64)
}

func cloneSearchResponse(in provider.SearchResponse) provider.SearchResponse {
	out := in
	if in.FusedProviders != nil {
		out.FusedProviders = append([]string(nil), in.FusedProviders...)
	}
	if in.Results != nil {
		out.Results = make([]provider.SearchResult, len(in.Results))
		for i, res := range in.Results {
			out.Results[i] = res
			if res.Sources != nil {
				out.Results[i].Sources = append([]string(nil), res.Sources...)
			}
		}
	}
	if in.Trace != nil {
		tr := *in.Trace
		if in.Trace.CandidateOrder != nil {
			tr.CandidateOrder = append([]string(nil), in.Trace.CandidateOrder...)
		}
		if in.Trace.Attempts != nil {
			tr.Attempts = append([]provider.AttemptTrace(nil), in.Trace.Attempts...)
		}
		out.Trace = &tr
	}
	return out
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			v := strings.ToLower(strings.TrimSpace(item))
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func cloneFetchResponse(in provider.FetchResponse) provider.FetchResponse {
	out := in
	if in.Trace != nil {
		tr := *in.Trace
		if in.Trace.CandidateOrder != nil {
			tr.CandidateOrder = append([]string(nil), in.Trace.CandidateOrder...)
		}
		if in.Trace.Attempts != nil {
			tr.Attempts = append([]provider.AttemptTrace(nil), in.Trace.Attempts...)
		}
		out.Trace = &tr
	}
	return out
}

func isAuthOrChallengePath(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	if strings.HasPrefix(p, "/cdn-cgi/challenge") {
		return true
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	switch segs[0] {
	case "signin", "sign-in", "login", "log-in", "unhuman", "captcha", "challenge":
		return true
	case "account", "accounts", "users", "user", "auth", "oauth", "sso":
		if len(segs) > 1 {
			switch segs[1] {
			case "signin", "sign-in", "login", "log-in", "unhuman", "captcha", "challenge", "sign_in", "log_in":
				return true
			}
		}
	}
	return false
}

// detectFetchBlockPage identifies high-confidence anti-bot challenge or login-wall
// interstitials so web_fetch fails over to another extractor instead of caching garbage.
// xTwitterDomainRe matches complete x.com/twitter.com host labels, including optional subdomains.
// It rejects substrings such as x.computer and notwitter.com.
var (
	xTwitterWordRe       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(twitter|tweets?)(?:$|[^a-z0-9_])`)
	xTwitterDomainRe     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_.-])(?:[a-z0-9-]+\.)*(?:x\.com|twitter\.com)(?:$|[^a-z0-9_.-])`)
	negatedSiteTokenRe   = regexp.MustCompile(`(?i)(?:^|\s)-site:\S+`)
	fetchTargetWarningRe = regexp.MustCompile(`(?im)^Warning:\s*Target URL returned error\s+(401|403|404|410|429|451|5\d\d)\b[^\r\n]*`)
)

func (r *Router) prependMatchingSpecialist(chain []provider.Fetcher, req provider.FetchRequest) []provider.Fetcher {
	if req.Provider != "" && !strings.EqualFold(req.Provider, "auto") {
		return chain
	}
	// Strip any URLMatcher (e.g. specialist listed in routing.fetch_order) that
	// does not support this URL so non-matching URLs never emit wasted HTTP 400 attempts.
	filtered := make([]provider.Fetcher, 0, len(chain))
	for _, f := range chain {
		if matcher, ok := f.(provider.URLMatcher); ok && !matcher.SupportsURL(req.URL) {
			continue
		}
		filtered = append(filtered, f)
	}
	if strings.TrimSpace(req.Prompt) != "" || !r.cfg.Fetch.SpecialistsEnabled() {
		return filtered
	}
	spec, ok := r.registry.Fetcher("specialist")
	if !ok || !spec.Configured() || r.fetchStats.IsCircuitOpen(spec.Name()) {
		return filtered
	}
	matcher, ok := spec.(provider.URLMatcher)
	if !ok || !matcher.SupportsURL(req.URL) {
		return filtered
	}
	out := make([]provider.Fetcher, 0, len(filtered)+1)
	out = append(out, spec)
	for _, f := range filtered {
		if f.Name() != spec.Name() {
			out = append(out, f)
		}
	}
	return out
}

func prependSearcher(chain []provider.Searcher, head provider.Searcher) []provider.Searcher {
	out := make([]provider.Searcher, 0, len(chain)+1)
	out = append(out, head)
	for _, s := range chain {
		if s.Name() != head.Name() {
			out = append(out, s)
		}
	}
	return out
}

func isXTwitterHost(raw string) bool {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.TrimPrefix(norm, "https://")
	norm = strings.TrimPrefix(norm, "http://")
	if idx := strings.IndexByte(norm, '/'); idx >= 0 {
		norm = norm[:idx]
	}
	norm = strings.TrimPrefix(norm, "*.")
	return norm == "x.com" || strings.HasSuffix(norm, ".x.com") || norm == "twitter.com" || strings.HasSuffix(norm, ".twitter.com")
}

func isExplicitXTwitterQuery(req provider.SearchRequest) bool {
	for _, d := range req.BlockedDomains {
		if isXTwitterHost(d) {
			return false
		}
	}
	if len(req.AllowedDomains) > 0 {
		for _, d := range req.AllowedDomains {
			if isXTwitterHost(d) {
				return true
			}
		}
		// Explicit non-X domain lock (e.g. site:docs.go.dev twitter oauth) should
		// not be overridden by Grok X/Twitter auto-pinning.
		return false
	}
	q := strings.ToLower(strings.TrimSpace(req.Query))
	if q == "" {
		return false
	}
	// Strip explicit negative site filters (e.g. "-site:x.com") so queries that
	// exclude X/Twitter do not route to Grok even when query_hints is disabled.
	q = strings.TrimSpace(negatedSiteTokenRe.ReplaceAllString(q, " "))
	if xTwitterDomainRe.MatchString(q) {
		return true
	}
	for _, kw := range []string{"推特", "推文", "发推", "x平台"} {
		if strings.Contains(q, kw) {
			return true
		}
	}
	return xTwitterWordRe.MatchString(q)
}

func detectFetchBlockPage(requestedURL string, resp *provider.FetchResponse) string {
	if resp == nil {
		return ""
	}
	if strings.EqualFold(resp.Provider, "jina") {
		if trimmedBody := strings.TrimSpace(resp.Content); trimmedBody != "" {
			prefix := truncateRunes(trimmedBody, 600)
			if m := fetchTargetWarningRe.FindString(prefix); m != "" {
				return fmt.Sprintf("reader reported target error (%s)", strings.TrimSpace(m))
			}
		}
	}
	reqIsAuth := isAuthOrChallengePath(requestedURL)
	if !reqIsAuth && resp.URL != "" && isAuthOrChallengePath(resp.URL) {
		return "blocked/login page (redirected to auth/challenge URL)"
	}
	bodyRunes := len([]rune(strings.TrimSpace(resp.Content)))
	titleLow := strings.ToLower(strings.TrimSpace(resp.Title))
	if !reqIsAuth && bodyRunes < 800 && titleLow != "" {
		if strings.HasPrefix(titleLow, "sign in to") {
			return "blocked/challenge page (title matched \"sign in to\")"
		}
		for _, marker := range []string{
			"just a moment",
			"attention required",
			"access denied",
			"verify you are human",
			"safety check",
			"security check",
			"安全验证",
			"人机验证",
			"验证您是真人",
			"登录知乎",
			"登录 - 知乎",
		} {
			if strings.Contains(titleLow, marker) {
				return fmt.Sprintf("blocked/challenge page (title matched %q)", marker)
			}
		}
	}
	if !reqIsAuth && bodyRunes < 300 {
		bodyLow := strings.ToLower(strings.TrimSpace(resp.Content))
		for _, marker := range []string{
			"安全验证",
			"safety check",
			"please verify you are human",
			"enable javascript and cookies to continue",
			"checking your browser",
			"登录即可查看",
			"登录后查看更多",
		} {
			if strings.Contains(bodyLow, marker) {
				return fmt.Sprintf("blocked/challenge page (short interstitial matched %q)", marker)
			}
		}
	}
	return ""
}

func applySearchContextSize(resp *provider.SearchResponse, queryText, size string) {
	if resp == nil {
		return
	}
	maxSnippet := 1500
	switch size {
	case "low":
		maxSnippet = 600
	case "medium", "":
		maxSnippet = 1500
	case "high":
		maxSnippet = 3000
	default:
		return
	}
	q := strings.TrimSpace(queryText)
	if q == "" {
		q = strings.TrimSpace(resp.Query)
	}
	for i := range resp.Results {
		resp.Results[i].Snippet = reader.ExtractSnippet(resp.Results[i].Snippet, q, maxSnippet)
	}
}

func truncateRunes(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range text {
		if count == maxRunes {
			return text[:i]
		}
		count++
	}
	return text
}

// ImageSearch executes an image search with TTL caching, singleflight coalescing,
// policy-ranked provider selection (via routing.image_search_order or search_order),
// dedicated 24h rolling stats, explain tracing, and sequential failover.
func (r *Router) ImageSearch(ctx context.Context, req provider.ImageSearchRequest) (*provider.ImageSearchResponse, error) {
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		return nil, errors.New("image query is required")
	}
	if req.Count <= 0 {
		req.Count = 10
	}
	if req.Count > 20 {
		req.Count = 20
	}

	cacheKey := buildImageSearchCacheKey(req)
	if !req.NoCache && r.cfg.Routing.SearchCacheTTL > 0 {
		if cached, ok := r.getCachedImageSearch(cacheKey); ok {
			r.imageCacheHit.Add(1)
			cached.Cached = true
			if cached.Trace != nil {
				tr := *cached.Trace
				tr.Cached = true
				cached.Trace = &tr
			}
			return &cached, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sfKey := cacheKey
	if req.NoCache {
		sfKey = fmt.Sprintf("live:%d:%s", time.Now().UnixNano(), cacheKey)
	}
	workCtx, flight, releaseFlight := r.acquireImageFlight(ctx, sfKey)
	defer releaseFlight()

	var ranAsLeader atomic.Bool
	ch := r.imageSF.DoChan(sfKey, func() (result any, err error) {
		defer r.finishImageFlight(sfKey, flight)
		defer func() {
			if recovered := recover(); recovered != nil {
				result = nil
				err = fmt.Errorf("image search pipeline panic: %v", recovered)
			}
		}()
		ranAsLeader.Store(true)

		chain, err := r.resolveImageSearchChain(req.Provider, req.Query)
		if err != nil {
			return nil, err
		}

		names := make([]string, len(chain))
		for i, p := range chain {
			names[i] = p.Name()
		}
		trace := &provider.RoutingTrace{
			RequestID:      req.RequestID,
			DeadlineUnixMs: deadlineUnixMs(workCtx),
			Policy:         r.cfg.Routing.Policy,
			Strategy:       "single",
			CandidateOrder: names,
		}

		var failures []string
		var lastEmpty *provider.ImageSearchResponse
		for _, p := range chain {
			start := time.Now()
			attemptCtx, cancel := context.WithTimeout(workCtx, r.cfg.Server.ProviderTimeout)
			resp, err := p.SearchImages(attemptCtx, req)
			cancel()
			elapsed := time.Since(start)

			if err == nil && resp != nil {
				r.imageStats.RecordSuccess(p.Name(), elapsed)
				resp.Elapsed = elapsed
				resp.ElapsedMs = elapsed.Milliseconds()
				trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
					Provider:  p.Name(),
					KeyHint:   resp.KeyHint,
					ElapsedMs: elapsed.Milliseconds(),
					Hits:      len(resp.Results),
				})
				if len(resp.Results) > 0 {
					resp.Trace = trace
					if !req.NoCache && r.cfg.Routing.SearchCacheTTL > 0 {
						r.putCachedImageSearch(cacheKey, cloneImageSearchResponse(*resp))
					}
					return resp, nil
				}
				lastEmpty = resp
				continue
			}

			if workCtx.Err() == nil && provider.IsProviderFault(err) {
				r.imageStats.RecordFailure(p.Name())
			}
			errMsg := "nil response"
			if err != nil {
				errMsg = provider.RedactAttemptError(err)
			}
			trace.Attempts = append(trace.Attempts, provider.AttemptTrace{
				Provider:  p.Name(),
				ElapsedMs: elapsed.Milliseconds(),
				Error:     errMsg,
			})
			failures = append(failures, fmt.Sprintf("%s: %s", p.Name(), errMsg))
			if workCtx.Err() != nil {
				break
			}
		}
		if lastEmpty != nil {
			lastEmpty.Trace = trace
			if len(failures) == 0 && !req.NoCache && r.cfg.Routing.SearchCacheTTL > 0 {
				r.putCachedImageSearch(cacheKey, cloneImageSearchResponse(*lastEmpty))
			}
			return lastEmpty, nil
		}
		return nil, fmt.Errorf("all image search providers failed (%s)", strings.Join(failures, "; "))
	})

	var sfRes singleflight.Result
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case sfRes = <-ch:
	}
	if sfRes.Err != nil {
		return nil, sfRes.Err
	}

	out := cloneImageSearchResponse(*(sfRes.Val.(*provider.ImageSearchResponse)))
	if sfRes.Shared && !ranAsLeader.Load() {
		r.coalescedCount.Add(1)
		if out.Trace != nil {
			out.Trace.Coalesced = true
		}
	}
	return &out, nil
}

func (r *Router) acquireImageFlight(parent context.Context, key string) (context.Context, *imageFlightRef, func()) {
	r.imageFlightMu.Lock()
	defer r.imageFlightMu.Unlock()
	if flight, ok := r.imageFlight[key]; ok {
		flight.refs++
		return flight.ctx, flight, func() { r.releaseImageFlight(key, flight) }
	}
	timeout := r.cfg.Server.RequestTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
	flight := &imageFlightRef{ctx: ctx, cancel: cancel, refs: 1}
	r.imageFlight[key] = flight
	return ctx, flight, func() { r.releaseImageFlight(key, flight) }
}

func (r *Router) releaseImageFlight(key string, target *imageFlightRef) {
	r.imageFlightMu.Lock()
	defer r.imageFlightMu.Unlock()
	flight, ok := r.imageFlight[key]
	if !ok || flight != target {
		return
	}
	flight.refs--
	if flight.refs <= 0 {
		r.imageSF.Forget(key)
		delete(r.imageFlight, key)
		flight.cancel()
	}
}

func (r *Router) finishImageFlight(key string, target *imageFlightRef) {
	// The image flight is owned by its callers. releaseImageFlight performs the
	// final Forget/delete/cancel when the last caller leaves; normal completion
	// must not clear the singleflight key before DoChan broadcasts its result.
}

func (r *Router) effectiveImageSearchOrder() []string {
	if len(r.cfg.Routing.ImageSearchOrder) > 0 {
		return append([]string(nil), r.cfg.Routing.ImageSearchOrder...)
	}
	byName := make(map[string]provider.ImageSearcher)
	for _, p := range r.registry.Providers() {
		if img, ok := p.(provider.ImageSearcher); ok {
			byName[p.Name()] = img
		}
	}
	out := make([]string, 0, len(byName))
	seen := make(map[string]struct{}, len(byName))
	for _, name := range r.cfg.Routing.SearchOrder {
		if _, ok := byName[name]; ok {
			out = append(out, name)
			seen[name] = struct{}{}
		}
	}
	for _, p := range r.registry.Providers() {
		if _, ok := p.(provider.ImageSearcher); !ok {
			continue
		}
		if _, dup := seen[p.Name()]; dup {
			continue
		}
		out = append(out, p.Name())
	}
	return out
}

func (r *Router) resolveImageSearchChain(requested string, queryText string) ([]provider.ImageSearcher, error) {
	var allNames []string
	byName := make(map[string]provider.ImageSearcher)
	for _, p := range r.registry.Providers() {
		if img, ok := p.(provider.ImageSearcher); ok {
			byName[p.Name()] = img
			allNames = append(allNames, p.Name())
		}
	}

	reqName := strings.ToLower(strings.TrimSpace(requested))
	if reqName != "" && reqName != "auto" {
		img, ok := byName[reqName]
		if !ok {
			return nil, fmt.Errorf("unknown image search provider %q (available: %s)", requested, strings.Join(allNames, ", "))
		}
		if !img.Configured() {
			return nil, fmt.Errorf("image search provider %q is not configured (missing API key or disabled)", requested)
		}
		return []provider.ImageSearcher{img}, nil
	}

	order := r.cfg.Routing.ImageSearchOrder
	if len(order) == 0 {
		order = r.cfg.Routing.SearchOrder
	}
	var base []provider.ImageSearcher
	seen := make(map[string]struct{}, len(byName))
	for _, name := range order {
		img, ok := byName[name]
		if !ok || !img.Configured() {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		base = append(base, img)
	}
	if len(base) == 0 && len(r.cfg.Routing.ImageSearchOrder) == 0 {
		for _, p := range r.registry.Providers() {
			if !p.Configured() {
				continue
			}
			if img, ok := p.(provider.ImageSearcher); ok {
				base = append(base, img)
			}
		}
	}
	if len(base) == 0 {
		return nil, errors.New("no image search provider is configured")
	}

	// Skip providers that cannot satisfy the query constraints in automatic routing.
	compatible := make([]provider.ImageSearcher, 0, len(base))
	for _, p := range base {
		if p.Name() == "doubao" && len([]rune(queryText)) > 100 {
			continue
		}
		compatible = append(compatible, p)
	}
	if len(compatible) == 0 {
		return nil, errors.New("no image search provider supports the requested query constraints")
	}
	return r.rankImageSearchers(compatible), nil
}

func (r *Router) rankImageSearchers(base []provider.ImageSearcher) []provider.ImageSearcher {
	if len(base) <= 1 {
		return base
	}
	orderIdx := make(map[string]int, len(base))
	for i, p := range base {
		orderIdx[p.Name()] = i
	}
	if r.cfg.Routing.Policy == "ordered" || isFallbackProvider(base[0]) {
		return r.sortImageSearchersOrdered(base, orderIdx)
	}

	var activePrimary, fallbacks, degradedPrimary []provider.ImageSearcher
	for _, p := range base {
		if isFallbackProvider(p) {
			fallbacks = append(fallbacks, p)
			continue
		}
		if r.imageStats.IsCircuitOpen(p.Name()) || !r.hasHealthyCapacity(p) {
			degradedPrimary = append(degradedPrimary, p)
			continue
		}
		activePrimary = append(activePrimary, p)
	}
	if len(fallbacks) == 0 {
		return r.rankImageSearcherGroup(base, orderIdx)
	}

	out := make([]provider.ImageSearcher, 0, len(base))
	out = append(out, r.rankImageSearcherGroup(activePrimary, orderIdx)...)
	out = append(out, r.rankImageSearcherGroup(fallbacks, orderIdx)...)
	out = append(out, r.rankImageSearcherGroup(degradedPrimary, orderIdx)...)
	return out
}

func (r *Router) sortImageSearchersOrdered(group []provider.ImageSearcher, orderIdx map[string]int) []provider.ImageSearcher {
	out := append([]provider.ImageSearcher(nil), group...)
	sort.SliceStable(out, func(i, j int) bool {
		oi := r.imageStats.IsCircuitOpen(out[i].Name())
		oj := r.imageStats.IsCircuitOpen(out[j].Name())
		if oi != oj {
			return !oi
		}
		return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
	})
	return out
}

func (r *Router) rankImageSearcherGroup(group []provider.ImageSearcher, orderIdx map[string]int) []provider.ImageSearcher {
	if len(group) <= 1 {
		return append([]provider.ImageSearcher(nil), group...)
	}
	out := append([]provider.ImageSearcher(nil), group...)
	switch r.cfg.Routing.Policy {
	case "ordered":
		return r.sortImageSearchersOrdered(out, orderIdx)
	case "round_robin":
		shift := int((r.rrImage.Add(1) - 1) % uint64(len(out)))
		rotated := make([]provider.ImageSearcher, len(out))
		for i := range out {
			rotated[i] = out[(i+shift)%len(out)]
		}
		return rotated
	case "fastest":
		sort.SliceStable(out, func(i, j int) bool {
			si := r.imageStats.Summary(out[i].Name())
			sj := r.imageStats.Summary(out[j].Name())
			if (si.CircuitState == "open") != (sj.CircuitState == "open") {
				return si.CircuitState != "open"
			}
			li := effectiveLatencyMs(si)
			lj := effectiveLatencyMs(sj)
			if li != lj {
				return li < lj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})
	case "cheapest":
		sort.SliceStable(out, func(i, j int) bool {
			hi, _, ri := r.providerHeadroom(out[i])
			hj, _, rj := r.providerHeadroom(out[j])
			if (hi > 0) != (hj > 0) {
				return hi > 0
			}
			if math.Abs(ri-rj) > 1e-6 {
				return ri > rj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})
	default: // adaptive
		sort.SliceStable(out, func(i, j int) bool {
			_, _, ri := r.providerHeadroom(out[i])
			_, _, rj := r.providerHeadroom(out[j])
			si := r.imageStats.AdaptiveScore(out[i].Name(), ri)
			sj := r.imageStats.AdaptiveScore(out[j].Name(), rj)
			if math.Abs(si-sj) > 1e-4 {
				return si > sj
			}
			return orderIdx[out[i].Name()] < orderIdx[out[j].Name()]
		})
	}
	return out
}

func buildImageSearchCacheKey(req provider.ImageSearchRequest) string {
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(req.Provider)),
		req.Query,
		fmt.Sprintf("%d", req.Count),
		strings.ToLower(strings.TrimSpace(req.Region)),
		strings.ToLower(strings.TrimSpace(req.SafeSearch)),
	}, "\x00")
}

func (r *Router) getCachedImageSearch(key string) (provider.ImageSearchResponse, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	ent, ok := r.imageCache[key]
	if !ok {
		return provider.ImageSearchResponse{}, false
	}
	if r.now().After(ent.expiresAt) {
		delete(r.imageCache, key)
		r.cacheBytes -= ent.sizeBytes
		if r.cacheBytes < 0 {
			r.cacheBytes = 0
		}
		return provider.ImageSearchResponse{}, false
	}
	return cloneImageSearchResponse(ent.resp), true
}

func (r *Router) putCachedImageSearch(key string, resp provider.ImageSearchResponse) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()

	r.removeExpiredCachesLocked()
	if old, ok := r.imageCache[key]; ok {
		r.cacheBytes -= old.sizeBytes
		delete(r.imageCache, key)
	}
	size := imageSearchResponseSize(resp)
	if size > r.cfg.Routing.CacheMaxBytes {
		return
	}
	for len(r.imageCache) >= 128 || r.cacheBytes+size > r.cfg.Routing.CacheMaxBytes {
		if !r.evictOldestCacheLocked() {
			return
		}
	}
	r.imageCache[key] = imageCacheEntry{
		resp:      resp,
		expiresAt: r.now().Add(r.cfg.Routing.SearchCacheTTL),
		sizeBytes: size,
	}
	r.cacheBytes += size
}

func imageSearchResponseSize(resp provider.ImageSearchResponse) int64 {
	size := int64(len(resp.Provider) + len(resp.KeyHint) + len(resp.Query) + 64)
	for _, img := range resp.Results {
		size += int64(len(img.Title) + len(img.ImageURL) + len(img.ThumbnailURL) + len(img.SourceURL) + 48)
	}
	return size
}

func cloneImageSearchResponse(in provider.ImageSearchResponse) provider.ImageSearchResponse {
	out := in
	if in.Results != nil {
		out.Results = append([]provider.ImageResult(nil), in.Results...)
	}
	if in.Trace != nil {
		tr := *in.Trace
		if in.Trace.CandidateOrder != nil {
			tr.CandidateOrder = append([]string(nil), in.Trace.CandidateOrder...)
		}
		if in.Trace.Attempts != nil {
			tr.Attempts = append([]provider.AttemptTrace(nil), in.Trace.Attempts...)
		}
		out.Trace = &tr
	}
	return out
}
