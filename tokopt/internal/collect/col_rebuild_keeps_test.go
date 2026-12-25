package collect

// `collect --rebuild` replaces the sessions it can read again. What no
// transcript can bring back stays: sessions whose transcript is gone or cannot
// be read, and savings recorded by hooks. The ledger is a fresh database under
// t.TempDir(); all data is invented.

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

var rkEvents = []string{"savings_events", "compression_events", "counted_reread"}

func rkLedger(t *testing.T) *platform.SQLDB {
	t.Helper()
	db, err := platform.SQLConnect(filepath.Join(t.TempDir(), "trends.db"), 5*time.Second, false)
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

func rkCounts(t *testing.T, db *platform.SQLDB) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, table := range append([]string{"session_log"}, rkEvents...) {
		row, err := db.QueryRow("SELECT COUNT(*) FROM " + table)
		if err != nil || row == nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table], _ = platform.SQLColInt(row[0])
	}
	return out
}

const (
	rkGone   = "11111111-1111-4111-8111-111111111111" // no transcript any more
	rkRead   = "22222222-2222-4222-8222-222222222222" // transcript readable
	rkLocked = "33333333-3333-4333-8333-333333333333" // transcript held by another process
	rkSub    = "44444444-4444-4444-8444-444444444444" // readable, one subagent file held
)

// rkSessions stores one row per rk session (input_tokens 7, collected long
// ago) in a fresh ledger with hook savings, and writes the transcripts.
func rkSessions(t *testing.T) (*store.ColEnv, []ColFile) {
	t.Helper()
	e := fxEnv(t)
	e.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_PRICING_AS_OF" {
			return "2026-01-01", true
		}
		return "", false
	}
	e.CacheRoot = "" // no process-wide compute cache left open in the temp dir
	e.Rebuild = true
	fxInit(t, e)
	dir := filepath.Join(t.TempDir(), "proj")
	subDir := filepath.Join(dir, rkSub, "subagents")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var files []ColFile
	db := fxOpen(t, e)
	for i, uuid := range []string{rkGone, rkRead, rkLocked, rkSub} {
		path := filepath.Join(dir, uuid+".jsonl")
		if _, err := db.Exec("INSERT INTO session_log (jsonl_path, session_uuid, date, input_tokens, daily_usage_json, collected_at) "+
			"VALUES (?, ?, '2026-04-01', 7, '{\"2026-04-01\": {}}', '2026-04-01T10:00:00')", path, uuid); err != nil {
			t.Fatal(err)
		}
		if uuid == rkGone {
			continue
		}
		if err := os.WriteFile(path, []byte(claimsRaceTranscript(uuid)), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, ColFile{Path: path, Mtime: float64(10 - i), Project: "p"})
	}
	if _, err := db.Exec("INSERT INTO usage_request_claims (request_hash, owner_hash, calls, inp) VALUES (1, ?, 1, 7)",
		StableHash63(rkGone)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO savings_events (timestamp, event_type, tokens_saved) " +
		"VALUES ('2026-04-01T00:00:00', 'tool_archive', 1000)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	sub := filepath.Join(subDir, "agent-a1.jsonl")
	if err := os.WriteFile(sub, []byte(claimsRaceTranscript(rkSub)), 0o600); err != nil {
		t.Fatal(err)
	}
	rkHold(t, filepath.Join(dir, rkLocked+".jsonl"))
	rkHold(t, sub)

	saved := ColDepFindAllJSONL
	ColDepFindAllJSONL = func(*store.ColEnv) []ColFile { return files }
	t.Cleanup(func() { ColDepFindAllJSONL = saved })
	return e, files
}

// rkHold opens path sharing it with nobody until the test ends.
func rkHold(t *testing.T, path string) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.CloseHandle(h) })
}

func rkInput(t *testing.T, db *platform.SQLDB, uuid string) int64 {
	t.Helper()
	return fxInt(t, db, "SELECT COALESCE(SUM(input_tokens), -1) FROM session_log WHERE session_uuid = '"+uuid+"'")
}

func TestRebuildKeepsSessionsItCannotReadAgain(t *testing.T) {
	e, _ := rkSessions(t)
	e.DB = fxOpen(t, e)
	ColCore(e)
	if err := e.DB.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := rkInput(t, e.DB, rkRead); n != 1000 {
		t.Errorf("readable session: input %d, want 1000 from its transcript", n)
	}
	for name, uuid := range map[string]string{"gone": rkGone, "locked": rkLocked, "locked subagent": rkSub} {
		if n := rkInput(t, e.DB, uuid); n != 7 {
			t.Errorf("%s: input %d, want the stored 7", name, n)
		}
	}
	if n := fxInt(t, e.DB, "SELECT COUNT(*) FROM usage_request_claims WHERE request_hash = 1"); n != 1 {
		t.Error("the claims of the session without a transcript are gone")
	}
	if n := fxInt(t, e.DB, "SELECT COUNT(*) FROM savings_events"); n != 1 {
		t.Errorf("savings_events has %d rows, want 1", n)
	}
}

// An upgrade reads the same sessions again as stale rows, without --rebuild.
func TestUpgradeKeepsSessionsItCannotReadAgain(t *testing.T) {
	e, _ := rkSessions(t)
	e.Rebuild = false
	e.DB = fxOpen(t, e)
	if _, err := e.DB.Exec("PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	ColCore(e)
	if err := e.DB.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := rkInput(t, e.DB, rkRead); n != 1000 {
		t.Errorf("readable session: input %d, want 1000 from its transcript", n)
	}
	for name, uuid := range map[string]string{"gone": rkGone, "locked": rkLocked, "locked subagent": rkSub} {
		if n := rkInput(t, e.DB, uuid); n != 7 {
			t.Errorf("%s: input %d, want the stored 7", name, n)
		}
	}
	stale := colStaleUsageRowPaths(e.DB)
	for name, uuid := range map[string]string{"locked": rkLocked, "locked subagent": rkSub} {
		found := false
		for path := range stale {
			found = found || filepath.Base(path) == uuid+".jsonl"
		}
		if !found {
			t.Errorf("%s: not left for the next run", name)
		}
	}
}

func TestInterruptedRebuildLosesNothing(t *testing.T) {
	e, files := rkSessions(t)
	saved := DepParseSession
	t.Cleanup(func() { DepParseSession = saved })
	DepParseSession = func(e *store.ColEnv, path string) pyx.Dict {
		if path != files[0].Path {
			panic("killed")
		}
		return saved(e, path)
	}
	e.DB = fxOpen(t, e)
	func() {
		defer func() { _ = recover() }()
		ColCore(e)
		t.Error("the rebuild was not interrupted")
	}()
	e.DB.Close()
	db := fxOpen(t, e)
	if n := fxInt(t, db, "SELECT COUNT(*) FROM session_log"); n != 4 {
		t.Errorf("session_log has %d rows after an interrupted rebuild, want 4", n)
	}
}

// A copy of a session whose stored transcript is gone does not clear the
// stored per-day usage, which nothing could fill again.
func TestSmallerCopyKeepsDaysOfAGoneTranscript(t *testing.T) {
	e, files := rkSessions(t)
	db := fxOpen(t, e)
	gone := filepath.Join(filepath.Dir(files[0].Path), "old", rkRead+".jsonl")
	if _, err := db.Exec("UPDATE session_log SET jsonl_path = ?, message_count = 999 WHERE session_uuid = ?", gone, rkRead); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	e.DB = db
	ColCore(e)
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := fxInt(t, db, "SELECT COUNT(*) FROM session_log WHERE message_count = 999 AND daily_usage_json IS NOT NULL"); n != 1 {
		t.Error("the stored session lost its per-day usage")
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
