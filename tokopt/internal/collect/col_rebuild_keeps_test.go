package collect

// Ported from upstream tests/test_rebuild_keeps_savings.py (98e1b125):
// `collect --rebuild` re-derives sessions. Savings recorded by hooks cannot be
// re-derived, so they stay, and with no transcript nothing is wiped. The
// ledger is a fresh database under t.TempDir(); all data is invented.

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

var rkEvents = []string{"savings_events", "compression_events", "counted_reread"}

func rkLedger(t *testing.T) *platform.SqlDB {
	t.Helper()
	db, err := platform.SqlConnect(filepath.Join(t.TempDir(), "trends.db"), 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Script(store.ColSchemaSQL); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"PRAGMA user_version = 3",
		"INSERT INTO session_log (jsonl_path, date, input_tokens) VALUES ('/x/s.jsonl', '2031-01-01', 5)",
		"INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd) " +
			"VALUES ('2031-01-01T00:00:00', 'tool_archive', 1000, 0.5)",
		"INSERT INTO compression_events (timestamp, feature, original_tokens, compressed_tokens) " +
			"VALUES ('2031-01-01T00:00:00', 'bash_compress', 900, 100)",
		"INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, tokens) " +
			"VALUES ('se:1', 'se', 'u', '1.0', 1000)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

func rkCounts(t *testing.T, db *platform.SqlDB) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, table := range append([]string{"session_log"}, rkEvents...) {
		row, err := db.QueryRow("SELECT COUNT(*) FROM " + table)
		if err != nil || row == nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table], _ = platform.SqlColInt(row[0])
	}
	return out
}

func TestRebuildWipeKeepsRecordedSavings(t *testing.T) {
	db := rkLedger(t)
	colRebuildWipe(db)
	got := rkCounts(t, db)
	if got["session_log"] != 0 {
		t.Errorf("session_log kept %d rows; a rebuild re-derives it", got["session_log"])
	}
	for _, table := range rkEvents {
		if got[table] != 1 {
			t.Errorf("%s has %d rows after a rebuild, want 1", table, got[table])
		}
	}
}

func TestRebuildWithoutTranscriptsChangesNothing(t *testing.T) {
	db := rkLedger(t)
	saved := ColDepFindAllJSONL
	ColDepFindAllJSONL = func(*store.ColEnv) []ColFile { return nil }
	t.Cleanup(func() { ColDepFindAllJSONL = saved })

	out := ColCore(&store.ColEnv{DB: db, Rebuild: true, Quiet: true})
	if !out.NoFiles {
		t.Error("NoFiles not reported")
	}
	got := rkCounts(t, db)
	for _, table := range append([]string{"session_log"}, rkEvents...) {
		if got[table] != 1 {
			t.Errorf("%s has %d rows after a rebuild with no transcript, want 1", table, got[table])
		}
	}
}
