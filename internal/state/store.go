package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// KeySnapshot holds persisted non-secret telemetry for a single API key (keyed by SHA-256 hash).
type KeySnapshot struct {
	Masked              string    `json:"masked"`
	CoolingUntil        time.Time `json:"cooling_until,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures,omitempty"`
	EMALatencyMs        float64   `json:"ema_latency_ms,omitempty"`
	Successes           int64     `json:"successes,omitempty"`
	Failures            int64     `json:"failures,omitempty"`
	LocalCallsMonth     int64     `json:"local_calls_month,omitempty"`
	MonthKey            string    `json:"month_key,omitempty"` // YYYY-MM
	LastError           string    `json:"last_error,omitempty"`
	QuotaUsed           int64     `json:"quota_used,omitempty"`
	QuotaLimit          int64     `json:"quota_limit,omitempty"`
	QuotaKnown          bool      `json:"quota_known,omitempty"`
	QuotaSoft           bool      `json:"quota_soft,omitempty"`
	BalanceUSD          float64   `json:"balance_usd,omitempty"`
	BalanceKnown        bool      `json:"balance_known,omitempty"`
	Plan                string    `json:"plan,omitempty"`
	QuotaSyncedAt       time.Time `json:"quota_synced_at,omitempty"`
}

// BucketSnapshot holds one hourly bucket of rolling provider telemetry.
type BucketSnapshot struct {
	HourUnix  int64   `json:"hour_unix"`
	Successes int64   `json:"successes"`
	Failures  int64   `json:"failures"`
	Latencies []int64 `json:"latencies_ms,omitempty"`
}

// ProviderStatsSnapshot holds persisted 24h rolling search or fetch telemetry for a provider.
type ProviderStatsSnapshot struct {
	ConsecutiveFailures int              `json:"consecutive_failures,omitempty"`
	CircuitOpenUntil    time.Time        `json:"circuit_open_until,omitempty"`
	Buckets             []BucketSnapshot `json:"buckets,omitempty"`
}

// File represents the complete persisted state document. It NEVER stores raw API keys.
type File struct {
	Version     int                               `json:"version"`
	UpdatedAt   time.Time                         `json:"updated_at"`
	Keys        map[string]map[string]KeySnapshot `json:"keys,omitempty"`         // provider -> keyHash -> snapshot
	SearchStats map[string]ProviderStatsSnapshot  `json:"search_stats,omitempty"` // provider -> rolling stats
	FetchStats  map[string]ProviderStatsSnapshot  `json:"fetch_stats,omitempty"`  // provider -> rolling stats
}

// Store handles atomic JSON persistence for key pools and rolling router statistics.
type Store struct {
	mu   sync.Mutex
	path string
}

// NewStore creates a Store for path (empty, "off", or "none" disables disk persistence).
func NewStore(path string) *Store {
	p := strings.TrimSpace(path)
	if strings.EqualFold(p, "off") || strings.EqualFold(p, "none") {
		p = ""
	}
	return &Store{path: p}
}

// Path returns the backing file path (empty when disabled).
func (s *Store) Path() string {
	return s.path
}

// Load reads persisted state from disk; returns an empty File if the file does not exist.
func (s *Store) Load() (*File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f := &File{
		Version:     1,
		Keys:        make(map[string]map[string]KeySnapshot),
		SearchStats: make(map[string]ProviderStatsSnapshot),
		FetchStats:  make(map[string]ProviderStatsSnapshot),
	}
	if s.path == "" {
		return f, nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return f, nil
		}
		return f, err
	}
	if err := json.Unmarshal(raw, f); err != nil {
		return f, err
	}
	if f.Keys == nil {
		f.Keys = make(map[string]map[string]KeySnapshot)
	}
	if f.SearchStats == nil {
		f.SearchStats = make(map[string]ProviderStatsSnapshot)
	}
	if f.FetchStats == nil {
		f.FetchStats = make(map[string]ProviderStatsSnapshot)
	}
	return f, nil
}

// Save atomically persists f to disk (temp file in same directory + rename).
func (s *Store) Save(f *File) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" || f == nil {
		return nil
	}
	f.Version = 1
	f.UpdatedAt = time.Now().UTC()

	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	tmp, err := os.CreateTemp(dir, ".web-search-mcp-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	// Replace destination (Windows os.Rename overwrites since Go 1.17+ on same volume;
	// fallback remove+rename if needed).
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(s.path)
		if err2 := os.Rename(tmpName, s.path); err2 != nil {
			_ = os.Remove(tmpName)
			return err2
		}
	}
	return nil
}
