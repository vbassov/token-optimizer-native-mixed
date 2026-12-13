package store

import (
	"os"
	"os/exec"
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

// After a checkpoint RESTART, commits write frames inside the old WAL: its
// size and header stay. The key must still move on each commit, also on one
// from another connection.
func TestTrendsStateKeySeesCommitsInsideARestartedWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trends.db")
	db, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Query("PRAGMA journal_mode=wal"); err != nil {
		t.Fatal(err)
	}
	if err := db.Script("CREATE TABLE t (v TEXT)"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := db.Script("INSERT INTO t VALUES (hex(randomblob(2000)))"); err != nil {
			t.Fatal(err)
		}
	}
	other, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := db.Query("PRAGMA wal_checkpoint(RESTART)"); err != nil {
		t.Fatal(err)
	}
	walSize := func() int64 {
		st, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	before := walSize()
	seen := map[string]string{}
	for i, s := range []struct {
		conn *platform.SQLDB
		sql  string
	}{
		{db, "UPDATE t SET v='a' WHERE rowid=1"},
		{db, "UPDATE t SET v='b' WHERE rowid=1"},
		{other, "UPDATE t SET v='c' WHERE rowid=2"},
		{db, "INSERT INTO t VALUES ('d')"},
		{other, "INSERT INTO t VALUES ('e')"},
		{other, "UPDATE t SET v='f' WHERE rowid=3"},
		{nil, "UPDATE t SET v='g' WHERE rowid=4"},
		{nil, "UPDATE t SET v='h' WHERE rowid=4"},
	} {
		if s.conn == nil {
			// Another process, as the collector beside a dashboard server.
			cmd := exec.Command(os.Args[0], "-test.run=^TestTrendsStateKeyHelperCommit$", "-test.count=1")
			cmd.Env = append(os.Environ(), "TOKOPT_TEST_COMMIT_DB="+path, "TOKOPT_TEST_COMMIT_SQL="+s.sql)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child commit: %v\n%s", err, out)
			}
		} else if err := s.conn.Script(s.sql); err != nil {
			t.Fatal(err)
		}
		key, ok := trendsStateKey(path)
		if !ok {
			t.Fatalf("commit %d (%s): no key", i, s.sql)
		}
		if prev, dup := seen[key]; dup {
			t.Fatalf("commit %d (%s): same key as after %q", i, s.sql, prev)
		}
		seen[key] = s.sql
	}
	if after := walSize(); after != before {
		t.Fatalf("the WAL grew (%d -> %d): the commits did not stay inside the restarted WAL", before, after)
	}
}

// TestTrendsStateKeyHelperCommit is the child process of the test above.
func TestTrendsStateKeyHelperCommit(t *testing.T) {
	path := os.Getenv("TOKOPT_TEST_COMMIT_DB")
	if path == "" {
		t.Skip("child process only")
	}
	db, err := platform.SQLConnect(path, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Script(os.Getenv("TOKOPT_TEST_COMMIT_SQL")); err != nil {
		t.Fatal(err)
	}
}
