package keypool

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/state"
)

func TestSmartStrategyPrefersHigherRemainingQuotaAndSkipsExhausted(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("tavily", []string{
		"tvly-heavy-used-1111", // 680/1000
		"tvly-fresh-key-2222",  // 41/1000
		"tvly-exhausted-3333",  // 1000/1000
	}, StrategySmart, func() time.Time { return now })

	pool.UpdateQuota(0, QuotaInfo{Used: 680, Limit: 1000, QuotaKnown: true, Plan: "Researcher", SyncedAt: now})
	pool.UpdateQuota(1, QuotaInfo{Used: 41, Limit: 1000, QuotaKnown: true, Plan: "Researcher", SyncedAt: now})
	pool.UpdateQuota(2, QuotaInfo{Used: 1000, Limit: 1000, QuotaKnown: true, Plan: "Researcher", SyncedAt: now})

	order, err := pool.PickOrder()
	if err != nil {
		t.Fatalf("PickOrder error: %v", err)
	}
	// Exhausted key #2 must be excluded pre-flight; key #1 (95.9% remaining) must beat key #0 (32% remaining).
	if len(order) != 2 {
		t.Fatalf("expected 2 non-exhausted keys, got %d", len(order))
	}
	if order[0].Index != 1 {
		t.Fatalf("expected smart strategy to pick freshest key #1 first, got #%d", order[0].Index)
	}
	snap := pool.Snapshot()
	if snap[2].State != "exhausted" {
		t.Errorf("expected key #2 state=exhausted, got %s", snap[2].State)
	}
}

func TestHalfOpenSingleFlightProbeAndExponentialBackoff(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("tavily", []string{"tvly-probe-1111aaaa"}, StrategyRoundRobin, func() time.Time { return now })

	// 1st failure (500): base 30s (+-10% jitter -> 27s..33s).
	if !pool.RecordFailure(0, http.StatusInternalServerError, 0, "upstream 500") {
		t.Fatalf("expected 500 to be retryable")
	}
	snap1 := pool.Snapshot()[0]
	if snap1.State != "cooling" || snap1.ConsecutiveFailures != 1 {
		t.Fatalf("expected cooling streak=1, got %+v", snap1)
	}
	firstCD := time.Duration(snap1.CooldownRemainingMs) * time.Millisecond

	// Advance past cooldown -> key enters half_open.
	now = now.Add(40 * time.Second)
	if st := pool.Snapshot()[0].State; st != "half_open" {
		t.Fatalf("expected half_open after cooldown expiry, got %s", st)
	}

	// 1st concurrent caller acquires exclusive half-open probe lease.
	c1, err := pool.PickOrder()
	if err != nil || len(c1) != 1 || !c1[0].HalfOpen {
		t.Fatalf("expected 1st caller to get half-open probe lease, got %+v err=%v", c1, err)
	}

	// 2nd concurrent caller must NOT stampede the same half-open key while probe is in flight.
	_, err2 := pool.PickOrder()
	var coolingErr *AllCoolingError
	if !errors.As(err2, &coolingErr) {
		t.Fatalf("expected 2nd concurrent caller to see AllCoolingError while probe in flight, got %v", err2)
	}

	// Probe fails -> escalates to streak=2 (2x backoff ~60s).
	pool.RecordFailure(0, http.StatusInternalServerError, 0, "still 500")
	snap2 := pool.Snapshot()[0]
	secondCD := time.Duration(snap2.CooldownRemainingMs) * time.Millisecond
	if snap2.ConsecutiveFailures != 2 || secondCD <= firstCD {
		t.Fatalf("expected escalated exponential backoff (streak=%d, first=%s, second=%s)", snap2.ConsecutiveFailures, firstCD, secondCD)
	}

	// Advance past escalated cooldown -> probe succeeds -> streak resets to 0 & state=healthy.
	now = now.Add(2 * time.Minute)
	c3, err := pool.PickOrder()
	if err != nil || len(c3) != 1 {
		t.Fatalf("expected recovery probe, got %v", err)
	}
	pool.RecordSuccess(0, 420*time.Millisecond)
	snap3 := pool.Snapshot()[0]
	if snap3.State != "healthy" || snap3.ConsecutiveFailures != 0 || snap3.EMALatencyMs <= 0 {
		t.Fatalf("expected recovered healthy key with EMA latency, got %+v", snap3)
	}
}

func TestRoundRobinExportImportPersistence(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	keys := []string{"keen-key-1111aaaa", "keen-key-2222bbbb"}
	p1 := NewWithClock("keenable", keys, StrategyRoundRobin, func() time.Time { return now })

	p1.RecordSuccess(0, 500*time.Millisecond)
	p1.RecordFailure(1, http.StatusTooManyRequests, 120*time.Second, "429 keen-key-2222bbbb")
	p1.UpdateQuota(0, QuotaInfo{BalanceUSD: 9.5, BalanceKnown: true, SyncedAt: now})

	exported := p1.ExportState()
	// Verify raw keys are NEVER present in exported map keys or values.
	for hash, snap := range exported {
		if hash == keys[0] || hash == keys[1] {
			t.Fatalf("raw key leaked as map key")
		}
		if snap.LastError == "429 keen-key-2222bbbb" {
			t.Fatalf("raw key leaked in LastError")
		}
	}

	// Simulate restart: restore into fresh pool instance.
	p2 := NewWithClock("keenable", keys, StrategyRoundRobin, func() time.Time { return now })
	p2.ImportState(exported)

	snaps := p2.Snapshot()
	if snaps[0].Successes != 1 || !snaps[0].BalanceKnown || snaps[0].BalanceUSD != 9.5 {
		t.Errorf("expected restored slot 0 metrics, got %+v", snaps[0])
	}
	if snaps[1].State != "cooling" || snaps[1].ConsecutiveFailures != 1 {
		t.Errorf("expected restored cooling state on slot 1, got %+v", snaps[1])
	}
}

func TestOrderedStrategyAndNonRetryable400(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("keenable", []string{"keen-key-1111aaaa", "keen-key-2222bbbb"}, StrategyOrdered, func() time.Time { return now })

	for i := 0; i < 3; i++ {
		order, err := pool.PickOrder()
		if err != nil {
			t.Fatal(err)
		}
		if order[0].Index != 0 {
			t.Fatalf("ordered mode should keep picking index 0, got %d", order[0].Index)
		}
	}

	if retryable := pool.RecordFailure(0, http.StatusBadRequest, 0, "invalid query"); retryable {
		t.Fatalf("expected HTTP 400 to be non-retryable")
	}
	if snap := pool.Snapshot(); snap[0].State != "healthy" {
		t.Fatalf("HTTP 400 should keep key healthy, got %s", snap[0].State)
	}
}

func TestSoftQuotaAtLimitDoesNotExhaustKey(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("zhihu", []string{"zhihu-secret-123456"}, StrategyOrdered, func() time.Time { return now })

	pool.UpdateQuota(0, QuotaInfo{Used: 100, Limit: 100, QuotaKnown: true, Soft: true, SyncedAt: now})
	snap := pool.Snapshot()[0]
	if snap.State == "exhausted" {
		t.Fatalf("soft daily-free quota must not hard-exhaust the key: %+v", snap)
	}
	if !snap.QuotaKnown || !snap.QuotaSoft || snap.QuotaRemaining != 0 || snap.QuotaLimit != 100 {
		t.Fatalf("unexpected soft quota snapshot: %+v", snap)
	}
	order, err := pool.PickOrder()
	if err != nil || len(order) != 1 {
		t.Fatalf("soft-quota key should still be pickable, got %+v err=%v", order, err)
	}

	// Export/import must preserve soft semantics across restarts.
	restored := NewWithClock("zhihu", []string{"zhihu-secret-123456"}, StrategyOrdered, func() time.Time { return now })
	restored.ImportState(pool.ExportState())
	if got := restored.Snapshot()[0]; !got.QuotaSoft || got.State == "exhausted" {
		t.Fatalf("soft quota flag lost after import: %+v", got)
	}
}

func TestKnownZeroQuotaHasZeroHeadroomAndRanksBelowAvailableKey(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("zhihu", []string{"zhihu-zero-1111", "zhihu-fresh-2222"}, StrategySmart, func() time.Time { return now })

	pool.UpdateQuota(0, QuotaInfo{Used: 0, Limit: 0, QuotaKnown: true, Soft: true, SyncedAt: now})
	pool.UpdateQuota(1, QuotaInfo{Used: 0, Limit: 100, QuotaKnown: true, Soft: true, SyncedAt: now})

	if got := slotQuotaHeadroom(&pool.slots[0], now); got != 0 {
		t.Fatalf("known zero quota headroom = %v, want 0", got)
	}
	if healthy, total, ratio := pool.Headroom(); healthy != 2 || total != 2 || ratio <= 0 || ratio >= 1 {
		t.Fatalf("unexpected headroom summary: healthy=%d total=%d ratio=%v", healthy, total, ratio)
	}
	order, err := pool.PickOrder()
	if err != nil || len(order) != 2 {
		t.Fatalf("expected both soft-quota keys to remain pickable, got %+v err=%v", order, err)
	}
	if order[0].Index != 1 {
		t.Fatalf("fresh known-quota key should rank ahead of known-zero quota key, got #%d", order[0].Index)
	}
}

func TestPoolConcurrentPickRecordAndStateExport(t *testing.T) {
	pool := NewWithOptions("test", []string{"key-a", "key-b", "key-c"}, "smart", time.Minute, time.Now)
	const total = 32
	const wantFailures = (total + 2) / 3
	const wantSuccesses = total - wantFailures
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			candidates, err := pool.PickOrder()
			if err != nil {
				t.Errorf("PickOrder failed: %v", err)
				return
			}
			if len(candidates) == 0 {
				t.Errorf("PickOrder returned no candidates")
				return
			}
			first := candidates[0]
			if i%3 == 0 {
				if retryable := pool.RecordFailure(first.Index, http.StatusBadRequest, 0, "request rejected"); retryable {
					t.Errorf("400 request error must not be retryable")
				}
			} else {
				pool.RecordSuccess(first.Index, time.Millisecond)
			}
			pool.ReleaseUnused(candidates, 1)
			_ = pool.Snapshot()
			_ = pool.ExportState()
		}(i)
	}
	wg.Wait()

	snapshot := pool.Snapshot()
	if len(snapshot) != 3 {
		t.Fatalf("expected three key snapshots after concurrent use, got %d", len(snapshot))
	}
	var successes, failures int64
	for _, got := range snapshot {
		successes += got.Successes
		failures += got.Failures
	}
	if successes != wantSuccesses || failures != wantFailures {
		t.Fatalf("concurrent counters = successes:%d failures:%d, want successes:%d failures:%d", successes, failures, wantSuccesses, wantFailures)
	}

	exported := pool.ExportState()
	var exportedSuccesses, exportedFailures int64
	for _, got := range exported {
		exportedSuccesses += got.Successes
		exportedFailures += got.Failures
	}
	if exportedSuccesses != successes || exportedFailures != failures {
		t.Fatalf("exported counters = successes:%d failures:%d, want snapshot successes:%d failures:%d", exportedSuccesses, exportedFailures, successes, failures)
	}
}

func TestHalfOpenLeaseReleaseAndCancel(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("test", []string{"key-a"}, StrategyRoundRobin, func() time.Time { return now })

	if retryable := pool.RecordFailure(0, http.StatusInternalServerError, 0, "temporary failure"); !retryable {
		t.Fatal("500 failure must be retryable")
	}
	now = now.Add(40 * time.Second)

	first, err := pool.PickOrder()
	if err != nil || len(first) != 1 || !first[0].HalfOpen {
		t.Fatalf("expected first half-open probe, got %+v err=%v", first, err)
	}
	pool.ReleaseUnused(first, 0)

	second, err := pool.PickOrder()
	if err != nil || len(second) != 1 || !second[0].HalfOpen {
		t.Fatalf("ReleaseUnused did not release half-open lease: %+v err=%v", second, err)
	}
	pool.CancelAttempt(second[0].Index)

	third, err := pool.PickOrder()
	if err != nil || len(third) != 1 || !third[0].HalfOpen {
		t.Fatalf("CancelAttempt did not release half-open lease: %+v err=%v", third, err)
	}
	pool.RecordSuccess(third[0].Index, time.Millisecond)
	if got := pool.Snapshot()[0].State; got != "healthy" {
		t.Fatalf("successful half-open probe left key in state %q", got)
	}
}

func TestHalfOpenLeaseGenerationRejectsStaleRelease(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := now
	p := NewWithClock("test", []string{"key-a"}, StrategyOrdered, func() time.Time { return clock })
	p.RecordFailure(0, http.StatusInternalServerError, 0, "temporary")
	clock = clock.Add(time.Minute)
	first, err := p.PickOrder()
	if err != nil || len(first) != 1 || first[0].ProbeToken == 0 {
		t.Fatalf("expected first half-open token, got %+v err=%v", first, err)
	}
	clock = clock.Add(probeLeaseTTL + time.Second)
	second, err := p.PickOrder()
	if err != nil || len(second) != 1 || second[0].ProbeToken == first[0].ProbeToken {
		t.Fatalf("expected a fresh half-open token, got %+v err=%v", second, err)
	}
	p.ReleaseProbeWithToken(second[0].Index, first[0].ProbeToken)
	if _, err := p.PickOrder(); err == nil {
		t.Fatal("stale release must not clear the current half-open lease")
	}
}

func TestHalfOpenLateCompletionAfterReleaseCountsUsageWithoutResettingLease(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := NewWithClock("test", []string{"key-a"}, StrategyOrdered, func() time.Time { return now })
	p.RecordFailure(0, http.StatusInternalServerError, 0, "temporary")
	now = now.Add(time.Minute)
	probe, err := p.PickOrder()
	if err != nil || len(probe) != 1 {
		t.Fatalf("expected probe, got %+v err=%v", probe, err)
	}
	p.ReleaseProbeWithToken(probe[0].Index, probe[0].ProbeToken)
	p.RecordSuccessWithToken(probe[0].Index, probe[0].ProbeToken, time.Millisecond)
	status := p.Snapshot()[0]
	if status.Successes != 1 || status.LocalCallsMonth != 1 {
		t.Fatalf("late success was not counted: %+v", status)
	}
}

func TestTokenScopedNormalCompletionDoesNotClearActiveProbe(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := NewWithClock("test", []string{"key-a"}, StrategyOrdered, func() time.Time { return now })
	p.RecordFailure(0, http.StatusInternalServerError, 0, "temporary")
	now = now.Add(time.Minute)
	probe, err := p.PickOrder()
	if err != nil || len(probe) != 1 || !probe[0].HalfOpen {
		t.Fatalf("expected probe, got %+v err=%v", probe, err)
	}
	// A normal request that started before the probe must not mutate the probe state.
	p.RecordSuccessWithToken(probe[0].Index, 0, time.Millisecond)
	if _, err := p.PickOrder(); err == nil {
		t.Fatal("normal token-scoped completion cleared active probe")
	}
	// The legacy API explicitly owns the probe and remains allowed to complete it.
	p.RecordSuccess(probe[0].Index, time.Millisecond)
	if got := p.Snapshot()[0].State; got != "healthy" {
		t.Fatalf("legacy probe completion did not recover key: %s", got)
	}
}

func TestPickOrderPromotesOneOldestHalfOpenKey(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	p := NewWithClock("test", []string{"key-a", "key-b"}, StrategyRoundRobin, func() time.Time { return now })
	p.RecordFailure(0, http.StatusInternalServerError, 0, "first")
	now = now.Add(time.Second)
	p.RecordFailure(1, http.StatusInternalServerError, 0, "second")
	now = now.Add(40 * time.Second)
	candidates, err := p.PickOrder()
	if err != nil || len(candidates) != 2 || !candidates[0].HalfOpen || !candidates[1].HalfOpen {
		t.Fatalf("expected both half-open candidates with one promoted, got %+v err=%v", candidates, err)
	}
	if candidates[0].Index != 0 {
		t.Fatalf("expected oldest half-open candidate index 0, got %+v", candidates[0])
	}
	p.ReleaseUnused(candidates, 0)
}

func TestQuotaExhaustedExpiresAfterTTL(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	pool := NewWithClock("test", []string{"key-a", "key-b"}, StrategySmart, func() time.Time { return now })

	pool.UpdateQuota(0, QuotaInfo{QuotaKnown: true, Used: 100, Limit: 100, SyncedAt: now})
	pool.UpdateQuota(1, QuotaInfo{BalanceKnown: true, BalanceUSD: 0, SyncedAt: now})

	if healthy, total, _ := pool.Headroom(); healthy != 0 || total != 2 {
		t.Fatalf("expected both keys exhausted immediately, got healthy=%d total=%d", healthy, total)
	}
	if _, err := pool.PickOrder(); err == nil {
		t.Fatalf("expected AllCoolingError while both keys exhausted")
	}

	// After defaultQuotaTTL (24h), stale exhausted snapshots expire so keys can be retried/re-synced.
	now = now.Add(25 * time.Hour)
	if healthy, total, _ := pool.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("expected stale exhausted quota to expire after 24h, got healthy=%d total=%d", healthy, total)
	}
	cands, err := pool.PickOrder()
	if err != nil || len(cands) != 2 {
		t.Fatalf("expected 2 eligible keys after quota TTL expiry, got %+v err=%v", cands, err)
	}
	pool.ReleaseUnused(cands, 0)
}

func TestRecordFailureRedactsURLQuery(t *testing.T) {
	p := NewWithClock("test", []string{"secret-key"}, StrategySmart, time.Now)
	p.RecordFailure(0, http.StatusInternalServerError, 0, "GET https://example.com/article?token=secret&query=private#section failed")
	lastError := p.Snapshot()[0].LastError
	if strings.Contains(lastError, "token=") || strings.Contains(lastError, "query=") || strings.Contains(lastError, "#section") {
		t.Fatalf("failure URL was not redacted: %q", lastError)
	}
	if !strings.Contains(lastError, "https://example.com/article") {
		t.Fatalf("redacted URL lost its path: %q", lastError)
	}
	for _, raw := range []string{
		"GET https://example.com/a?x=1,next=private",
		"GET https://example.com/a?x=1; next=private",
		"GET example.com/a?x=1 failed",
	} {
		got := sanitizeErr(raw, "")
		if strings.Contains(got, "?x=1") || strings.Contains(got, "private") {
			t.Fatalf("URL query suffix was not redacted from %q: %q", raw, got)
		}
	}
}

func TestImportStateRedactsPersistedLastError(t *testing.T) {
	p := New("test", []string{"secret-key"}, StrategyOrdered)
	p.ImportState(map[string]state.KeySnapshot{
		HashKey("test", "secret-key"): {
			LastError: "GET https://example.com/article?token=secret-key&query=private#frag failed",
		},
	})
	got := p.Snapshot()[0].LastError
	if strings.Contains(got, "secret-key") || strings.Contains(got, "token=") || strings.Contains(got, "query=") || strings.Contains(got, "#frag") {
		t.Fatalf("persisted LastError was not fully redacted: %q", got)
	}
}

func TestMonthlyLimitReservesInFlightAttempts(t *testing.T) {
	p := NewWithClock("test", []string{"key"}, StrategySmart, time.Now)
	p.ConfigureMonthlyLimit(1, time.UTC)
	if !p.ReserveAttempt(0) {
		t.Fatal("first attempt should reserve the monthly slot")
	}
	if remaining := *p.Snapshot()[0].MonthlyRemaining; remaining != 0 {
		t.Fatalf("monthly remaining should include in-flight reservation, got %d", remaining)
	}
	if p.ReserveAttempt(0) {
		t.Fatal("concurrent attempt must not over-reserve the monthly slot")
	}
	p.CancelAttempt(0)
	if !p.ReserveAttempt(0) {
		t.Fatal("canceled reservation should be reusable")
	}
	p.RecordSuccess(0, time.Millisecond)
	if p.ReserveAttempt(0) {
		t.Fatal("completed attempt should consume the monthly slot")
	}
}

func TestReleaseProbeDoesNotCancelForeignMonthlyReservation(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	pool := NewWithClock("test", []string{"key-a"}, StrategyOrdered, func() time.Time { return now })
	pool.ConfigureMonthlyLimit(1, time.UTC)
	if retryable := pool.RecordFailure(0, http.StatusInternalServerError, 0, "temporary failure"); !retryable {
		t.Fatal("500 failure must be retryable")
	}
	now = now.Add(40 * time.Second)
	candidates, err := pool.PickOrder()
	if err != nil || len(candidates) != 1 || !candidates[0].HalfOpen {
		t.Fatalf("expected half-open candidate, got %+v err=%v", candidates, err)
	}
	// A separate request wins the reservation race after PickOrder.
	if !pool.ReserveAttempt(0) {
		t.Fatal("expected foreign request to reserve monthly slot")
	}
	pool.ReleaseProbe(candidates[0].Index)
	if got := pool.Snapshot()[0]; got.MonthlyRemaining == nil || *got.MonthlyRemaining != 0 {
		t.Fatalf("probe release changed foreign reservation: %+v", got)
	}
	if pool.ReserveAttempt(0) {
		t.Fatal("foreign reservation must continue to block another attempt")
	}
	if next, err := pool.PickOrder(); err == nil || next != nil {
		t.Fatalf("reserved key should remain unavailable, candidates=%+v err=%v", next, err)
	}
	pool.CancelAttempt(0)
}
