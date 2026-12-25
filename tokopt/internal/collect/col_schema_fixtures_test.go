package collect

// Fixture tests for the trends.db migrations (audit D5). Each layout is built
// from the CREATE statements of the release that wrote it, taken from git:
//   - fxV548Schema: measure._SCHEMA of 5.4.8 (cac1ddd8^), the last release
//     before the streaming-aware recount; its databases carry user_version 2.
//   - fxV51360Schema: measure._SCHEMA of 5.13.60 (51aec921), whose
//     usage_request_claims held only (request_hash, owner_hash).
//
// Each fixture is seeded with invented rows, opened through colInitTrendsDB
// twice, and checked for kept rows and the final schema. All data is made up;
// every database lives under t.TempDir().

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const fxV548Schema = `
CREATE TABLE IF NOT EXISTS session_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    jsonl_path TEXT UNIQUE,
    date TEXT NOT NULL,
    project TEXT,
    duration_minutes REAL,
    input_tokens INTEGER,
    output_tokens INTEGER,
    message_count INTEGER,
    api_calls INTEGER,
    cache_hit_rate REAL,
    cache_create_1h_tokens INTEGER DEFAULT 0,
    cache_create_5m_tokens INTEGER DEFAULT 0,
    cache_ttl_scanned INTEGER DEFAULT 0,
    avg_call_gap_seconds REAL,
    max_call_gap_seconds REAL,
    p95_call_gap_seconds REAL,
    skills_json TEXT,
    subagents_json TEXT,
    tool_calls_json TEXT,
    model_usage_json TEXT,
    version TEXT,
    slug TEXT,
    topic TEXT,
    collected_at TEXT
);
CREATE TABLE IF NOT EXISTS daily_stats (
    date TEXT PRIMARY KEY,
    session_count INTEGER,
    total_input INTEGER,
    total_output INTEGER,
    total_duration REAL,
    avg_cache_hit REAL
);
CREATE TABLE IF NOT EXISTS skill_daily (
    date TEXT, skill TEXT, session_count INTEGER, invocations INTEGER, PRIMARY KEY (date, skill)
);
CREATE TABLE IF NOT EXISTS model_daily (
    date TEXT, model TEXT, total_tokens INTEGER, PRIMARY KEY (date, model)
);
CREATE TABLE IF NOT EXISTS subagent_daily (
    date TEXT, agent_type TEXT, spawn_count INTEGER, PRIMARY KEY (date, agent_type)
);
CREATE TABLE IF NOT EXISTS savings_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    event_type TEXT NOT NULL,
    tokens_saved INTEGER DEFAULT 0,
    cost_saved_usd REAL DEFAULT 0.0,
    session_id TEXT,
    detail TEXT
);
CREATE TABLE IF NOT EXISTS compression_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    session_id TEXT,
    feature TEXT NOT NULL,
    command_pattern TEXT,
    original_tokens INTEGER DEFAULT 0,
    compressed_tokens INTEGER DEFAULT 0,
    compression_ratio REAL DEFAULT 0.0,
    quality_preserved INTEGER DEFAULT 1,
    verified INTEGER DEFAULT 0,
    detail TEXT
);
`

const fxV51360Schema = `
CREATE TABLE IF NOT EXISTS counted_reread (
    event_key TEXT PRIMARY KEY,
    source TEXT,
    session_uuid TEXT,
    event_ts TEXT,
    event_month TEXT,
    tokens INTEGER DEFAULT 0,
    oneshot_usd REAL DEFAULT 0.0,
    reread_tokens INTEGER DEFAULT 0,
    reread_usd REAL DEFAULT 0.0,
    turns_counted INTEGER DEFAULT 0,
    transcript_mtime REAL,
    computed_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_counted_reread_session ON counted_reread (session_uuid);
CREATE TABLE IF NOT EXISTS session_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    jsonl_path TEXT UNIQUE,
    date TEXT NOT NULL,
    project TEXT,
    duration_minutes REAL,
    input_tokens INTEGER,
    output_tokens INTEGER,
    message_count INTEGER,
    api_calls INTEGER,
    cache_hit_rate REAL,
    cache_create_1h_tokens INTEGER DEFAULT 0,
    cache_create_5m_tokens INTEGER DEFAULT 0,
    cache_ttl_scanned INTEGER DEFAULT 0,
    avg_call_gap_seconds REAL,
    max_call_gap_seconds REAL,
    p95_call_gap_seconds REAL,
    skills_json TEXT,
    subagents_json TEXT,
    tool_calls_json TEXT,
    model_usage_json TEXT,
    all_model_usage_json TEXT,
    model_usage_breakdown_json TEXT,
    version TEXT,
    slug TEXT,
    topic TEXT,
    collected_at TEXT,
    quality_score REAL,
    quality_grade TEXT,
    stale_waste_tokens INTEGER DEFAULT 0,
    session_uuid TEXT,
    is_sidechain INTEGER DEFAULT 0,
    sidechain_reason TEXT,
    reported_input_tokens INTEGER,
    reported_output_tokens INTEGER,
    reported_model_usage_json TEXT,
    daily_usage_json TEXT,
    origin TEXT
);
CREATE TABLE IF NOT EXISTS session_log_aliases (
    jsonl_path TEXT PRIMARY KEY,
    session_uuid TEXT,
    collected_at TEXT
);
CREATE TABLE IF NOT EXISTS usage_request_claims (
    request_hash INTEGER PRIMARY KEY,
    owner_hash INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS daily_stats (
    date TEXT PRIMARY KEY,
    session_count INTEGER,
    total_input INTEGER,
    total_output INTEGER,
    total_duration REAL,
    avg_cache_hit REAL,
    avg_quality_score REAL,
    worst_grade TEXT
);
CREATE TABLE IF NOT EXISTS skill_daily (
    date TEXT, skill TEXT, session_count INTEGER, invocations INTEGER, PRIMARY KEY (date, skill)
);
CREATE TABLE IF NOT EXISTS model_daily (
    date TEXT, model TEXT, total_tokens INTEGER, PRIMARY KEY (date, model)
);
CREATE TABLE IF NOT EXISTS subagent_daily (
    date TEXT, agent_type TEXT, spawn_count INTEGER, PRIMARY KEY (date, agent_type)
);
CREATE TABLE IF NOT EXISTS savings_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    event_type TEXT NOT NULL,
    tokens_saved INTEGER DEFAULT 0,
    cost_saved_usd REAL DEFAULT 0.0,
    session_id TEXT,
    session_uuid TEXT,
    detail TEXT,
    model TEXT,
    unjoinable INTEGER DEFAULT 0
);
CREATE TABLE IF NOT EXISTS compression_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    session_id TEXT,
    session_uuid TEXT,
    feature TEXT NOT NULL,
    command_pattern TEXT,
    original_tokens INTEGER DEFAULT 0,
    compressed_tokens INTEGER DEFAULT 0,
    compression_ratio REAL DEFAULT 0.0,
    quality_preserved INTEGER DEFAULT 1,
    verified INTEGER DEFAULT 0,
    detail TEXT,
    model TEXT,
    tier TEXT
);
CREATE INDEX IF NOT EXISTS idx_session_log_date ON session_log (date);
CREATE INDEX IF NOT EXISTS idx_session_log_date_collected ON session_log (date DESC, collected_at DESC);
CREATE INDEX IF NOT EXISTS idx_savings_events_ts ON savings_events (timestamp);
CREATE INDEX IF NOT EXISTS idx_compression_events_ts ON compression_events (timestamp);
`

const fxUUID1 = "11111111-2222-4333-8444-555555555555"

const fxUUID2 = "66666666-7777-4888-9999-aaaaaaaaaaaa"

// fxEnv is a collect environment whose home, snapshot dir and transcripts
// folder are empty temp folders. A migration error fails the test.
func fxEnv(t *testing.T) *store.ColEnv {
	t.Helper()
	dir := t.TempDir()
	snap := filepath.Join(dir, "snap")
	claude := filepath.Join(dir, ".claude")
	q := &platform.Env{
		Lookup:          func(string) (string, bool) { return "", false },
		ClaudeDir:       claude,
		CacheDir:        filepath.Join(claude, "token-optimizer"),
		Now:             time.Now(),
		SkipRedactGuard: true,
	}
	e := &store.ColEnv{Env: q, Home: dir, SnapDir: snap, TrendsPath: filepath.Join(snap, "trends.db"),
		Days: 90, Quiet: true, T0: time.Now(),
		Warn: func(s string) { t.Errorf("warning: %s", s) }}
	q.TrendsDB = func() (string, bool) { return e.TrendsPath, true }
	e.CacheRoot = store.ColCacheRoot(e)
	return e
}

// fxBuild creates the database at e.TrendsPath from ddl, runs the seed
// statements and sets user_version.
func fxBuild(t *testing.T, e *store.ColEnv, ddl string, version int, seed ...string) {
	t.Helper()
	if err := store.MkdirLeafMode(e.SnapDir, 0o777); err != nil {
		t.Fatal(err)
	}
	db, err := platform.SQLConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ddl != "" {
		if err := db.Script(ddl); err != nil {
			t.Fatalf("fixture schema: %v", err)
		}
	}
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if version >= 0 {
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			t.Fatal(err)
		}
	}
}

// fxInit runs store.ColInitTrendsDB and closes the connection it returns.
func fxInit(t *testing.T, e *store.ColEnv) {
	t.Helper()
	db := store.ColInitTrendsDB(e)
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	e.DB = nil
}

func fxOpen(t *testing.T, e *store.ColEnv) *platform.SQLDB {
	t.Helper()
	db, err := platform.SQLConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func fxScalar(t *testing.T, db *platform.SQLDB, q string) any {
	t.Helper()
	row, err := db.QueryRow(q)
	if err != nil || row == nil {
		t.Fatalf("%s: %v", q, err)
	}
	return row[0]
}

func fxInt(t *testing.T, db *platform.SQLDB, q string) int64 {
	t.Helper()
	n, _ := platform.SQLColInt(fxScalar(t, db, q))
	return n
}

// fxMaster is the schema as sqlite_master holds it, sorted.
func fxMaster(t *testing.T, db *platform.SQLDB) string {
	t.Helper()
	rows, err := db.Query("SELECT type, name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%v %v %v\n", r[0], r[1], r[2])
	}
	return b.String()
}

// fxColumns is table -> sorted column names, for every table.
func fxColumns(t *testing.T, db *platform.SQLDB) map[string][]string {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, r := range rows {
		name := r[0].(string)
		cols, err := store.ColTableColumns(db, name)
		if err != nil {
			t.Fatal(err)
		}
		for c := range cols {
			out[name] = append(out[name], c)
		}
		sort.Strings(out[name])
	}
	return out
}

// fxCurrentColumns is the layout store.ColInitTrendsDB gives an empty database.
func fxCurrentColumns(t *testing.T) map[string][]string {
	t.Helper()
	e := fxEnv(t)
	fxInit(t, e)
	return fxColumns(t, fxOpen(t, e))
}

// fxWantSchema fails when a table or column of the current layout is missing.
// skip lists table.column pairs added outside store.ColInitTrendsDB.
func fxWantSchema(t *testing.T, got, want map[string][]string, skip ...string) {
	t.Helper()
	skipped := map[string]bool{}
	for _, s := range skip {
		skipped[s] = true
	}
	for table, cols := range want {
		have := map[string]bool{}
		for _, c := range got[table] {
			have[c] = true
		}
		if got[table] == nil {
			t.Errorf("table %s missing after the migration", table)
			continue
		}
		for _, c := range cols {
			if !have[c] && !skipped[table+"."+c] {
				t.Errorf("column %s.%s missing after the migration", table, c)
			}
		}
	}
}

// fxCounts is the row count of each table.
func fxCounts(t *testing.T, db *platform.SQLDB, tables ...string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, table := range tables {
		out[table] = fxInt(t, db, "SELECT COUNT(*) FROM "+table)
	}
	return out
}

func fxWantCounts(t *testing.T, stage string, got, want map[string]int64) {
	t.Helper()
	for table, n := range want {
		if got[table] != n {
			t.Errorf("%s: %s has %d rows, want %d", stage, table, got[table], n)
		}
	}
}

var fxV548Seed = []string{
	`INSERT INTO session_log (jsonl_path, date, project, input_tokens, output_tokens, message_count, api_calls, version, collected_at)
	 VALUES ('C:/gone/` + fxUUID1 + `.jsonl', '2026-04-01', 'p', 1000, 200, 10, 5, '2.1.0', '2026-04-01T10:00:00')`,
	`INSERT INTO session_log (jsonl_path, date, project, input_tokens, output_tokens, message_count, api_calls, version, collected_at)
	 VALUES ('C:/gone/` + fxUUID2 + `.jsonl', '2026-04-02', 'p', 3000, 400, 20, 9, '2.1.0', '2026-04-02T10:00:00')`,
	`INSERT INTO daily_stats VALUES ('2026-04-01', 1, 1000, 200, 5.0, 0.5)`,
	`INSERT INTO model_daily VALUES ('2026-04-01', 'claude-sonnet-4', 1200)`,
	`INSERT INTO skill_daily VALUES ('2026-04-01', 'x', 1, 2)`,
	`INSERT INTO subagent_daily VALUES ('2026-04-01', 'Explore', 3)`,
	// Two identical rows: init keeps both; the v2 recount keeps one.
	`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail)
	 VALUES ('2026-04-01T10:05:00', 'tool_archive', 5000, 0.015, '` + fxUUID1 + `', 'a')`,
	`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail)
	 VALUES ('2026-04-01T10:05:00', 'tool_archive', 5000, 0.015, '` + fxUUID1 + `', 'a')`,
	`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail)
	 VALUES ('2026-04-02T11:00:00', 'read_dedup', 700, 0.002, 'agent123', NULL)`,
	`INSERT INTO compression_events (timestamp, session_id, feature, command_pattern, original_tokens, compressed_tokens, compression_ratio)
	 VALUES ('2026-04-01T10:06:00', '` + fxUUID1 + `', 'bash_compress', 'git status', 900, 100, 0.8889)`,
	`INSERT INTO compression_events (timestamp, session_id, feature, command_pattern, original_tokens, compressed_tokens, compression_ratio)
	 VALUES ('2026-04-02T11:01:00', '` + fxUUID2 + `', 'bash_compress', 'npm test', 4000, 400, 0.9)`,
}

var fxHookTables = []string{"savings_events", "compression_events", "counted_reread"}

// A 5.4.8 database (user_version 2): init keeps every row, brings each table
// to the current layout, and a second init changes nothing.
func TestTrendsFixtureV2Init(t *testing.T) {
	want := fxCurrentColumns(t)
	e := fxEnv(t)
	fxBuild(t, e, fxV548Schema, 2, fxV548Seed...)

	// daily_stats, model_daily, skill_daily and subagent_daily are not
	// counted: init rebuilds them from session_log.
	counts := map[string]int64{"session_log": 2, "savings_events": 3, "compression_events": 2}
	tables := make([]string, 0, len(counts))
	for k := range counts {
		tables = append(tables, k)
	}
	var master string
	for run := 1; run <= 2; run++ {
		fxInit(t, e)
		db := fxOpen(t, e)
		stage := fmt.Sprintf("init %d", run)
		fxWantCounts(t, stage, fxCounts(t, db, tables...), counts)
		fxWantSchema(t, fxColumns(t, db), want, "counted_reread.pricing_detail")
		if n := fxInt(t, db, "SELECT SUM(tokens_saved) FROM savings_events"); n != 10700 {
			t.Errorf("%s: savings tokens = %d, want 10700", stage, n)
		}
		if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE session_uuid = '"+fxUUID1+"'"); n != 2 {
			t.Errorf("%s: session_uuid backfilled on %d savings rows, want 2", stage, n)
		}
		if n := fxInt(t, db, "SELECT SUM(original_tokens) FROM compression_events"); n != 4900 {
			t.Errorf("%s: compression tokens = %d, want 4900", stage, n)
		}
		if n := fxInt(t, db, "SELECT SUM(input_tokens) FROM session_log"); n != 4000 {
			t.Errorf("%s: session_log input = %d, want 4000", stage, n)
		}
		// Init leaves the v2 -> v3 recount to collect (collect.ColCore).
		if v := fxInt(t, db, "PRAGMA user_version"); v != 2 {
			t.Errorf("%s: user_version = %d, want 2", stage, v)
		}
		m := fxMaster(t, db)
		if run == 2 && m != master {
			t.Errorf("the second init changed the schema:\nfirst:\n%s\nsecond:\n%s", master, m)
		}
		master = m
		db.Close()
	}
}

// The v2 -> v3 upgrade (colUpgradeHistory, reached from collect.ColCore) keeps
// the sessions, marked for a new read of their transcripts, and the
// hook-recorded savings, and removes the savings' exact duplicates (the lowest
// id stays, with its counted row); a second collect changes nothing.
func TestTrendsFixtureV2UpgradeKeepsHistory(t *testing.T) {
	e := fxEnv(t)
	fxBuild(t, e, fxV548Schema, 2, fxV548Seed...)
	fxInit(t, e)
	seed := fxOpen(t, e)
	for _, q := range []string{
		// The counted rows of the kept row (id 1) and of its duplicate (id 2).
		"INSERT INTO counted_reread (event_key, source, session_uuid, tokens) VALUES ('se:1', 'se', '" + fxUUID1 + "', 5000)",
		"INSERT INTO counted_reread (event_key, source, session_uuid, tokens) VALUES ('se:2', 'se', '" + fxUUID1 + "', 5000)",
		// Equal to the duplicates but for the detail: a distinct event.
		"INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail) " +
			"SELECT timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, 'b' FROM savings_events WHERE id = 1",
		// An exact duplicate of compression row 1.
		"INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, command_pattern, original_tokens, " +
			"compressed_tokens, compression_ratio) SELECT timestamp, session_id, session_uuid, feature, command_pattern, " +
			"original_tokens, compressed_tokens, compression_ratio FROM compression_events WHERE id = 1",
	} {
		if _, err := seed.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := seed.Commit(); err != nil {
		t.Fatal(err)
	}
	seed.Close()

	saved := ColDepFindAllJSONL
	ColDepFindAllJSONL = func(*store.ColEnv) []ColFile { return nil }
	t.Cleanup(func() { ColDepFindAllJSONL = saved })

	for run := 1; run <= 2; run++ {
		db := fxOpen(t, e)
		e.DB = db
		ColCore(e)
		e.DB = nil
		stage := fmt.Sprintf("collect %d", run)
		fxWantCounts(t, stage, fxCounts(t, db, append([]string{"session_log"}, fxHookTables...)...),
			map[string]int64{"session_log": 2, "savings_events": 3, "compression_events": 2, "counted_reread": 1})
		if n := len(colStaleUsageRowPaths(db)); n != 2 {
			t.Errorf("%s: %d sessions marked for a new read, want 2", stage, n)
		}
		if n := fxInt(t, db, "SELECT SUM(tokens_saved) FROM savings_events"); n != 10700 {
			t.Errorf("%s: savings tokens = %d, want 10700", stage, n)
		}
		if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE detail = 'a' AND id = 1"); n != 1 {
			t.Errorf("%s: the lowest id of the duplicates is not the one kept", stage)
		}
		if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE detail = 'b'"); n != 1 {
			t.Errorf("%s: %d rows of the distinct event, want 1", stage, n)
		}
		if v := fxScalar(t, db, "SELECT event_key FROM counted_reread"); v != "se:1" {
			t.Errorf("%s: counted row kept = %v, want se:1", stage, v)
		}
		if n := fxInt(t, db, "SELECT SUM(original_tokens) FROM compression_events"); n != 4900 {
			t.Errorf("%s: compression tokens = %d, want 4900", stage, n)
		}
		if v := fxInt(t, db, "PRAGMA user_version"); v != 3 {
			t.Errorf("%s: user_version = %d, want 3", stage, v)
		}
		db.Close()
	}
}

var fxV51360Seed = []string{
	`INSERT INTO session_log (jsonl_path, date, project, input_tokens, output_tokens, message_count, api_calls,
	   version, collected_at, session_uuid, quality_score, quality_grade)
	 VALUES ('C:/gone/` + fxUUID1 + `.jsonl', '2026-10-29', 'p', 1000, 200, 10, 5, '2.2.0', '2026-10-29T10:00:00', '` + fxUUID1 + `', 80, 'B')`,
	`INSERT INTO session_log (jsonl_path, date, project, input_tokens, output_tokens, message_count, api_calls,
	   version, collected_at, session_uuid, quality_score, quality_grade)
	 VALUES ('C:/gone/` + fxUUID2 + `.jsonl', '2026-10-30', 'p', 3000, 400, 20, 9, '2.2.0', '2026-10-30T10:00:00', '` + fxUUID2 + `', 90, 'A')`,
	`INSERT INTO session_log_aliases VALUES ('C:/gone/copy.jsonl', '` + fxUUID2 + `', '2026-10-30T10:00:00')`,
	`INSERT INTO usage_request_claims VALUES (101, 201)`,
	`INSERT INTO usage_request_claims VALUES (102, 202)`,
	`INSERT INTO daily_stats VALUES ('2026-10-29', 1, 1000, 200, 5.0, 0.5, 80, 'B')`,
	`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model)
	 VALUES ('2026-10-29T10:05:00', 'tool_archive', 5000, 0.015, '` + fxUUID1 + `', '` + fxUUID1 + `', 'a', 'sonnet')`,
	`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail)
	 VALUES ('2026-10-30T11:00:00', 'read_dedup', 700, 0.002, '` + fxUUID2 + `', NULL)`,
	`INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, original_tokens, compressed_tokens, tier)
	 VALUES ('2026-10-29T10:06:00', '` + fxUUID1 + `', '` + fxUUID1 + `', 'bash_compress', 900, 100, 'measured')`,
	`INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, tokens, reread_tokens)
	 VALUES ('se:1', 'se', '` + fxUUID1 + `', '2026-10-29T10:05:00', 5000, 40000)`,
	`INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, tokens, reread_tokens)
	 VALUES ('ce:1', 'ce', '` + fxUUID1 + `', '2026-10-29T10:06:00', 800, 6400)`,
}

// A 5.13.60 database (user_version 3, claims without the usage shares): init
// keeps every row except the old claims, which hold no amounts to carry over
// (see colMigrateClaims), and a second init changes nothing.
func TestTrendsFixture5xInit(t *testing.T) {
	want := fxCurrentColumns(t)
	e := fxEnv(t)
	fxBuild(t, e, fxV51360Schema, 3, fxV51360Seed...)

	// daily_stats is not counted: init rebuilds it from session_log.
	counts := map[string]int64{"session_log": 2, "session_log_aliases": 1, "usage_request_claims": 0,
		"savings_events": 2, "compression_events": 1, "counted_reread": 2}
	tables := make([]string, 0, len(counts))
	for k := range counts {
		tables = append(tables, k)
	}
	var master string
	for run := 1; run <= 2; run++ {
		fxInit(t, e)
		db := fxOpen(t, e)
		stage := fmt.Sprintf("init %d", run)
		fxWantCounts(t, stage, fxCounts(t, db, tables...), counts)
		fxWantSchema(t, fxColumns(t, db), want, "counted_reread.pricing_detail")
		if n := fxInt(t, db, "SELECT SUM(reread_tokens) FROM counted_reread"); n != 46400 {
			t.Errorf("%s: counted reread tokens = %d, want 46400", stage, n)
		}
		if n := fxInt(t, db, "SELECT SUM(tokens_saved) FROM savings_events"); n != 5700 {
			t.Errorf("%s: savings tokens = %d, want 5700", stage, n)
		}
		// The rows of the old parser are re-read from their transcripts by the
		// next collect, which also rebuilds their claims.
		if n := fxInt(t, db, "SELECT COUNT(*) FROM session_log WHERE usage_parser_version IS NULL"); n != 2 {
			t.Errorf("%s: %d session rows marked for a recount, want 2", stage, n)
		}
		if v := fxInt(t, db, "PRAGMA user_version"); v != 3 {
			t.Errorf("%s: user_version = %d, want 3", stage, v)
		}
		m := fxMaster(t, db)
		if run == 2 && m != master {
			t.Errorf("the second init changed the schema:\nfirst:\n%s\nsecond:\n%s", master, m)
		}
		master = m
		db.Close()
	}
}

// A table a hook creates first has the columns collect gives it.
func TestTrendsHookTablesMatchCollect(t *testing.T) {
	want := fxCurrentColumns(t)
	db, err := platform.SQLConnect(filepath.Join(t.TempDir(), "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for table := range store.TrendsTables {
		if _, err := store.TrendsEnsureTable(db, table); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if _, err := store.TrendsEnsureTable(db, table); err != nil { // idempotent
			t.Fatalf("%s again: %v", table, err)
		}
	}
	got := fxColumns(t, db)
	for _, table := range []string{"savings_events", "compression_events"} {
		if strings.Join(got[table], ",") != strings.Join(want[table], ",") {
			t.Errorf("%s: hook layout %v, collect layout %v", table, got[table], want[table])
		}
	}
}

// A current database: init twice more keeps every row and the schema text.
func TestTrendsFixtureCurrentInit(t *testing.T) {
	e := fxEnv(t)
	fxInit(t, e)
	db := fxOpen(t, e)
	for _, q := range []string{
		`INSERT INTO session_log (jsonl_path, date, input_tokens, session_uuid, usage_parser_version)
		 VALUES ('C:/gone/` + fxUUID1 + `.jsonl', '2026-12-01', 1000, '` + fxUUID1 + `', 3)`,
		`INSERT INTO usage_request_claims (request_hash, owner_hash, calls, inp, out, model, day)
		 VALUES (101, 201, 1, 10, 20, 'claude-opus-4-5', '2026-12-01')`,
		`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, origin)
		 VALUES ('2026-12-01T10:05:00', 'tool_archive', 5000, 0.015, '` + fxUUID1 + `', '` + fxUUID1 + `', 'local')`,
		`INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, original_tokens, compressed_tokens, tier)
		 VALUES ('2026-12-01T10:06:00', '` + fxUUID1 + `', '` + fxUUID1 + `', 'bash_compress', 900, 100, 'measured')`,
		`INSERT INTO counted_reread (event_key, source, session_uuid, tokens) VALUES ('se:1', 'se', '` + fxUUID1 + `', 5000)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	master := fxMaster(t, db)
	db.Close()

	counts := map[string]int64{"session_log": 1, "usage_request_claims": 1, "savings_events": 1,
		"compression_events": 1, "counted_reread": 1}
	tables := make([]string, 0, len(counts))
	for k := range counts {
		tables = append(tables, k)
	}
	for run := 1; run <= 2; run++ {
		fxInit(t, e)
		db := fxOpen(t, e)
		stage := fmt.Sprintf("re-init %d", run)
		fxWantCounts(t, stage, fxCounts(t, db, tables...), counts)
		if m := fxMaster(t, db); m != master {
			t.Errorf("%s changed the schema:\nbefore:\n%s\nafter:\n%s", stage, master, m)
		}
		db.Close()
	}
}
