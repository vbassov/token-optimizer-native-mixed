package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The trendsCurrent memo must see every commit: a stale key would skip the
// migration _init_trends_db runs.
func TestTrendsStateKeySeesEveryCommit(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "trends.db")
			db, err := platform.SQLConnect(path, time.Second, false)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Query("PRAGMA journal_mode=" + mode); err != nil {
				t.Fatal(err)
			}
			if err := db.Script("CREATE TABLE t (v TEXT)"); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			step := func(what, sql string) {
				t.Helper()
				if err := db.Script(sql); err != nil {
					t.Fatal(err)
				}
				key, ok := trendsStateKey(path)
				if !ok {
					t.Fatalf("%s: no key", what)
				}
				if seen[key] {
					t.Fatalf("%s: the key did not change", what)
				}
				seen[key] = true
			}
			// A checkpoint commits nothing: the commit after it must still change the key.
			checkpoint := func(how string) {
				t.Helper()
				if _, err := db.Query("PRAGMA wal_checkpoint(" + how + ")"); err != nil {
					t.Fatal(err)
				}
				if key, ok := trendsStateKey(path); ok {
					seen[key] = true
				}
			}
			step("insert", "INSERT INTO t VALUES ('a')")
			step("update in place", "UPDATE t SET v='b'")
			step("update again", "UPDATE t SET v='c'")
			if mode == "wal" {
				// The next commit rewrites the WAL from its start: same size.
				checkpoint("RESTART")
				step("update after a restart", "UPDATE t SET v='d'")
				checkpoint("TRUNCATE")
				step("update after a truncate", "UPDATE t SET v='e'")
			}
		})
	}
}
