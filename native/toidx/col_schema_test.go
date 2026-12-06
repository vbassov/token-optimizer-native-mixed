package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// colSchTestEnv is a colEnv over a temp home: snapshot dir <tmp>/snap.
func colSchTestEnv(t *testing.T, env map[string]string) (*colEnv, *[]string) {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	snap := filepath.Join(tmp, "snap")
	trends := filepath.Join(snap, "trends.db")
	q := &ptQEnv{
		lookup:    func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		claudeDir: filepath.Join(home, ".claude"),
		cacheDir:  filepath.Join(home, ".claude", "token-optimizer"),
		trendsDB:  func() (string, bool) { return trends, true },
		now:       time.Now(),
	}
	var warns []string
	e := &colEnv{ptQEnv: q, Home: home, SnapDir: snap, TrendsPath: trends, Days: 90,
		Warn: func(s string) { warns = append(warns, s) }, t0: time.Now()}
	return e, &warns
}

// colSchStubAggregates replaces P3's step for the test.
func colSchStubAggregates(t *testing.T) *int {
	calls := 0
	prev := colStepAggregates
	colStepAggregates = func(e *colEnv) {
		if e.DB == nil {
			t.Fatal("aggregates without e.DB")
		}
		calls++
	}
	t.Cleanup(func() { colStepAggregates = prev })
	return &calls
}

func colSchMaster(t *testing.T, db *pyDB) map[string]bool {
	rows, err := db.query("SELECT type, name FROM sqlite_master")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, r := range rows {
		have[r[0].(string)+":"+r[1].(string)] = true
	}
	return have
}

func TestColSchemaFreshDB(t *testing.T) {
	e, warns := colSchTestEnv(t, nil)
	aggs := colSchStubAggregates(t)
	db := colInitTrendsDB(e)
	if e.DB != db {
		t.Fatal("e.DB not set")
	}
	have := colSchMaster(t, db)
	for _, tb := range append(append([]string{}, ptQTrendsTables...), "activity_dating_v1_journal", "daily_stats_pre_activity_v1",
		"model_daily_pre_activity_v1", "skill_daily_pre_activity_v1", "subagent_daily_pre_activity_v1") {
		if !have["table:"+tb] {
			t.Errorf("missing table %s", tb)
		}
	}
	for _, ix := range ptQTrendsIndexes {
		if !have["index:"+ix] {
			t.Errorf("missing index %s", ix)
		}
	}
	for table, cols := range ptQTrendsColumns {
		got, err := colTableColumns(db, table)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cols {
			if !got[c] {
				t.Errorf("missing column %s.%s", table, c)
			}
		}
	}
	if row, _ := db.queryRow("SELECT sql FROM sqlite_master WHERE name='session_log'"); row == nil ||
		!strings.HasPrefix(row[0].(string), "CREATE TABLE session_log (\n    id INTEGER PRIMARY KEY AUTOINCREMENT,\n") {
		t.Errorf("session_log sql = %v", row)
	}
	if row, _ := db.queryRow("SELECT 1 FROM sqlite_temp_master WHERE type='view' AND name='session_activity'"); row == nil {
		t.Error("TEMP view session_activity missing")
	}
	if _, err := db.query("SELECT * FROM session_activity"); err != nil {
		t.Errorf("session_activity: %v", err)
	}
	if *aggs != 1 {
		t.Errorf("aggregate rebuilds = %d, want 1 (activity_dating_v1)", *aggs)
	}
	if row, _ := db.queryRow("PRAGMA journal_mode"); row[0] != "wal" {
		t.Errorf("journal_mode %v", row[0])
	}
	if row, _ := db.queryRow("PRAGMA wal_autocheckpoint"); row[0] != int64(100) {
		t.Errorf("wal_autocheckpoint %v", row[0])
	}
	db.close()
	if len(*warns) != 0 {
		t.Errorf("warnings: %q", *warns)
	}
	if !e.ptQEnv.trendsReady() {
		t.Fatal("trendsReady false after a fresh init")
	}

	// A second init changes nothing: a watcher connection sees no commit.
	w, err := pyConnect(e.TrendsPath, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	v1, _ := w.queryRow("PRAGMA data_version")
	db2 := colInitTrendsDB(e)
	if db2.inTransaction() {
		t.Error("init left a transaction open")
	}
	db2.close()
	v2, _ := w.queryRow("PRAGMA data_version")
	if v1[0] != v2[0] {
		t.Errorf("second init committed something (data_version %v -> %v)", v1[0], v2[0])
	}
	if *aggs != 1 {
		t.Errorf("second init rebuilt aggregates")
	}
}

func TestColSchemaLegacyDB(t *testing.T) {
	e, warns := colSchTestEnv(t, nil)
	colSchStubAggregates(t)
	parsed := 0
	prevParse := colSchemaParseSession
	colSchemaParseSession = func(e *colEnv, path string) pyObj { parsed++; return nil }
	t.Cleanup(func() { colSchemaParseSession = prevParse })

	if err := os.MkdirAll(e.SnapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := pyConnect(e.TrendsPath, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	uuid := "0123abcd-0000-1111-2222-333344445555"
	jp := `C:\Users\x\.claude\projects\p\` + uuid + ".jsonl"
	for _, s := range []string{
		"CREATE TABLE session_log (id INTEGER PRIMARY KEY AUTOINCREMENT, jsonl_path TEXT UNIQUE, date TEXT NOT NULL, project TEXT, api_calls INTEGER, quality_grade TEXT, quality_score REAL, collected_at TEXT)",
		"CREATE TABLE savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, detail TEXT)",
	} {
		if _, err := old.exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.exec("INSERT INTO session_log (jsonl_path, date, api_calls, quality_grade, quality_score) VALUES (?, '2026-01-02', 7, '?', 100)", jp); err != nil {
		t.Fatal(err)
	}
	if _, err := old.exec("INSERT INTO savings_events (timestamp, event_type, session_id) VALUES ('t', 'x', ?), ('t', 'x', 'abc123'), ('t', 'x', 'demo')", uuid); err != nil {
		t.Fatal(err)
	}
	old.commit()
	old.close()

	db := colInitTrendsDB(e)
	defer db.close()
	cols, _ := colTableColumns(db, "session_log")
	for _, c := range ptQTrendsColumns["session_log"] {
		if !cols[c] {
			t.Errorf("column %s not added", c)
		}
	}
	row, err := db.queryRow("SELECT session_uuid, platform, quality_score, date, first_activity_day, is_sidechain, daily_calls_json FROM session_log")
	if err != nil {
		t.Fatal(err)
	}
	if row[0] != uuid || row[1] != "claude" || row[2] != nil || row[3] != "" || row[4] != nil || row[5] != nil || row[6] != nil {
		t.Errorf("session_log row = %#v", row)
	}
	rows, _ := db.query("SELECT session_id, session_uuid, unjoinable FROM savings_events ORDER BY id")
	if rows[0][1] != uuid || rows[1][2] != int64(1) || rows[2][2] != int64(0) || rows[2][1] != nil {
		t.Errorf("savings_events = %#v", rows)
	}
	for _, k := range []string{"sidechain_classifier_v2_done", "reported_token_backfill_done"} {
		if r, _ := db.queryRow("SELECT 1 FROM token_optimizer_meta WHERE key=?", k); r == nil {
			t.Errorf("%s not set after a short (final) batch", k)
		}
	}
	if parsed != 1 {
		t.Errorf("reported backfill parsed %d transcripts", parsed)
	}
	if r, _ := db.queryRow("SELECT old_date FROM activity_dating_v1_journal"); r == nil || r[0] != "2026-01-02" {
		t.Errorf("journal = %v", r)
	}
	if len(*warns) != 0 {
		t.Errorf("warnings: %q", *warns)
	}
}

func TestColSchemaActivityRepairCalls(t *testing.T) {
	e, _ := colSchTestEnv(t, nil)
	colSchStubAggregates(t)
	prevParse := colSchemaParseSession
	colSchemaParseSession = func(*colEnv, string) pyObj { return nil }
	t.Cleanup(func() { colSchemaParseSession = prevParse })
	os.MkdirAll(e.SnapDir, 0o755)
	old, _ := pyConnect(e.TrendsPath, time.Second, false)
	old.exec("CREATE TABLE session_log (id INTEGER PRIMARY KEY AUTOINCREMENT, jsonl_path TEXT UNIQUE, date TEXT NOT NULL, api_calls INTEGER, daily_usage_json TEXT, collected_at TEXT)")
	old.exec(`INSERT INTO session_log (jsonl_path, date, api_calls, daily_usage_json) VALUES ('a', 'x', 4, '{"2026-03-04": {"opus": {}}}'), ('b', 'x', 4, '{"2026-03-04": {}, "bad": {}}')`)
	old.commit()
	old.close()
	// A stale anchor is archived on migration; an activity_basis=1 one stays.
	os.WriteFile(filepath.Join(e.SnapDir, "workload_anchor.json"), []byte(`{"activity_basis": 0}`), 0o644)
	os.WriteFile(filepath.Join(e.SnapDir, "workload_anchor.json.pre-activity-v1"), []byte(`{}`), 0o644)
	os.WriteFile(filepath.Join(e.SnapDir, "subagent_pool.json"), []byte(`{"activity_basis": 1}`), 0o644)
	db := colInitTrendsDB(e)
	defer db.close()
	rows, _ := db.query("SELECT date, first_activity_day, last_activity_day, daily_calls_json FROM session_log ORDER BY id")
	if rows[0][0] != "2026-03-04" || rows[0][1] != "2026-03-04" || rows[0][3] != `{"2026-03-04": 4}` {
		t.Errorf("row a = %#v", rows[0])
	}
	if rows[1][0] != "2026-03-04" || rows[1][3] != nil {
		t.Errorf("row b = %#v", rows[1])
	}
	if _, err := os.Stat(filepath.Join(e.SnapDir, "workload_anchor.json.pre-activity-v1.2")); err != nil {
		t.Error("stale anchor not archived to .pre-activity-v1.2")
	}
	if _, err := os.Stat(filepath.Join(e.SnapDir, "subagent_pool.json")); err != nil {
		t.Error("activity_basis=1 file moved")
	}
}

func TestColSchemaEnsureTrendsReady(t *testing.T) {
	e, _ := colSchTestEnv(t, nil)
	colSchStubAggregates(t)
	if !colEnsureTrendsReady(e.ptQEnv) || !e.ptQEnv.trendsReady() {
		t.Fatal("not ready after colEnsureTrendsReady")
	}
	// A hand-off inside is a false, not a panic.
	e2, _ := colSchTestEnv(t, nil)
	prev := colStepAggregates
	colStepAggregates = func(*colEnv) { colFail("x") }
	defer func() { colStepAggregates = prev }()
	if colEnsureTrendsReady(e2.ptQEnv) {
		t.Fatal("ready despite a hand-off")
	}
}

func TestColSchemaSessionWrite(t *testing.T) {
	e, _ := colSchTestEnv(t, nil)
	colSchStubAggregates(t)
	db := colInitTrendsDB(e)
	defer db.close()
	if _, err := db.exec("INSERT INTO session_log (jsonl_path, date) VALUES ('a', 'd'), ('b', 'd')"); err != nil {
		t.Fatal(err)
	}
	db.commit()
	n, ok := colSessionWrite(db, "UPDATE session_log SET topic = ?", []any{"t"}, nil)
	if !ok || n != 2 {
		t.Fatalf("unlocked write: n=%d ok=%v", n, ok)
	}
	n, ok = colSessionWrite(db, "UPDATE session_log SET topic = ? WHERE jsonl_path = ?", nil, [][]any{{"u", "a"}, {"v", "b"}})
	if !ok || n != 2 || !db.inTransaction() {
		t.Fatalf("many write: n=%d ok=%v tx=%v", n, ok, db.inTransaction())
	}
	db.commit()

	other, _ := pyConnect(e.TrendsPath, time.Second, false)
	defer other.close()
	if err := other.begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	var slept time.Duration
	prevSleep := colSchSleep
	colSchSleep = func(d time.Duration) { slept += d; time.Sleep(d) }
	defer func() { colSchSleep = prevSleep }()
	start := time.Now()
	_, ok = colSessionWrite(db, "UPDATE session_log SET topic = 'w'", nil, nil)
	el := time.Since(start)
	if ok {
		t.Fatal("locked write reported ok")
	}
	if el > 2*time.Second || slept == 0 {
		t.Errorf("locked write took %v (slept %v)", el, slept)
	}
	if row, _ := db.queryRow("PRAGMA busy_timeout"); row[0] != int64(5000) {
		t.Errorf("busy_timeout not restored: %v", row[0])
	}
	if _, err := colSchExec(db, "UPDATE session_log SET topic = 'w'"); err == nil || !strings.Contains(err.Error(), "session_log write deferred") {
		t.Errorf("colExec on a locked db: %v", err)
	}
	other.rollback()
	db.rollback()
	if _, _, err := colSessionWriteErr(db, "UPDATE session_log SET nope = 1", nil, nil, colSessionWriteBudget); err == nil {
		t.Error("non-lock error swallowed")
	}
	if pyMatch(colSessionWriteRe, "  insert or replace into `session_log` (x)") == nil ||
		pyMatch(colSessionWriteRe, "INSERT INTO session_log_aliases (x)") != nil ||
		pyMatch(colSessionWriteRe, "DELETE FROM session_log") == nil {
		t.Error("_SESSION_WRITE regex")
	}
}

func TestColSchemaRunOrigin(t *testing.T) {
	for want, env := range map[string]map[string]string{
		"local":  {},
		"cloud":  {"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE": "cloud_default"},
		"cowork": {"CLAUDE_PLUGIN_ROOT": `C:\x\plugins\synced\y`},
		"remote": {"CLAUDE_CODE_REMOTE": "true"},
	} {
		e, _ := colSchTestEnv(t, env)
		if got := colRunOrigin(e); got != want {
			t.Errorf("%v: %s, want %s", env, got, want)
		}
	}
	e, _ := colSchTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_REMOTE_HOST": "local", "CLAUDE_CODE_REMOTE": "1"})
	if colRunOrigin(e) != "local" {
		t.Error("pin local")
	}
}

func TestColSchemaCountedViews(t *testing.T) {
	e, _ := colSchTestEnv(t, nil)
	colSchStubAggregates(t)
	db := colInitTrendsDB(e)
	defer db.close()
	tr := filepath.Join(t.TempDir(), "x", "-tmp-to-bench-M1-abc", "s.jsonl")
	os.MkdirAll(filepath.Dir(tr), 0o755)
	os.WriteFile(tr, []byte(`{"type":"user"}`+"\n"), 0o644)
	for _, s := range []string{
		"CREATE TABLE archive_void_evidence_v2 (event_id INTEGER, path TEXT, size INTEGER, mtime_ns INTEGER, parent TEXT, fingerprint TEXT)",
		"CREATE TABLE compression_fixture_verdicts (event_id INTEGER PRIMARY KEY, verdict TEXT NOT NULL)",
		"INSERT INTO savings_events (timestamp, event_type, tokens_saved, session_id) VALUES ('2026-01-01T00:00:00', 'x', 5, 'sess'), ('2026-01-01T00:00:00', 'x', 5, 'test-session-1'), ('2026-01-01T00:00:00', 'x', 5, 'bench')",
		"INSERT INTO session_log (jsonl_path, date, session_uuid) VALUES ('" + tr + "', 'd', 'bench')",
	} {
		if _, err := db.exec(s); err != nil {
			t.Fatal(err)
		}
	}
	db.commit()
	if colCountedTable(db, "savings_events") != "counted_savings_events" {
		t.Fatal("views not created")
	}
	rows, err := db.query("SELECT session_id FROM counted_savings_events")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "sess" {
		t.Errorf("counted rows = %v", rows)
	}
	if _, err := db.query(colCountedMediaCandidateSQL, "2026-01-01"); err != nil {
		t.Errorf("media candidate SQL: %v", err)
	}
	// The bench transcript gains usage: it counts.
	os.WriteFile(tr, []byte(`{"type":"assistant","message":{"usage":{"input_tokens":3}}}`+"\n"), 0o644)
	if !colHasUsage(tr) {
		t.Error("has_usage false")
	}
}

func TestColSchemaFingerprint(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "it's", "s.jsonl")
	os.MkdirAll(filepath.Join(dir, "it's", "s", "subagents"), 0o755)
	os.WriteFile(parent, []byte("abc"), 0o644)
	sub := filepath.Join(dir, "it's", "s", "subagents", "agent-1.jsonl")
	os.WriteFile(sub, []byte("de"), 0o644)
	os.WriteFile(filepath.Join(dir, "it's", "s", "subagents", "other.jsonl"), []byte("x"), 0o644)
	st1, _ := os.Stat(parent)
	st2, _ := os.Stat(sub)
	esc := func(s string) string { return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"` }
	want := "[(" + esc(parent) + ", 3, " + strconv.FormatInt(st1.ModTime().UnixNano(), 10) + "), (" +
		esc(sub) + ", 2, " + strconv.FormatInt(st2.ModTime().UnixNano(), 10) + ")]"
	sum := sha256.Sum256([]byte(want))
	fp, ok := colSessionFingerprint(strings.ReplaceAll(parent, `\`, "/"))
	if !ok || fp != hex.EncodeToString(sum[:]) {
		t.Fatalf("fingerprint %q ok=%v, want sha256 of %s", fp, ok, want)
	}
	if colProofCurrent(sub, int64(2), st2.ModTime().UnixNano(), parent, fp) != 1 {
		t.Error("proof_current 0 for a current proof")
	}
	if colProofCurrent(sub, int64(3), st2.ModTime().UnixNano(), parent, fp) != 0 {
		t.Error("proof_current 1 for a stale size")
	}
}
