package state

import (
	"crypto/rand"
	"encoding/hex"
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
	lockWait         = 2 * time.Second
	lockStaleAfter   = 3 * time.Second
	lockHeartbeat    = 500 * time.Millisecond
	lockPollInterval = 25 * time.Millisecond
)

var (
	ErrUnsupportedVersion = errors.New("unsupported state file version")
	ErrCorrupt            = errors.New("corrupt state file")
	ErrLockTimeout        = errors.New("state file lock timeout")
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
	MonthKey            string    `json:"month_key,omitempty"`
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
	Keys        map[string]map[string]KeySnapshot `json:"keys,omitempty"`
	SearchStats map[string]ProviderStatsSnapshot  `json:"search_stats,omitempty"`
	ImageStats  map[string]ProviderStatsSnapshot  `json:"image_stats,omitempty"`
	FetchStats  map[string]ProviderStatsSnapshot  `json:"fetch_stats,omitempty"`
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
func (s *Store) Path() string { return s.path }

// Load reads persisted state from disk. Invalid data is backed up and an empty
// current-version state is returned so later saves can rebuild the file.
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
	f, decodeErr := decodeFile(raw)
	if decodeErr == nil {
		return f, nil
	}
	kind := ErrCorrupt
	if errors.Is(decodeErr, ErrUnsupportedVersion) {
		kind = ErrUnsupportedVersion
	}
	backup, backupErr := s.backupCorrupt(raw)
	if backupErr != nil {
		return emptyFile(), fmt.Errorf("%w: %v; backup failed: %w", kind, decodeErr, backupErr)
	}
	return emptyFile(), fmt.Errorf("%w: %v (backup=%s)", kind, decodeErr, backup)
}

// Save atomically persists f to disk. A valid existing state is merged under the
// same lock to prevent concurrent processes from losing disjoint key snapshots.
func (s *Store) Save(f *File) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" || f == nil {
		return nil
	}
	return s.withFileLock(func() error {
		existing, err := s.readCurrentLocked()
		if err != nil {
			return err
		}
		if existing != nil {
			f = mergeFiles(existing, f)
		}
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
		if err := replaceFile(tmpName, s.path); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		return nil
	})
}

func (s *Store) readCurrentLocked() (*File, error) {
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeFile(raw)
}

func decodeFile(raw []byte) (*File, error) {
	var envelope struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if envelope.Version == nil {
		return nil, fmt.Errorf("%w: missing version", ErrUnsupportedVersion)
	}
	f := emptyFile()
	if err := json.Unmarshal(raw, f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if f.Version != currentVersion {
		return nil, fmt.Errorf("%w: %d (expected %d)", ErrUnsupportedVersion, f.Version, currentVersion)
	}
	ensureMaps(f)
	return f, nil
}

func mergeFiles(existing, incoming *File) *File {
	merged := &File{
		Version:     currentVersion,
		Keys:        cloneKeys(existing.Keys),
		SearchStats: cloneStats(existing.SearchStats),
		ImageStats:  cloneStats(existing.ImageStats),
		FetchStats:  cloneStats(existing.FetchStats),
	}
	for provider, snapshots := range incoming.Keys {
		if merged.Keys[provider] == nil {
			merged.Keys[provider] = make(map[string]KeySnapshot)
		}
		for key, snapshot := range snapshots {
			merged.Keys[provider][key] = snapshot
		}
	}
	for provider, snapshot := range incoming.SearchStats {
		merged.SearchStats[provider] = snapshot
	}
	for provider, snapshot := range incoming.ImageStats {
		merged.ImageStats[provider] = snapshot
	}
	for provider, snapshot := range incoming.FetchStats {
		merged.FetchStats[provider] = snapshot
	}
	return merged
}

func cloneKeys(in map[string]map[string]KeySnapshot) map[string]map[string]KeySnapshot {
	out := make(map[string]map[string]KeySnapshot, len(in))
	for provider, snapshots := range in {
		out[provider] = make(map[string]KeySnapshot, len(snapshots))
		for key, snapshot := range snapshots {
			out[provider][key] = snapshot
		}
	}
	return out
}

func cloneStats(in map[string]ProviderStatsSnapshot) map[string]ProviderStatsSnapshot {
	out := make(map[string]ProviderStatsSnapshot, len(in))
	for provider, snapshot := range in {
		out[provider] = snapshot
	}
	return out
}

func emptyFile() *File {
	return &File{
		Version:     currentVersion,
		Keys:        make(map[string]map[string]KeySnapshot),
		SearchStats: make(map[string]ProviderStatsSnapshot),
		ImageStats:  make(map[string]ProviderStatsSnapshot),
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
	if f.ImageStats == nil {
		f.ImageStats = make(map[string]ProviderStatsSnapshot)
	}
	if f.FetchStats == nil {
		f.FetchStats = make(map[string]ProviderStatsSnapshot)
	}
}

func (s *Store) backupCorrupt(raw []byte) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	for i := 0; i < 100; i++ {
		backup := fmt.Sprintf("%s.corrupt-%s-%02d", s.path, stamp, i)
		file, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		_, writeErr := file.Write(raw)
		syncErr := file.Sync()
		closeErr := file.Close()
		if writeErr != nil || syncErr != nil || closeErr != nil {
			_ = os.Remove(backup)
			if writeErr != nil {
				return "", writeErr
			}
			if syncErr != nil {
				return "", syncErr
			}
			return "", closeErr
		}
		if err := os.Remove(s.path); err != nil {
			_ = os.Remove(backup)
			return "", err
		}
		return backup, nil
	}
	return "", fmt.Errorf("could not allocate unique backup name")
}

type fileLock struct {
	path  string
	token string
	stop  chan struct{}
	done  chan struct{}
}

func (l *fileLock) release() {
	close(l.stop)
	<-l.done
	if token, err := readLockToken(l.path); err == nil && token == l.token {
		_ = os.Remove(l.path)
	}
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
		token := newLockToken()
		lock, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(lock, "token=%s\npid=%d\n", token, os.Getpid())
			_ = lock.Close()
			lease := &fileLock{path: lockPath, token: token, stop: make(chan struct{}), done: make(chan struct{})}
			go lease.heartbeat()
			defer lease.release()
			return fn()
		}
		if !os.IsExist(err) {
			return err
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > lockStaleAfter {
			reclaim := fmt.Sprintf("%s.reclaim-%s", lockPath, token)
			if os.Rename(lockPath, reclaim) == nil {
				_ = os.Remove(reclaim)
			}
			continue
		}
		if time.Now().After(deadline) {
			return ErrLockTimeout
		}
		time.Sleep(lockPollInterval)
	}
}

func (l *fileLock) heartbeat() {
	ticker := time.NewTicker(lockHeartbeat)
	defer ticker.Stop()
	defer close(l.done)
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			if token, err := readLockToken(l.path); err != nil || token != l.token {
				return
			}
			_ = os.Chtimes(l.path, time.Now(), time.Now())
		}
	}
}

func readLockToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	line := strings.SplitN(string(raw), "\n", 2)[0]
	return strings.TrimPrefix(line, "token="), nil
}

func newLockToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
}
