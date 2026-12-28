package state

import (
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
