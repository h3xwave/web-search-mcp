package provider

import (
	"context"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/keypool"
)

func TestRunKeyedPoolPanicReleasesMonthlyReservation(t *testing.T) {
	p := keypool.NewWithClock("test", []string{"key"}, keypool.StrategySmart, time.Now)
	p.ConfigureMonthlyLimit(1, time.UTC)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected provider panic to propagate")
			}
		}()
		_, _ = runKeyedPool(context.Background(), p, func(keypool.Candidate) (*SearchResponse, time.Duration, error) {
			panic("provider panic")
		})
	}()
	if !p.ReserveAttempt(0) {
		t.Fatal("panic must release the monthly reservation")
	}
	p.CancelAttempt(0)
}
