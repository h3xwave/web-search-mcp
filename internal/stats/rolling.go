package stats

import (
	"math"
	"sort"
	"sync"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/state"
)

const (
	windowHours           = 24
	maxSamplesPerBucket   = 64
	circuitFailureThresh  = 3
	circuitBaseCooldown   = 45 * time.Second
	circuitMaxCooldown    = 10 * time.Minute
	minHedgeSamples       = 5
	minAdaptiveHedgeDelay = 400 * time.Millisecond
	maxAdaptiveHedgeDelay = 3000 * time.Millisecond
)

// Summary is a human- and machine-readable 24h rolling summary for one provider + operation.
type Summary struct {
	Successes           int64   `json:"successes_24h"`
	Failures            int64   `json:"failures_24h"`
	SuccessRate         float64 `json:"success_rate_24h"`
	P50Ms               int64   `json:"p50_ms,omitempty"`
	P90Ms               int64   `json:"p90_ms,omitempty"`
	Samples             int     `json:"samples_24h"`
	ConsecutiveFailures int     `json:"consecutive_failures,omitempty"`
	CircuitState        string  `json:"circuit_state"` // closed | open | half_open
	CircuitRemainingMs  int64   `json:"circuit_remaining_ms,omitempty"`
}

type bucket struct {
	hourUnix  int64
	successes int64
	failures  int64
	latencies []int64
}

type providerRecord struct {
	consecutiveFailures int
	circuitOpenUntil    time.Time
	buckets             []bucket
}

// Tracker maintains independent 24-hour rolling hourly telemetry and circuit-breaker state
// per provider (separate Trackers are kept for Search vs Fetch).
type Tracker struct {
	mu       sync.Mutex
	records  map[string]*providerRecord
	now      func() time.Time
	onChange func()
}

// NewTracker constructs a Tracker with an injectable clock (default time.Now).
func NewTracker(now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{
		records: make(map[string]*providerRecord),
		now:     now,
	}
}

// SetOnChange registers an optional callback fired on mutations (for persistence).
func (t *Tracker) SetOnChange(fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onChange = fn
}

func (t *Tracker) notifyChange() {
	t.mu.Lock()
	fn := t.onChange
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// RecordSuccess records a successful provider call with its latency.
func (t *Tracker) RecordSuccess(provider string, elapsed time.Duration) {
	t.mu.Lock()
	now := t.now()
	rec := t.getOrCreateLocked(provider, now)
	rec.consecutiveFailures = 0
	rec.circuitOpenUntil = time.Time{}

	b := t.currentBucketLocked(rec, now)
	b.successes++
	ms := elapsed.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	if len(b.latencies) >= maxSamplesPerBucket {
		copy(b.latencies, b.latencies[1:])
		b.latencies[len(b.latencies)-1] = ms
	} else {
		b.latencies = append(b.latencies, ms)
	}
	t.mu.Unlock()
	t.notifyChange()
}

// RecordFailure records a failed provider call and opens the provider-level circuit breaker
// after repeated consecutive failures.
func (t *Tracker) RecordFailure(provider string) {
	t.mu.Lock()
	now := t.now()
	rec := t.getOrCreateLocked(provider, now)
	rec.consecutiveFailures++

	b := t.currentBucketLocked(rec, now)
	b.failures++

	if rec.consecutiveFailures >= circuitFailureThresh {
		shift := rec.consecutiveFailures - circuitFailureThresh
		if shift > 4 {
			shift = 4
		}
		d := circuitBaseCooldown * time.Duration(1<<shift)
		if d > circuitMaxCooldown {
			d = circuitMaxCooldown
		}
		rec.circuitOpenUntil = now.Add(d)
	}
	t.mu.Unlock()
	t.notifyChange()
}

// IsCircuitOpen reports whether a provider's circuit breaker is actively open right now.
func (t *Tracker) IsCircuitOpen(provider string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[provider]
	if !ok {
		return false
	}
	return !rec.circuitOpenUntil.IsZero() && t.now().Before(rec.circuitOpenUntil)
}

// Summary computes the 24h rolling summary for one provider.
func (t *Tracker) Summary(provider string) Summary {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.summaryLocked(provider, t.now())
}

// AllSummaries computes 24h summaries for the given provider names.
func (t *Tracker) AllSummaries(providers []string) map[string]Summary {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	out := make(map[string]Summary, len(providers))
	for _, p := range providers {
		out[p] = t.summaryLocked(p, now)
	}
	return out
}

// AdaptiveScore computes a [0,1] ranking score combining:
//   - 24h Laplace-smoothed success rate (45%)
//   - 24h P50/P90 latency responsiveness (30%)
//   - live key/quota headroom ratio (25%)
//
// Cold providers with zero history receive neutral scores so configured search_order/fetch_order
// serves as the natural tie-breaker.
func (t *Tracker) AdaptiveScore(provider string, headroomRatio float64) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	sum := t.summaryLocked(provider, now)

	// Laplace-smoothed success rate: cold start = 2/2 = 1.0.
	rate := float64(sum.Successes+2) / float64(sum.Successes+sum.Failures+2)

	// Latency score: neutral 0.72 if unseen; otherwise combines P50 (70%) and P90 (30%).
	latScore := 0.72
	if sum.Samples > 0 {
		effMs := 0.7*float64(sum.P50Ms) + 0.3*float64(sum.P90Ms)
		latScore = 1.0 / (1.0 + effMs/2500.0)
	}

	if headroomRatio < 0 {
		headroomRatio = 0
	}
	if headroomRatio > 1 {
		headroomRatio = 1
	}

	score := 0.45*rate + 0.30*latScore + 0.25*headroomRatio
	switch sum.CircuitState {
	case "open":
		score *= 0.05
	case "half_open":
		score *= 0.55
	}
	return score
}

// DynamicHedgeDelay derives a hedge trigger from the provider's rolling P90 latency,
// clamped to [400ms, 3000ms]. Falls back to defaultDelay when fewer than 5 samples exist.
func (t *Tracker) DynamicHedgeDelay(provider string, defaultDelay time.Duration) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	sum := t.summaryLocked(provider, t.now())
	if sum.Samples < minHedgeSamples || sum.P90Ms <= 0 {
		return defaultDelay
	}
	d := time.Duration(sum.P90Ms) * time.Millisecond
	if d < minAdaptiveHedgeDelay {
		return minAdaptiveHedgeDelay
	}
	if d > maxAdaptiveHedgeDelay {
		return maxAdaptiveHedgeDelay
	}
	return d
}

// Export serializes all provider rolling records for disk persistence.
func (t *Tracker) Export() map[string]state.ProviderStatsSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	out := make(map[string]state.ProviderStatsSnapshot, len(t.records))
	for name, rec := range t.records {
		pruneLocked(rec, now)
		bs := make([]state.BucketSnapshot, len(rec.buckets))
		for i, b := range rec.buckets {
			lats := append([]int64(nil), b.latencies...)
			bs[i] = state.BucketSnapshot{
				HourUnix:  b.hourUnix,
				Successes: b.successes,
				Failures:  b.failures,
				Latencies: lats,
			}
		}
		out[name] = state.ProviderStatsSnapshot{
			ConsecutiveFailures: rec.consecutiveFailures,
			CircuitOpenUntil:    rec.circuitOpenUntil,
			Buckets:             bs,
		}
	}
	return out
}

// Import restores persisted rolling records, automatically pruning expired buckets.
func (t *Tracker) Import(saved map[string]state.ProviderStatsSnapshot) {
	if len(saved) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	for name, snap := range saved {
		rec := &providerRecord{
			consecutiveFailures: snap.ConsecutiveFailures,
			circuitOpenUntil:    snap.CircuitOpenUntil,
		}
		for _, b := range snap.Buckets {
			rec.buckets = append(rec.buckets, bucket{
				hourUnix:  b.HourUnix,
				successes: b.Successes,
				failures:  b.Failures,
				latencies: append([]int64(nil), b.Latencies...),
			})
		}
		pruneLocked(rec, now)
		t.records[name] = rec
	}
}

func (t *Tracker) getOrCreateLocked(provider string, now time.Time) *providerRecord {
	rec, ok := t.records[provider]
	if !ok {
		rec = &providerRecord{}
		t.records[provider] = rec
	}
	pruneLocked(rec, now)
	return rec
}

func (t *Tracker) currentBucketLocked(rec *providerRecord, now time.Time) *bucket {
	hour := now.UTC().Truncate(time.Hour).Unix()
	if n := len(rec.buckets); n > 0 && rec.buckets[n-1].hourUnix == hour {
		return &rec.buckets[n-1]
	}
	rec.buckets = append(rec.buckets, bucket{hourUnix: hour})
	return &rec.buckets[len(rec.buckets)-1]
}

func (t *Tracker) summaryLocked(provider string, now time.Time) Summary {
	rec, ok := t.records[provider]
	if !ok {
		return Summary{
			SuccessRate:  1.0,
			CircuitState: "closed",
		}
	}
	pruneLocked(rec, now)

	var succ, fail int64
	var allLats []int64
	for _, b := range rec.buckets {
		succ += b.successes
		fail += b.failures
		allLats = append(allLats, b.latencies...)
	}

	rate := 1.0
	if succ+fail > 0 {
		rate = math.Round((float64(succ)/float64(succ+fail))*1000) / 1000
	}

	var p50, p90 int64
	if len(allLats) > 0 {
		sort.Slice(allLats, func(i, j int) bool { return allLats[i] < allLats[j] })
		p50 = percentile(allLats, 0.50)
		p90 = percentile(allLats, 0.90)
	}

	cState := "closed"
	var cRem int64
	if !rec.circuitOpenUntil.IsZero() && now.Before(rec.circuitOpenUntil) {
		cState = "open"
		cRem = rec.circuitOpenUntil.Sub(now).Milliseconds()
	} else if rec.consecutiveFailures >= circuitFailureThresh {
		cState = "half_open"
	}

	return Summary{
		Successes:           succ,
		Failures:            fail,
		SuccessRate:         rate,
		P50Ms:               p50,
		P90Ms:               p90,
		Samples:             len(allLats),
		ConsecutiveFailures: rec.consecutiveFailures,
		CircuitState:        cState,
		CircuitRemainingMs:  cRem,
	}
}

func pruneLocked(rec *providerRecord, now time.Time) {
	cutoff := now.UTC().Truncate(time.Hour).Add(-windowHours * time.Hour).Unix()
	keep := rec.buckets[:0]
	for _, b := range rec.buckets {
		if b.hourUnix >= cutoff {
			keep = append(keep, b)
		}
	}
	rec.buckets = keep
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
