package keypool

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
	"github.com/h3xwave/web-search-mcp/internal/state"
)

var embeddedURLRe = regexp.MustCompile(`(?i)(?:https?://|www\.)[^\s()<>]+?(?:;\s*[a-z0-9_.-]+=[^\s()<>]+)+|(?:https?://|www\.)[^\s()<>]+|(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}(?::\d+)?(?:/[^\s()<>]*)?`)

const (
	StrategySmart      = "smart"
	StrategyLeastUsed  = "least_used"
	StrategyRoundRobin = "round_robin"
	StrategyOrdered    = "ordered"

	probeLeaseTTL = 60 * time.Second
	emaAlpha      = 0.25
)

// QuotaInfo represents live-synced quota/balance telemetry for a single key.
type QuotaInfo struct {
	Used       int64
	Limit      int64
	QuotaKnown bool
	// QuotaReset invalidates a previously known quota when a successful sync
	// confirms that the upstream has no entry for this key/API.
	QuotaReset bool
	// Soft marks a daily free allowance where reaching the limit does not
	// necessarily mean the key is unusable (paid overage may still be available).
	Soft         bool
	BalanceUSD   float64
	BalanceKnown bool
	Plan         string
	SyncedAt     time.Time
}

// Candidate represents an API key selected to attempt a request.
type Candidate struct {
	Index      int
	Key        string
	Masked     string
	HalfOpen   bool // true when this caller holds the exclusive half-open recovery probe lease
	ProbeToken uint64
}

// KeyStatus is a strictly redacted health & quota snapshot for observability.
// BeijingLocation is fixed UTC+8 for domestic provider calendar-month quota resets.
var BeijingLocation = time.FixedZone("CST", 8*3600)

type KeyStatus struct {
	Index               int     `json:"index"`
	Masked              string  `json:"masked"`
	State               string  `json:"state"` // healthy | half_open | cooling | exhausted
	CooldownRemainingMs int64   `json:"cooldown_remaining_ms,omitempty"`
	ConsecutiveFailures int     `json:"consecutive_failures,omitempty"`
	EMALatencyMs        float64 `json:"ema_latency_ms,omitempty"`
	Successes           int64   `json:"successes"`
	Failures            int64   `json:"failures"`
	LocalCallsMonth     int64   `json:"local_calls_month,omitempty"`
	MonthlyLimit        int64   `json:"monthly_limit,omitempty"`
	MonthlyRemaining    *int64  `json:"monthly_remaining,omitempty"`
	QuotaUsed           int64   `json:"quota_used,omitempty"`
	QuotaLimit          int64   `json:"quota_limit,omitempty"`
	QuotaRemaining      int64   `json:"quota_remaining,omitempty"`
	QuotaKnown          bool    `json:"quota_known,omitempty"`
	QuotaSoft           bool    `json:"quota_soft,omitempty"`
	BalanceUSD          float64 `json:"balance_usd,omitempty"`
	BalanceKnown        bool    `json:"balance_known,omitempty"`
	Plan                string  `json:"plan,omitempty"`
	QuotaSyncedAt       string  `json:"quota_synced_at,omitempty"`
	LastError           string  `json:"last_error,omitempty"`
}

// AllCoolingError indicates that all configured keys are cooling down or exhausted.
type AllCoolingError struct {
	Provider        string
	NextAvailableIn time.Duration
	AllExhausted    bool
}

func (e *AllCoolingError) Error() string {
	if e.AllExhausted {
		return fmt.Sprintf("%s: all API keys are quota-exhausted", e.Provider)
	}
	return fmt.Sprintf("%s: all API keys are cooling down (next available in %s)", e.Provider, e.NextAvailableIn.Round(time.Second))
}

type slot struct {
	key                 string
	hash                string
	masked              string
	coolingUntil        time.Time
	consecutiveFailures int
	probeInFlight       bool
	probeExpiresAt      time.Time
	probeGeneration     uint64
	emaLatencyMs        float64
	successes           int64
	failures            int64
	localCallsMonth     int64
	monthInFlight       int64
	monthKey            string
	lastError           string
	quotaUsed           int64
	quotaLimit          int64
	quotaKnown          bool
	quotaSoft           bool
	balanceUSD          float64
	balanceKnown        bool
	plan                string
	quotaSyncedAt       time.Time
	lastPickedSeq       uint64
}

// Pool manages multi-key selection, quota-aware balancing, exponential-backoff cooldowns,
// half-open single-flight recovery probes, and non-secret state persistence.
type Pool struct {
	mu           sync.Mutex
	provider     string
	strategy     string
	maxCooldown  time.Duration
	monthlyLimit int64
	monthLoc     *time.Location
	slots        []slot
	cursor       int
	pickSeq      uint64
	probeSeq     uint64
	now          func() time.Time
	onChange     func()
}

// New creates a Pool from API keys with default 60m cooldown ceiling.
func New(provider string, keys []string, strategy string) *Pool {
	return NewWithOptions(provider, keys, strategy, 60*time.Minute, time.Now)
}

// NewWithClock creates a Pool with an injectable clock (for deterministic unit tests).
func NewWithClock(provider string, keys []string, strategy string, now func() time.Time) *Pool {
	return NewWithOptions(provider, keys, strategy, 60*time.Minute, now)
}

// NewWithOptions creates a Pool with custom cooldown ceiling and clock.
func NewWithOptions(provider string, keys []string, strategy string, maxCooldown time.Duration, now func() time.Time) *Pool {
	if now == nil {
		now = time.Now
	}
	if maxCooldown <= 0 {
		maxCooldown = 60 * time.Minute
	}
	st := normalizeStrategy(strategy)
	monthKey := now().UTC().Format("2006-01")

	slots := make([]slot, 0, len(keys))
	for _, k := range keys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		slots = append(slots, slot{
			key:      trimmed,
			hash:     HashKey(provider, trimmed),
			masked:   config.MaskKey(trimmed),
			monthKey: monthKey,
		})
	}
	return &Pool{
		provider:    provider,
		strategy:    st,
		maxCooldown: maxCooldown,
		slots:       slots,
		now:         now,
	}
}

// ConfigureMonthlyLimit sets an optional per-key local monthly call cap and
// calendar-month timezone (defaults to UTC when loc is nil; limit <= 0 disables capping).
func (p *Pool) ConfigureMonthlyLimit(limit int64, loc *time.Location) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if limit < 0 {
		limit = 0
	}
	p.monthlyLimit = limit
	if loc != nil {
		p.monthLoc = loc
	}
	curMonth := p.monthKeyFor(p.now())
	for i := range p.slots {
		if p.slots[i].localCallsMonth == 0 {
			p.slots[i].monthKey = curMonth
		}
	}
}

func (p *Pool) monthKeyFor(t time.Time) string {
	loc := p.monthLoc
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("2006-01")
}

func (p *Pool) rolloverMonthLocked(now time.Time) {
	curMonth := p.monthKeyFor(now)
	for i := range p.slots {
		if p.slots[i].monthKey != curMonth {
			p.slots[i].monthKey = curMonth
			p.slots[i].localCallsMonth = 0
		}
	}
}

// SetOnChange registers an optional callback invoked after state-mutating operations.
func (p *Pool) SetOnChange(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onChange = fn
}

func (p *Pool) notifyChange() {
	p.mu.Lock()
	fn := p.onChange
	p.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// HashKey computes a stable non-reversible key identifier for safe state persistence.
func HashKey(provider, key string) string {
	sum := sha256.Sum256([]byte(provider + ":" + strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:8])
}

// Len returns the number of keys managed by this pool.
func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.slots)
}

// Strategy returns the active key picking strategy.
func (p *Pool) Strategy() string {
	return p.strategy
}

// KeysForSync returns index + raw key for internal quota-sync callers.
func (p *Pool) KeysForSync() []Candidate {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Candidate, len(p.slots))
	for i := range p.slots {
		out[i] = Candidate{Index: i, Key: p.slots[i].key, Masked: p.slots[i].masked}
	}
	return out
}

// Headroom returns (healthyKeyCount, totalKeyCount, averageRemainingQuotaRatio in [0,1]).
// Used by the adaptive/cheapest router to score provider capacity.
func (p *Pool) Headroom() (healthy int, total int, quotaRatio float64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	total = len(p.slots)
	if total == 0 {
		return 0, 0, 0
	}
	now := p.now()
	p.rolloverMonthLocked(now)
	var sumRatio float64
	for i := range p.slots {
		s := &p.slots[i]
		if p.isExhaustedLocked(s, now) {
			continue
		}
		if !s.coolingUntil.IsZero() && now.Before(s.coolingUntil) {
			continue
		}
		healthy++
		sumRatio += p.slotQuotaHeadroomLocked(s, now)
	}
	if healthy == 0 {
		return 0, total, 0
	}
	return healthy, total, sumRatio / float64(healthy)
}

// PickOrder returns the ordered list of keys to attempt for a single request.
// Keys in expired cooldown enter half-open state with a single-flight probe lease:
// only one concurrent caller may probe a half-open key at a time, and callers MUST
// call RecordSuccess, RecordFailure, or ReleaseAttempt on every candidate tried/unused.
func (p *Pool) PickOrder() ([]Candidate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n := len(p.slots)
	if n == 0 {
		return nil, nil
	}

	now := p.now()
	p.rolloverMonthLocked(now)
	for i := range p.slots {
		// Expire stale probe leases so a crashed/canceled caller never locks a slot.
		if p.slots[i].probeInFlight && !p.slots[i].probeExpiresAt.IsZero() && !now.Before(p.slots[i].probeExpiresAt) {
			p.slots[i].probeInFlight = false
			p.slots[i].probeExpiresAt = time.Time{}
		}
	}

	type scoredSlot struct {
		idx           int
		halfOpen      bool
		staleHalfOpen bool
		staleProbe    bool
		score         float64
	}

	var available []scoredSlot
	var minWait time.Duration
	exhaustedCount := 0
	coolingCount := 0

	for i := 0; i < n; i++ {
		s := &p.slots[i]
		if p.isExhaustedLocked(s, now) {
			exhaustedCount++
			continue
		}
		if !s.coolingUntil.IsZero() && now.Before(s.coolingUntil) {
			coolingCount++
			wait := s.coolingUntil.Sub(now)
			if minWait == 0 || wait < minWait {
				minWait = wait
			}
			continue
		}
		if s.consecutiveFailures > 0 {
			// Cooldown expired -> half-open probe candidate (single-flight).
			if s.probeInFlight {
				coolingCount++
				wait := time.Second
				if !s.probeExpiresAt.IsZero() && s.probeExpiresAt.After(now) {
					wait = s.probeExpiresAt.Sub(now)
				}
				if minWait == 0 || wait < minWait {
					minWait = wait
				}
				continue
			}
			available = append(available, scoredSlot{
				idx:           i,
				halfOpen:      true,
				staleHalfOpen: p.isHalfOpenStale(s, now),
				score:         p.scoreSlotLocked(s, true, now),
			})
			continue
		}
		available = append(available, scoredSlot{
			idx:      i,
			halfOpen: false,
			score:    p.scoreSlotLocked(s, false, now),
		})
	}
	// Promote at most one stale half-open key per request. Other stale probes
	// remain behind healthy keys so a pool with many dead keys cannot create a
	// serial failure storm before reaching a healthy key.
	staleProbe := -1
	for i, av := range available {
		if !av.staleHalfOpen {
			continue
		}
		if staleProbe < 0 || p.slots[av.idx].coolingUntil.Before(p.slots[available[staleProbe].idx].coolingUntil) {
			staleProbe = i
		}
	}
	if staleProbe >= 0 {
		available[staleProbe].staleProbe = true
	}

	if len(available) == 0 {
		return nil, &AllCoolingError{
			Provider:        p.provider,
			NextAvailableIn: minWait,
			AllExhausted:    exhaustedCount == n && coolingCount == 0,
		}
	}

	switch p.strategy {
	case StrategyRoundRobin:
		start := p.cursor % n
		sort.SliceStable(available, func(i, j int) bool {
			if available[i].staleProbe != available[j].staleProbe {
				return available[i].staleProbe
			}
			if available[i].halfOpen != available[j].halfOpen {
				return !available[i].halfOpen
			}
			di := (available[i].idx - start + n) % n
			dj := (available[j].idx - start + n) % n
			return di < dj
		})
		p.cursor = (available[0].idx + 1) % n

	case StrategyOrdered:
		sort.SliceStable(available, func(i, j int) bool {
			if available[i].staleProbe != available[j].staleProbe {
				return available[i].staleProbe
			}
			if available[i].halfOpen != available[j].halfOpen {
				return !available[i].halfOpen
			}
			return available[i].idx < available[j].idx
		})

	case StrategyLeastUsed:
		sort.SliceStable(available, func(i, j int) bool {
			if available[i].staleProbe != available[j].staleProbe {
				return available[i].staleProbe
			}
			if available[i].halfOpen != available[j].halfOpen {
				return !available[i].halfOpen
			}
			si, sj := &p.slots[available[i].idx], &p.slots[available[j].idx]
			hi, hj := p.slotQuotaHeadroomLocked(si, now), p.slotQuotaHeadroomLocked(sj, now)
			if math.Abs(hi-hj) > 1e-6 {
				return hi > hj
			}
			if si.localCallsMonth != sj.localCallsMonth {
				return si.localCallsMonth < sj.localCallsMonth
			}
			return si.lastPickedSeq < sj.lastPickedSeq
		})

	default: // StrategySmart
		sort.SliceStable(available, func(i, j int) bool {
			if available[i].staleProbe != available[j].staleProbe {
				return available[i].staleProbe
			}
			// Healthy keys must stay ahead of every non-promoted half-open probe.
			// Without this tie-break, stale probes skip the 0.65 penalty and can
			// outrank healthy keys under the default smart strategy.
			if available[i].halfOpen != available[j].halfOpen {
				return !available[i].halfOpen
			}
			if math.Abs(available[i].score-available[j].score) > 1e-6 {
				return available[i].score > available[j].score
			}
			si, sj := &p.slots[available[i].idx], &p.slots[available[j].idx]
			return si.lastPickedSeq < sj.lastPickedSeq
		})
	}

	p.pickSeq++
	p.slots[available[0].idx].lastPickedSeq = p.pickSeq

	out := make([]Candidate, len(available))
	for i, av := range available {
		s := &p.slots[av.idx]
		var probeToken uint64
		if av.halfOpen {
			s.probeInFlight = true
			s.probeExpiresAt = now.Add(probeLeaseTTL)
			p.probeSeq++
			s.probeGeneration = p.probeSeq
			probeToken = s.probeGeneration
		}
		out[i] = Candidate{
			Index:      av.idx,
			Key:        s.key,
			Masked:     s.masked,
			HalfOpen:   av.halfOpen,
			ProbeToken: probeToken,
		}
	}
	return out, nil
}

// ReleaseUnused releases any half-open probe leases for candidates that were not attempted
// (for example, because an earlier candidate succeeded or ctx was canceled).
func (p *Pool) ReleaseUnused(candidates []Candidate, fromIdx int) {
	if fromIdx >= len(candidates) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := fromIdx; i < len(candidates); i++ {
		c := candidates[i]
		if !c.HalfOpen || c.Index < 0 || c.Index >= len(p.slots) {
			continue
		}
		p.releaseProbeLocked(&p.slots[c.Index], c.ProbeToken)
	}
}

func (p *Pool) probeLeaseMatchesLocked(s *slot, token uint64) bool {
	return token != 0 && s.probeInFlight && s.probeGeneration == token
}

func (p *Pool) releaseProbeLocked(s *slot, token uint64) {
	if token == 0 {
		return
	}
	if token != 0 && !p.probeLeaseMatchesLocked(s, token) {
		return
	}
	s.probeInFlight = false
	s.probeExpiresAt = time.Time{}
}

// ReleaseProbe releases only the half-open probe lease. It deliberately does not
// touch monthly in-flight accounting because the caller may not own a reservation.
func (p *Pool) ReleaseProbe(index int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.slots) {
		return
	}
	p.slots[index].probeInFlight = false
	p.slots[index].probeExpiresAt = time.Time{}
}

func (p *Pool) ReleaseProbeWithToken(index int, token uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.slots) {
		return
	}
	p.releaseProbeLocked(&p.slots[index], token)
}

// CancelAttempt releases a half-open lease when a call fails due to caller cancellation
// (not an upstream key problem).
func (p *Pool) CancelAttempt(index int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.slots) {
		return
	}
	if p.slots[index].monthInFlight > 0 {
		p.slots[index].monthInFlight--
	}
	p.slots[index].probeInFlight = false
	p.slots[index].probeExpiresAt = time.Time{}
}

func (p *Pool) CancelAttemptWithToken(index int, token uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.slots) {
		return
	}
	if p.slots[index].monthInFlight > 0 {
		p.slots[index].monthInFlight--
	}
	p.releaseProbeLocked(&p.slots[index], token)
}

// ReserveAttempt atomically reserves one local monthly-limit slot before an
// upstream call begins. It returns false when the key has no remaining capacity.
func (p *Pool) ReserveAttempt(index int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.slots) {
		return false
	}
	p.rolloverMonthLocked(p.now())
	s := &p.slots[index]
	if p.monthlyLimit > 0 && s.localCallsMonth+s.monthInFlight >= p.monthlyLimit {
		return false
	}
	s.monthInFlight++
	return true
}

// RecordSuccess marks a key healthy, resets its failure streak, updates EMA latency,
// and advances local usage tracking.
func (p *Pool) RecordSuccess(index int, elapsed time.Duration) {
	p.recordSuccess(index, 0, false, elapsed)
}

func (p *Pool) RecordSuccessWithToken(index int, token uint64, elapsed time.Duration) {
	p.recordSuccess(index, token, true, elapsed)
}

func (p *Pool) recordSuccess(index int, token uint64, tokenScoped bool, elapsed time.Duration) {
	p.mu.Lock()
	if index < 0 || index >= len(p.slots) {
		p.mu.Unlock()
		return
	}
	p.rolloverMonthLocked(p.now())
	s := &p.slots[index]
	staleProbe := tokenScoped && ((token == 0 && s.probeInFlight) || (token != 0 && !p.probeLeaseMatchesLocked(s, token)))
	if staleProbe {
		if s.monthInFlight > 0 {
			s.monthInFlight--
		}
		s.successes++
		s.localCallsMonth++
		if s.quotaKnown {
			s.quotaUsed++
		}
		p.mu.Unlock()
		p.notifyChange()
		return
	}
	if s.monthInFlight > 0 {
		s.monthInFlight--
	}
	s.successes++
	s.localCallsMonth++
	s.consecutiveFailures = 0
	s.coolingUntil = time.Time{}
	if tokenScoped {
		p.releaseProbeLocked(s, token)
	} else {
		s.probeInFlight = false
		s.probeExpiresAt = time.Time{}
	}
	s.lastError = ""
	if s.quotaKnown {
		s.quotaUsed++
	}
	if elapsed > 0 {
		ms := float64(elapsed.Milliseconds())
		if ms < 1 {
			ms = 1
		}
		if s.emaLatencyMs <= 0 {
			s.emaLatencyMs = ms
		} else {
			s.emaLatencyMs = emaAlpha*ms + (1-emaAlpha)*s.emaLatencyMs
		}
	}
	p.mu.Unlock()
	p.notifyChange()
}

// RecordFailure records a failure, releases any half-open lease, and applies
// exponential-backoff cooldown with deterministic jitter for retryable key/upstream errors.
// Returns true if another key should be tried.
func (p *Pool) RecordFailure(index int, statusCode int, retryAfter time.Duration, reason string) bool {
	return p.recordFailure(index, 0, false, statusCode, retryAfter, reason)
}

func (p *Pool) RecordFailureWithToken(index int, token uint64, statusCode int, retryAfter time.Duration, reason string) bool {
	return p.recordFailure(index, token, true, statusCode, retryAfter, reason)
}

func (p *Pool) recordFailure(index int, token uint64, tokenScoped bool, statusCode int, retryAfter time.Duration, reason string) bool {
	p.mu.Lock()
	if index < 0 || index >= len(p.slots) {
		p.mu.Unlock()
		return false
	}

	s := &p.slots[index]
	if tokenScoped && ((token == 0 && s.probeInFlight) || (token != 0 && !p.probeLeaseMatchesLocked(s, token))) {
		if s.monthInFlight > 0 {
			s.monthInFlight--
		}
		s.failures++
		p.mu.Unlock()
		p.notifyChange()
		_, retryable := BaseCooldownForStatus(statusCode, retryAfter)
		return retryable
	}
	if s.monthInFlight > 0 {
		s.monthInFlight--
	}
	s.failures++
	if tokenScoped {
		p.releaseProbeLocked(s, token)
	} else {
		s.probeInFlight = false
		s.probeExpiresAt = time.Time{}
	}
	s.lastError = sanitizeErr(reason, s.key)

	base, retryable := BaseCooldownForStatus(statusCode, retryAfter)
	if !retryable {
		// 400 Bad Request / invalid URL is a request issue, not a key issue.
		p.mu.Unlock()
		p.notifyChange()
		return false
	}

	s.consecutiveFailures++
	cooldown := computeBackoff(base, s.consecutiveFailures, p.maxCooldown, s.hash, retryAfter > 0)
	if cooldown > 0 {
		s.coolingUntil = p.now().Add(cooldown)
	}
	p.mu.Unlock()
	p.notifyChange()
	return true
}

// UpdateQuota stores live-synced quota/balance metrics for a single key slot.
func (p *Pool) UpdateQuota(index int, q QuotaInfo) {
	p.mu.Lock()
	if index < 0 || index >= len(p.slots) {
		p.mu.Unlock()
		return
	}
	now := p.now()
	p.rolloverMonthLocked(now)
	s := &p.slots[index]
	if q.QuotaReset {
		s.quotaKnown = false
		s.quotaUsed = 0
		s.quotaLimit = 0
		s.quotaSoft = false
	}
	if q.QuotaKnown {
		s.quotaKnown = true
		s.quotaUsed = q.Used
		s.quotaLimit = q.Limit
		s.quotaSoft = q.Soft
	}
	if q.BalanceKnown {
		s.balanceKnown = true
		s.balanceUSD = q.BalanceUSD
	}
	if q.Plan != "" {
		s.plan = q.Plan
	}
	if !q.SyncedAt.IsZero() && (q.QuotaKnown || q.BalanceKnown || q.QuotaReset) {
		s.quotaSyncedAt = q.SyncedAt
	}
	p.mu.Unlock()
	p.notifyChange()
}

// Snapshot returns a strictly redacted view of all keys in the pool.
func (p *Pool) Snapshot() []KeyStatus {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.rolloverMonthLocked(now)
	out := make([]KeyStatus, len(p.slots))
	for i := range p.slots {
		s := &p.slots[i]
		st := KeyStatus{
			Index:               i,
			Masked:              s.masked,
			State:               "healthy",
			ConsecutiveFailures: s.consecutiveFailures,
			EMALatencyMs:        math.Round(s.emaLatencyMs*10) / 10,
			Successes:           s.successes,
			Failures:            s.failures,
			LocalCallsMonth:     s.localCallsMonth,
			QuotaUsed:           s.quotaUsed,
			QuotaLimit:          s.quotaLimit,
			QuotaKnown:          s.quotaKnown,
			QuotaSoft:           s.quotaSoft,
			BalanceUSD:          math.Round(s.balanceUSD*10000) / 10000,
			BalanceKnown:        s.balanceKnown,
			Plan:                s.plan,
			LastError:           s.lastError,
		}
		if p.monthlyLimit > 0 {
			st.MonthlyLimit = p.monthlyLimit
			rem := p.monthlyLimit - s.localCallsMonth - s.monthInFlight
			if rem < 0 {
				rem = 0
			}
			st.MonthlyRemaining = &rem
		}
		if s.quotaKnown && s.quotaLimit > 0 {
			rem := s.quotaLimit - s.quotaUsed
			if rem < 0 {
				rem = 0
			}
			st.QuotaRemaining = rem
		}
		if !s.quotaSyncedAt.IsZero() {
			st.QuotaSyncedAt = s.quotaSyncedAt.UTC().Format(time.RFC3339)
		}
		switch {
		case p.isExhaustedLocked(s, now):
			st.State = "exhausted"
		case !s.coolingUntil.IsZero() && now.Before(s.coolingUntil):
			st.State = "cooling"
			st.CooldownRemainingMs = s.coolingUntil.Sub(now).Milliseconds()
		case s.consecutiveFailures > 0:
			st.State = "half_open"
		}
		out[i] = st
	}
	return out
}

// ExportState produces a non-secret map keyed by SHA-256 hash for disk persistence.
func (p *Pool) ExportState() map[string]state.KeySnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := make(map[string]state.KeySnapshot, len(p.slots))
	for i := range p.slots {
		s := &p.slots[i]
		out[s.hash] = state.KeySnapshot{
			Masked:              s.masked,
			CoolingUntil:        s.coolingUntil,
			ConsecutiveFailures: s.consecutiveFailures,
			EMALatencyMs:        s.emaLatencyMs,
			Successes:           s.successes,
			Failures:            s.failures,
			LocalCallsMonth:     s.localCallsMonth,
			MonthKey:            s.monthKey,
			LastError:           s.lastError,
			QuotaUsed:           s.quotaUsed,
			QuotaLimit:          s.quotaLimit,
			QuotaKnown:          s.quotaKnown,
			QuotaSoft:           s.quotaSoft,
			BalanceUSD:          s.balanceUSD,
			BalanceKnown:        s.balanceKnown,
			Plan:                s.plan,
			QuotaSyncedAt:       s.quotaSyncedAt,
		}
	}
	return out
}

// ImportState restores non-secret state for matching key hashes after a restart.
func (p *Pool) ImportState(saved map[string]state.KeySnapshot) {
	if len(saved) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	curMonth := p.monthKeyFor(p.now())
	for i := range p.slots {
		s := &p.slots[i]
		snap, ok := saved[s.hash]
		if !ok {
			continue
		}
		s.coolingUntil = snap.CoolingUntil
		s.consecutiveFailures = snap.ConsecutiveFailures
		s.emaLatencyMs = snap.EMALatencyMs
		s.successes = snap.Successes
		s.failures = snap.Failures
		if snap.MonthKey == curMonth {
			s.localCallsMonth = snap.LocalCallsMonth
			s.monthKey = snap.MonthKey
		}
		s.lastError = sanitizeErr(snap.LastError, s.key)
		s.quotaUsed = snap.QuotaUsed
		s.quotaLimit = snap.QuotaLimit
		s.quotaKnown = snap.QuotaKnown
		s.quotaSoft = snap.QuotaSoft
		s.balanceUSD = snap.BalanceUSD
		s.balanceKnown = snap.BalanceKnown
		s.plan = snap.Plan
		s.quotaSyncedAt = snap.QuotaSyncedAt
	}
}

const defaultQuotaTTL = 24 * time.Hour

func isQuotaStale(s *slot, now time.Time) bool {
	return !s.quotaSyncedAt.IsZero() && now.Sub(s.quotaSyncedAt) >= defaultQuotaTTL
}

func (p *Pool) scoreSlotLocked(s *slot, halfOpen bool, now time.Time) float64 {
	// 1. Quota / usage headroom (55%): heavily favors keys with abundant remaining credits.
	quotaScore := p.slotQuotaHeadroomLocked(s, now)

	// 2. Latency score (25%): 0..1 where lower EMA latency scores higher (neutral 0.7 if unseen).
	latencyScore := 0.7
	if s.emaLatencyMs > 0 {
		latencyScore = 1.0 / (1.0 + s.emaLatencyMs/2000.0)
	}

	// 3. Reliability score (20%): Laplace-smoothed success rate.
	relScore := float64(s.successes+2) / float64(s.successes+s.failures+2)

	total := 0.55*quotaScore + 0.25*latencyScore + 0.20*relScore
	if halfOpen {
		// Deprioritize recently failed half-open probes behind healthy keys, but once
		// cooldown has been expired for the stale-after window allow the probe to
		// compete normally so keys without a QuotaSyncer cannot starve forever.
		if !p.isHalfOpenStale(s, now) {
			total *= 0.65
		}
	}
	return total
}

func (p *Pool) halfOpenStaleAfter() time.Duration {
	const fallback = 30 * time.Minute
	if p.maxCooldown > 0 {
		if d := p.maxCooldown / 2; d > 0 {
			return d
		}
	}
	return fallback
}

func (p *Pool) isHalfOpenStale(s *slot, now time.Time) bool {
	return !s.coolingUntil.IsZero() && now.Sub(s.coolingUntil) >= p.halfOpenStaleAfter()
}

func slotQuotaHeadroom(s *slot, now time.Time) float64 {
	return slotQuotaHeadroomWithLimit(s, now, 0)
}

func (p *Pool) slotQuotaHeadroomLocked(s *slot, now time.Time) float64 {
	return slotQuotaHeadroomWithLimit(s, now, p.monthlyLimit)
}

func slotQuotaHeadroomWithLimit(s *slot, now time.Time, monthlyLimit int64) float64 {
	if !isQuotaStale(s, now) {
		if s.quotaKnown {
			if s.quotaLimit <= 0 {
				return 0
			}
			rem := float64(s.quotaLimit-s.quotaUsed) / float64(s.quotaLimit)
			if rem < 0 {
				return 0
			}
			if rem > 1 {
				return 1
			}
			return rem
		}
		if s.balanceKnown {
			if s.balanceUSD <= 0 {
				return 0
			}
			// Saturating curve approaching 1.0 as available USD grows.
			return s.balanceUSD / (s.balanceUSD + 2.0)
		}
	}
	if monthlyLimit > 0 {
		rem := float64(monthlyLimit-s.localCallsMonth) / float64(monthlyLimit)
		if rem < 0 {
			return 0
		}
		if rem > 1 {
			return 1
		}
		return rem
	}
	// When no fresh live quota has been synced yet, prefer keys with fewer local calls this month.
	return 1.0 / (1.0 + float64(s.localCallsMonth)/50.0)
}

func (p *Pool) isExhaustedLocked(s *slot, now time.Time) bool {
	if p.monthlyLimit > 0 && s.localCallsMonth+s.monthInFlight >= p.monthlyLimit {
		return true
	}
	if isQuotaStale(s, now) {
		return false
	}
	if s.quotaKnown && !s.quotaSoft && s.quotaLimit > 0 && s.quotaUsed >= s.quotaLimit {
		return true
	}
	if s.balanceKnown && s.balanceUSD <= 0 {
		return true
	}
	return false
}

// BaseCooldownForStatus maps upstream HTTP status codes to base cooldown duration and
// whether rotating to another key should be attempted.
func BaseCooldownForStatus(statusCode int, retryAfter time.Duration) (cooldown time.Duration, retryable bool) {
	switch {
	case statusCode == http.StatusTooManyRequests: // 429
		d := retryAfter
		if d <= 0 {
			d = 60 * time.Second
		}
		if d < 15*time.Second {
			d = 15 * time.Second
		}
		if d > 10*time.Minute {
			d = 10 * time.Minute
		}
		return d, true
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden: // 401, 403
		return 10 * time.Minute, true
	case statusCode == http.StatusPaymentRequired || statusCode == 432 || statusCode == 433: // 402, Tavily 432/433
		return 60 * time.Minute, true
	case statusCode == http.StatusRequestTimeout: // 408
		return 30 * time.Second, true
	case statusCode == 434 || statusCode >= 500 || statusCode == 0: // Flex capacity / 5xx / transport error
		return 30 * time.Second, true
	default:
		return 0, false
	}
}

func computeBackoff(base time.Duration, streak int, maxCooldown time.Duration, keyHash string, explicitRetryAfter bool) time.Duration {
	if base <= 0 {
		return 0
	}
	d := base
	if !explicitRetryAfter && streak > 1 {
		shift := streak - 1
		if shift > 4 {
			shift = 4
		}
		d = base * time.Duration(1<<shift)
	}
	if maxCooldown > 0 && d > maxCooldown {
		d = maxCooldown
	}
	// Deterministic small jitter (±10%) derived from keyHash + streak to avoid thundering herd
	// while remaining reproducible in unit tests.
	if len(keyHash) >= 2 {
		seed := int(keyHash[0]) + int(keyHash[1])*3 + streak*17
		pct := float64((seed%21)-10) / 100.0 // [-0.10, +0.10]
		d = time.Duration(float64(d) * (1.0 + pct))
	}
	if maxCooldown > 0 && d > maxCooldown {
		d = maxCooldown
	}
	return d
}

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date).
func ParseRetryAfter(header string, now time.Time) time.Duration {
	h := strings.TrimSpace(header)
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func normalizeStrategy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case StrategyOrdered, "order":
		return StrategyOrdered
	case StrategyRoundRobin, "round-robin", "turns":
		return StrategyRoundRobin
	case StrategyLeastUsed, "least-used", "quota":
		return StrategyLeastUsed
	default:
		return StrategySmart
	}
}

func sanitizeErr(reason, key string) string {
	r := strings.TrimSpace(reason)
	if key != "" {
		r = strings.ReplaceAll(r, key, "***")
	}
	r = embeddedURLRe.ReplaceAllStringFunc(r, func(token string) string {
		core := strings.TrimRight(token, ".,:!?]}\"'")
		return netutil.RedactURL(core) + token[len(core):]
	})
	if len(r) > 200 {
		r = r[:200] + "..."
	}
	return r
}
