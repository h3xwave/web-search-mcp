package keypool

import (
	"errors"
	"testing"
	"time"
)

func TestMonthlyLimitExhaustsAndResetsOnBeijingCalendarMonth(t *testing.T) {
	// 2026-12-31 15:59:00 UTC == 2026-12-31 23:59:00 CST (Beijing, still Dec 2026).
	now := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	p := NewWithOptions("doubao", []string{"db-key-1"}, "smart", time.Hour, clock)
	p.ConfigureMonthlyLimit(2, BeijingLocation)

	// Call 1 & Call 2 succeed.
	for i := 1; i <= 2; i++ {
		cands, err := p.PickOrder()
		if err != nil || len(cands) != 1 {
			t.Fatalf("call %d PickOrder() = %+v, err=%v", i, cands, err)
		}
		p.RecordSuccess(cands[0].Index, 50*time.Millisecond)
	}

	// At 2/2, key must be exhausted in Headroom, Snapshot, and PickOrder.
	healthy, total, ratio := p.Headroom()
	if healthy != 0 || total != 1 || ratio != 0 {
		t.Fatalf("Headroom() after cap = (%d, %d, %v), want (0, 1, 0)", healthy, total, ratio)
	}
	snap := p.Snapshot()
	if len(snap) != 1 || snap[0].State != "exhausted" || snap[0].MonthlyLimit != 2 || snap[0].MonthlyRemaining == nil || *snap[0].MonthlyRemaining != 0 {
		t.Fatalf("Snapshot() after cap = %+v", snap)
	}
	_, err := p.PickOrder()
	var coolErr *AllCoolingError
	if !errors.As(err, &coolErr) || !coolErr.AllExhausted {
		t.Fatalf("PickOrder() after cap = %v, want AllCoolingError{AllExhausted:true}", err)
	}

	// State persistence across restart within the same Beijing month must preserve exhaustion.
	exported := p.ExportState()
	pReloaded := NewWithOptions("doubao", []string{"db-key-1"}, "smart", time.Hour, clock)
	pReloaded.ConfigureMonthlyLimit(2, BeijingLocation)
	pReloaded.ImportState(exported)
	if h, _, _ := pReloaded.Headroom(); h != 0 {
		t.Fatalf("reloaded Headroom() same month = %d, want 0", h)
	}

	// Advance 2 minutes to 2026-12-31 16:01:00 UTC == 2027-01-01 00:01:00 CST (Beijing Jan 2027).
	// UTC is still December, so this specifically verifies Beijing UTC+8 month rollover.
	now = time.Date(2026, 12, 31, 16, 1, 0, 0, time.UTC)

	healthy, total, ratio = p.Headroom()
	if healthy != 1 || total != 1 || ratio != 1.0 {
		t.Fatalf("Headroom() after Beijing month rollover = (%d, %d, %v), want (1, 1, 1)", healthy, total, ratio)
	}
	snap = p.Snapshot()
	if snap[0].State != "healthy" || snap[0].LocalCallsMonth != 0 || snap[0].MonthlyRemaining == nil || *snap[0].MonthlyRemaining != 2 {
		t.Fatalf("Snapshot() after rollover = %+v", snap[0])
	}
	cands, err := p.PickOrder()
	if err != nil || len(cands) != 1 {
		t.Fatalf("PickOrder() after rollover = %+v, err=%v", cands, err)
	}
}

func TestHalfOpenStaleProbeAllStrategiesAndQuotaSyncDoesNotHeal(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Live quota sync must not clear search failure/backoff state: the quota endpoint
	// is not a search liveness probe.
	p1 := NewWithOptions("keenable", []string{"k0", "k1"}, StrategySmart, time.Hour, clock)
	p1.RecordFailure(0, 503, 0, "transient timeout")
	if snap := p1.Snapshot(); snap[0].State != "cooling" {
		t.Fatalf("expected cooling, got %+v", snap[0])
	}
	now = now.Add(5 * time.Minute) // cooldown expired -> half_open
	if snap := p1.Snapshot(); snap[0].State != "half_open" {
		t.Fatalf("expected half_open after cooldown, got %+v", snap[0])
	}
	p1.UpdateQuota(0, QuotaInfo{BalanceUSD: 399.5, BalanceKnown: true, SyncedAt: now})
	if snap := p1.Snapshot(); snap[0].State != "half_open" || snap[0].ConsecutiveFailures == 0 {
		t.Fatalf("quota sync must not clear search failure state, got %+v", snap[0])
	}

	for _, strategy := range []string{StrategySmart, StrategyOrdered, StrategyRoundRobin, StrategyLeastUsed} {
		t.Run(strategy, func(t *testing.T) {
			now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			p := NewWithOptions("exa", []string{"e0", "e1"}, strategy, time.Hour, clock)
			p.RecordSuccess(1, 500*time.Millisecond)
			p.RecordFailure(0, 503, 0, "timeout")
			// Immediately after cooldown (5m): e0 is still a recent half-open probe and ranks behind healthy e1.
			now = now.Add(5 * time.Minute)
			candsRecent, err := p.PickOrder()
			if err != nil || len(candsRecent) != 2 || candsRecent[0].Index != 1 {
				t.Fatalf("recently half_open key should stay behind healthy key, got %+v err=%v", candsRecent, err)
			}
			p.ReleaseUnused(candsRecent, 0)
			// After 35m past cooldown expiry, e0 is stale and must get a probe turn in every strategy.
			now = now.Add(35 * time.Minute)
			for i := 0; i < 60; i++ {
				p.RecordSuccess(1, 1500*time.Millisecond)
			}
			candsStale, err := p.PickOrder()
			if err != nil || len(candsStale) != 2 || candsStale[0].Index != 0 {
				t.Fatalf("stale half_open key should get a probe turn without starving, got %+v err=%v", candsStale, err)
			}
			p.ReleaseUnused(candsStale, 0)
		})
	}
}


func TestSmartKeepsHealthyKeyAheadOfMultipleStaleHalfOpenProbes(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	p := NewWithOptions("exa", []string{"e0", "e1", "healthy"}, StrategySmart, time.Hour, clock)
	p.RecordFailure(0, 503, 0, "timeout")
	p.RecordFailure(1, 503, 0, "timeout")
	p.RecordSuccess(2, 50*time.Millisecond)

	// Both failed keys are stale half-open probes, but only one is promoted.
	now = now.Add(35 * time.Minute)
	cands, err := p.PickOrder()
	if err != nil || len(cands) != 3 {
		t.Fatalf("PickOrder() = %+v, err=%v", cands, err)
	}
	if cands[1].Index != 2 {
		t.Fatalf("healthy key must precede the non-promoted stale probe, got %+v", cands)
	}
	p.ReleaseUnused(cands, 0)
}
