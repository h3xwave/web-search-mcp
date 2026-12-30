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
