//go:build windows

package main

// The flush worker's opt-in trends pruning deletes rows: a retention value
// int() rejects must prune nothing, as _int_env makes it 0 in Python. The
// database lives under t.TempDir(); no process is started.

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFlTrendsInvalidRetentionDaysDeletesNothing(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"USERPROFILE", "LOCALAPPDATA", "APPDATA", "TMP", "TEMP"} {
		t.Setenv(k, dir)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "claude"))
	t.Setenv("TOKEN_OPTIMIZER_PLUGIN_DATA", filepath.Join(dir, "data"))
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	snap := filepath.Join(dir, "snap")
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	if err := os.MkdirAll(snap, 0o777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(snap, "trends.db")
	db, err := pyConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE session_log (collected_at TEXT, session_uuid TEXT)",
		"CREATE TABLE savings_events (timestamp TEXT)",
		"CREATE TABLE compression_events (timestamp TEXT)",
		"CREATE TABLE counted_reread (session_uuid TEXT)",
		"INSERT INTO session_log VALUES ('2000-01-01T00:00:00', 's1')",
		"INSERT INTO savings_events VALUES ('2000-01-01T00:00:00')",
	} {
		if _, err := db.exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// The inserts open a transaction, as in Python: close alone rolls it back.
	if err := db.commit(); err != nil {
		t.Fatal(err)
	}
	db.close()

	// The last two are values this port cannot read as int() would.
	for _, v := range []string{"abc", "1.5", "-", "١٠", "99999999999999999999"} {
		t.Setenv("TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS", v)
		c := &flCtx{snap: snap}
		if c.trends() {
			t.Fatalf("%q: reported a timeout", v)
		}
		if len(c.pending) != 0 {
			t.Fatalf("%q: queued to Python: %v", v, c.pending)
		}
	}

	db, err = pyConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.close()
	for _, table := range []string{"session_log", "savings_events"} {
		rows, err := db.query("SELECT COUNT(*) FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := rows[0][0].(int64); n != 1 {
			t.Errorf("%s has %v rows after an invalid retention value, want 1", table, rows[0][0])
		}
	}
}
