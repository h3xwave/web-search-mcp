package stats

import (
	"testing"
	"time"
)

func TestRollingStatsPercentilesCircuitAndAdaptiveHedge(t *testing.T) {
	now := time.Date(2026, 12, 28, 21, 0, 0, 0, time.UTC)
	tr := NewTracker(func() time.Time { return now })

	// Record 10 latency samples: 200ms..1100ms.
	for i := 1; i <= 10; i++ {
		tr.RecordSuccess("keenable", time.Duration(i*100)*time.Millisecond)
	}
	sum := tr.Summary("keenable")
	if sum.Successes != 10 || sum.P50Ms != 500 || sum.P90Ms != 900 {
		t.Fatalf("unexpected percentiles: %+v", sum)
	}

	// Dynamic hedge delay derives from P90 (900ms, inside [400ms, 3000ms]).
	if hd := tr.DynamicHedgeDelay("keenable", 1200*time.Millisecond); hd != 900*time.Millisecond {
		t.Errorf("expected adaptive hedge 900ms, got %s", hd)
	}

	// Provider circuit breaker opens after 3 consecutive failures.
	tr.RecordFailure("tavily")
	tr.RecordFailure("tavily")
	if tr.IsCircuitOpen("tavily") {
		t.Fatalf("circuit should remain closed after 2 failures")
	}
	tr.RecordFailure("tavily")
	if !tr.IsCircuitOpen("tavily") {
		t.Fatalf("circuit should open after 3 consecutive failures")
	}
	if tr.AdaptiveScore("keenable", 1.0) <= tr.AdaptiveScore("tavily", 1.0) {
		t.Errorf("expected healthy keenable to outscore circuit-open tavily")
	}

	// Export -> advance 25h -> old buckets expire cleanly on Import.
	exported := tr.Export()
	now = now.Add(25 * time.Hour)
	tr2 := NewTracker(func() time.Time { return now })
	tr2.Import(exported)
	if s := tr2.Summary("keenable"); s.Successes != 0 || s.Samples != 0 {
		t.Errorf("expected expired >24h buckets pruned, got %+v", s)
	}
}
