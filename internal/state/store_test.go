package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreAtomicSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st := NewStore(path)

	in := &File{
		Keys: map[string]map[string]KeySnapshot{
			"tavily": {
				"abcd1234ef567890": {
					Masked:     "tvly-…7UfG",
					QuotaUsed:  54,
					QuotaLimit: 1000,
					QuotaKnown: true,
					Plan:       "Researcher",
					Successes:  12,
				},
			},
		},
		SearchStats: map[string]ProviderStatsSnapshot{
			"keenable": {
				Buckets: []BucketSnapshot{
					{HourUnix: time.Now().UTC().Truncate(time.Hour).Unix(), Successes: 5, Latencies: []int64{450, 620}},
				},
			},
		},
	}

	if err := st.Save(in); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "abcd1234ef567890") {
		t.Errorf("expected hashed key id in state file, got: %s", string(raw))
	}

	loaded, err := st.Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	got := loaded.Keys["tavily"]["abcd1234ef567890"]
	if got.QuotaUsed != 54 || got.QuotaLimit != 1000 || got.Plan != "Researcher" {
		t.Errorf("unexpected restored snapshot: %+v", got)
	}
	if len(loaded.SearchStats["keenable"].Buckets) != 1 {
		t.Errorf("unexpected restored search stats: %+v", loaded.SearchStats)
	}
}

func TestStoreBacksUpCorruptAndUnsupportedState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path)
	loaded, err := store.Load()
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}
	if loaded.Version != currentVersion {
		t.Fatalf("expected empty current-version state, got %+v", loaded)
	}
	backups, err := filepath.Glob(path + ".corrupt-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one corrupt backup, got %v (err=%v)", backups, err)
	}

	if err := os.WriteFile(path, []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = store.Load()
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got %v", err)
	}
	backups, err = filepath.Glob(path + ".corrupt-*")
	if err != nil || len(backups) != 2 {
		t.Fatalf("expected two corrupt backups, got %v (err=%v)", backups, err)
	}
}

func TestStoreRemovesCrossProcessLockAfterSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	if err := store.Save(&File{}); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("lock file remained after Save: %v", err)
	}
	loaded, err := store.Load()
	if err != nil || loaded.Version != currentVersion {
		t.Fatalf("Load after locked Save failed: %+v, %v", loaded, err)
	}
}
