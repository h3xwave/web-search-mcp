package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	currentVersion   = 1
	lockWait         = 5 * time.Second
	lockStaleAfter   = 30 * time.Second
	lockPollInterval = 25 * time.Millisecond
)

var (
	ErrUnsupportedVersion = errors.New("unsupported state file version")
	ErrCorrupt             = errors.New("corrupt state file")
	ErrLockTimeout         = errors.New("state file lock timeout")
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
// Invalid JSON and unsupported versions are moved aside before returning an error.
func (s *Store) Load() (*File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var loaded *File
	err := s.withFileLock(func() error {
		var err error
		loaded, err = s.loadLocked()
		return err
	})
	if loaded == nil {
		loaded = emptyFile()
	}
	return loaded, err
}

func (s *Store) loadLocked() (*File, error) {
	f := emptyFile()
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
		backup := s.backupCorrupt()
		return emptyFile(), fmt.Errorf("%w: %v (backup=%s)", ErrCorrupt, err, backup)
	}
	if f.Version != currentVersion {
		backup := s.backupCorrupt()
		return emptyFile(), fmt.Errorf("%w: %d (expected %d, backup=%s)", ErrUnsupportedVersion, f.Version, currentVersion, backup)
	}
	ensureMaps(f)
	return f, nil
}

// Save atomically persists f to disk (temp file in same directory + rename).
func (s *Store) Save(f *File) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" || f == nil {
		return nil
	}
	return s.withFileLock(func() error {
		f.Version = currentVersion
		f.UpdatedAt = time.Now().UTC()

		raw, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			return err
		}

		dir := filepath.Dir(s.path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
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
	})
}

func emptyFile() *File {
	return &File{
		Version:     currentVersion,
		Keys:        make(map[string]map[string]KeySnapshot),
		SearchStats: make(map[string]ProviderStatsSnapshot),
		FetchStats:  make(map[string]ProviderStatsSnapshot),
	}
}

func ensureMaps(f *File) {
	if f.Keys == nil {
		f.Keys = make(map[string]map[string]KeySnapshot)
	}
	if f.SearchStats == nil {
		f.SearchStats = make(map[string]ProviderStatsSnapshot)
	}
	if f.FetchStats == nil {
		f.FetchStats = make(map[string]ProviderStatsSnapshot)
	}
}

func (s *Store) backupCorrupt() string {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	backup := s.path + ".corrupt-" + stamp
	if err := os.Rename(s.path, backup); err == nil {
		return backup
	}
	return "<backup-failed>"
}

func (s *Store) withFileLock(fn func() error) error {
	if s.path == "" {
		return fn()
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lockPath := s.path + ".lock"
	deadline := time.Now().Add(lockWait)
	for {
		lock, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(lock, "pid=%d\\ncreated=%s\\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
			_ = lock.Close()
			defer os.Remove(lockPath)
			return fn()
		}
		if !os.IsExist(err) {
			return err
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > lockStaleAfter {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return ErrLockTimeout
		}
		time.Sleep(lockPollInterval)
	}
}
