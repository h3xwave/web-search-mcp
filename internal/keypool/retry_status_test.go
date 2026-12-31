package keypool

import (
	"net/http"
	"testing"
)

func TestBaseCooldownForRetryableAPIStatuses(t *testing.T) {
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusRequestURITooLong, http.StatusTooEarly, http.StatusPreconditionRequired, http.StatusRequestHeaderFieldsTooLarge} {
		if cooldown, retryable := BaseCooldownForStatus(status, 0); !retryable || cooldown <= 0 {
			t.Errorf("status %d got cooldown=%s retryable=%v", status, cooldown, retryable)
		}
	}
}
