package main

// col_schema.go: P1 of `toidx collect`, trends._init_trends_db
// (skills/token-optimizer/scripts/_measure/trends.py:763-1183) with
// measure._SCHEMA (measure.py:1378-1541) and trends._connect_trends_db
// (trends.py:637). Installs colStepInit.
//
// Every step mirrors the Python statement for statement, so the locks taken
// (and when) are the same: on an already-migrated database the run is the
// same chain of IF NOT EXISTS DDL, PRAGMA reads, cheap SELECTs and empty
// commits as Python's, and nothing takes the write lock that Python would not.
// Each `try: ... except sqlite3.Error: _log_migration_error(...)` block is a
// function returning the first *pyDBError; a Go bug or a hand-off still panics.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func init() {
	colStepInit = colInitTrendsDB
}

// colSchemaSQL is measure._SCHEMA, byte for byte (sqlite_master.sql keeps the
// statement text).
const colSchemaSQL = `
-- Counted-cumulative ledger: per-removal prevented-re-read records. One row per
-- counted removal event (savings_events 'se:<id>', measured compression_events
-- 'ce:<id>', or pre-ledger transcript marker 'mk:<sid>:<line>'). reread_* is
-- the removal's tokens x the deduped API turns from the event to the next real
-- compact_boundary in ITS OWN session, priced per-turn at that turn's model
-- cache-read rate. Computed incrementally in the collect pass; dashboard regen
-- only ever SUMs this table (never walks transcripts).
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
    computed_at TEXT,
    pricing_detail TEXT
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

-- Transcript copies of a session that lost dedupe to a more complete copy
-- (#200). Tracked so an unchanged losing copy is not re-parsed every flush,
-- while a copy that grows is re-checked and can take over.
CREATE TABLE IF NOT EXISTS session_log_aliases (
    jsonl_path TEXT PRIMARY KEY,
    session_uuid TEXT,
    collected_at TEXT
);

-- What each session has counted of each API request. The same request can sit
-- in more than one transcript (a resumed or forked session carries its parent's
-- history, and a copy may hold a longer streamed reply than another), so the
-- sessions together count the largest figure seen for it, once. The hashes are
-- of the request id and the session id; the rest is that session's share, with
-- the model and day it was billed to so the share survives its transcript
-- losing the record.
CREATE TABLE IF NOT EXISTS usage_request_claims (
    request_hash INTEGER NOT NULL,
    owner_hash INTEGER NOT NULL,
    calls INTEGER NOT NULL DEFAULT 0,
    inp INTEGER NOT NULL DEFAULT 0,
    out INTEGER NOT NULL DEFAULT 0,
    cr INTEGER NOT NULL DEFAULT 0,
    cc INTEGER NOT NULL DEFAULT 0,
    cc_1h INTEGER NOT NULL DEFAULT 0,
    cc_5m INTEGER NOT NULL DEFAULT 0,
    model TEXT,
    day TEXT,
    PRIMARY KEY (request_hash, owner_hash)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_usage_request_claims_owner ON usage_request_claims(owner_hash);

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
    date TEXT,
    skill TEXT,
    session_count INTEGER,
    invocations INTEGER,
    PRIMARY KEY (date, skill)
);

CREATE TABLE IF NOT EXISTS model_daily (
    date TEXT,
    model TEXT,
    total_tokens INTEGER,
    PRIMARY KEY (date, model)
);

CREATE TABLE IF NOT EXISTS subagent_daily (
    date TEXT,
    agent_type TEXT,
    spawn_count INTEGER,
    PRIMARY KEY (date, agent_type)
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

// colLegacyCompressionEventsSQL is the v4.x compression_events script of
// _init_trends_db (trends.py:1075-1091), byte for byte.
const colLegacyCompressionEventsSQL = `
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
                    model TEXT
                );
            `

// colPlatformPathSQL is measure._PLATFORM_PATH_SQL.
const colPlatformPathSQL = `REPLACE(jsonl_path, '\', '/')`

// colConnectTrends is trends._connect_trends_db(): sqlite3.connect (5 s busy
// timeout, WAL where the drive allows it: pyConnect) plus the standard
// pragmas; Python lets every error propagate.
func colConnectTrends(e *colEnv) *pyDB {
	db, err := colConnectTrendsErr(e.TrendsPath)
	if err != nil {
		colDBFail(err)
	}
	return db
}

func colConnectTrendsErr(path string) (*pyDB, error) {
	db, err := pyConnect(path, 5*time.Second, false)
	if err != nil {
		return nil, err
	}
	for _, p := range []string{"PRAGMA busy_timeout=5000",
		"PRAGMA wal_autocheckpoint=100", "PRAGMA journal_size_limit=67108864"} {
		if _, err := db.exec(p); err != nil {
			db.close()
			return nil, err
		}
	}
	return db, nil
}

// colSchDBErr converts a recovered colDBError / *pyDBError panic into the
// error a Python `except sqlite3.Error` sees; anything else re-panics.
func colSchCatch(err *error) {
	r := recover()
	if r == nil {
		return
	}
	if x, ok := r.(colDBError); ok {
		*err = x.err
		return
	}
	if ex, ok := r.(error); ok {
		var pe *pyDBError
		if errors.As(ex, &pe) {
			*err = ex
			return
		}
	}
	panic(r)
}

// colSchAggregates runs _rebuild_aggregate_tables(conn) (P3's colStepAggregates)
// on conn; a database error it raises comes back as err.
func colSchAggregates(e *colEnv, db *pyDB) (err error) {
	e.DB = db
	defer colSchCatch(&err)
	colStepAggregates(e)
	return nil
}

// colInitTrendsDB is _init_trends_db(): the connection with the schema and
// every migration in place. Installed as colStepInit; leaves e.DB set to it.
func colInitTrendsDB(e *colEnv) *pyDB {
	if err := os.MkdirAll(e.SnapDir, 0o777); err != nil {
		colFail("schema_snapshot_dir_mkdir")
	}
	db := colConnectTrends(e)
	e.DB = db
	ok := false
	defer func() {
		if !ok {
			db.close()
			if e.DB == db {
				e.DB = nil
			}
		}
	}()
	must := func(err error) {
		if err != nil {
			colDBFail(err)
		}
	}
	logged := func(step string, err error) {
		if err != nil {
			if !colSchIsDBErr(err) {
				colDBFail(err)
			}
			colLogMigrationError(e, step, err)
		}
	}
	must(db.script(colSchemaSQL))
	logged("session_log columns", colMigrateSessionLogColumns(db))
	logged("usage_request_claims", colMigrateClaims(db))
	for _, t := range []string{"savings_events", "compression_events"} {
		logged(t+" origin column", colMigrateOriginColumn(db, t))
	}
	must(colEnsureActivitySchema(db))
	logged("unmeasured quality scores", colMigrateUnmeasuredQuality(e, db))
	logged("session_uuid backfill", colBackfillSessionUUID(db))
	sidechainChanged := 0
	{
		n, _, err := colBackfillIsSidechain(db)
		sidechainChanged = n
		logged("sidechain backfill", err)
	}
	{
		_, err := colBackfillReportedTokenUsage(e, db)
		logged("reported token backfill", err)
	}
	if sidechainChanged > 0 {
		err := colSchAggregates(e, db)
		if err == nil {
			err = db.commit()
		}
		logged("aggregate rebuild", err)
	}
	logged("platform backfill", colBackfillPlatform(e, db))
	logged("daily_stats columns", colMigrateDailyStats(db))
	logged("savings_events columns", colMigrateSavingsEvents(db))
	logged("savings_events uuid backfill", colBackfillSavingsUUID(db))
	if _, err := db.exec("SELECT 1 FROM compression_events LIMIT 1"); err != nil {
		if !isOperational(err) {
			colDBFail(err)
		}
		err := db.script(colLegacyCompressionEventsSQL)
		if err == nil {
			err = db.commit()
		}
		logged("compression_events table", err)
	}
	logged("compression_events columns", colMigrateCompressionEvents(db))
	logged("compression_events uuid backfill", colBackfillCompressionUUID(db))
	must(db.commit())

	var preRows [][]any
	row, err := db.queryRow("SELECT 1 FROM schema_migrations WHERE name='activity_dating_v1'")
	must(err)
	if row == nil {
		preRows, err = db.query("SELECT jsonl_path,date,first_activity_day,last_activity_day,daily_calls_json FROM session_log")
		must(err)
	}
	if err := colActivityDatingMigration(e, db, preRows); err != nil {
		_ = db.rollback()
		db.close()
		e.DB = nil
		colLogMigrationError(e, "activity_dating_v1 migration", err)
		fresh := colConnectTrends(e)
		e.DB = fresh
		ok = true
		return fresh
	}
	ok = true
	e.DB = db
	return db
}

// colActivityDatingMigration is the try block of trends.py:1165-1173. Python
// catches every Exception there; a hand-off still propagates.
func colActivityDatingMigration(e *colEnv, db *pyDB, preRows [][]any) (err error) {
	defer colSchCatch(&err)
	repaired, err := colRepairActivityDates(db)
	if err != nil || !repaired {
		return err
	}
	if err := colSnapshotActivityDatingPrestate(db, preRows); err != nil {
		return err
	}
	if err := colSchAggregates(e, db); err != nil {
		return err
	}
	if err := colArchivePreActivityStateFiles(e); err != nil {
		return err
	}
	if _, err := db.exec("INSERT INTO schema_migrations(name) VALUES ('activity_dating_v1')"); err != nil {
		return err
	}
	return db.commit()
}

func colSchIsDBErr(err error) bool {
	var pe *pyDBError
	return errors.As(err, &pe)
}

// colMigrateSessionLogColumns is trends.py:773-860.
func colMigrateSessionLogColumns(db *pyDB) error {
	cols, err := colTableColumns(db, "session_log")
	if err != nil {
		return err
	}
	for _, c := range [][2]string{
		{"slug", "TEXT"}, {"topic", "TEXT"},
		{"cache_create_1h_tokens", "INTEGER DEFAULT 0"}, {"cache_create_5m_tokens", "INTEGER DEFAULT 0"},
		{"cache_ttl_scanned", "INTEGER DEFAULT 0"}, {"avg_call_gap_seconds", "REAL"},
		{"max_call_gap_seconds", "REAL"}, {"p95_call_gap_seconds", "REAL"},
		{"model_usage_breakdown_json", "TEXT"}, {"all_model_usage_json", "TEXT"},
		{"quality_score", "REAL"}, {"quality_grade", "TEXT"}, {"stale_waste_tokens", "INTEGER DEFAULT 0"},
		{"session_uuid", "TEXT"}, {"cost_usd", "REAL"}, {"cost_source", "TEXT"}, {"credits", "REAL"},
		{"platform", "TEXT"}, {"incomplete", "INTEGER DEFAULT 0"}, {"is_sidechain", "INTEGER"},
		{"sidechain_reason", "TEXT"}, {"reported_input_tokens", "INTEGER"}, {"reported_output_tokens", "INTEGER"},
		{"reported_model_usage_json", "TEXT"}, {"daily_usage_json", "TEXT"}, {"origin", "TEXT"},
		{"usage_parser_version", "INTEGER"},
	} {
		if !cols[c[0]] {
			if _, err := db.exec("ALTER TABLE session_log ADD COLUMN " + c[0] + " " + c[1]); err != nil {
				return err
			}
		}
	}
	return db.commit()
}

// colClaimsDayIndexSQL serves the dashboard's windowed reads of the claims
// (WHERE day >= ? AND day <= ?). It is made here and not in colSchemaSQL: a
// table from before the day column exists has to get that column first, and an
// index on a missing column would fail the whole schema script.
const colClaimsDayIndexSQL = "CREATE INDEX IF NOT EXISTS idx_usage_request_claims_day ON usage_request_claims(day)"

// colMigrateClaims is trends.py:864-875, plus the day index.
//
// A claims table without `inp` is the first layout (51aec921, 5.13.60, one
// day before e2853f00): (request_hash PRIMARY KEY, owner_hash), "this session
// counted this request first", with no amounts. Its rows cannot be carried
// into the share layout: a share row with zero amounts would say the owner
// counted nothing. Nothing is lost by recreating it: the session_log rows of
// that release carry usage_parser_version < colUsageParserVersion, so the
// next collect re-parses their transcripts and writes the claims again; a
// session whose transcript is gone keeps its session_log totals, and its old
// claim rows had no figures to keep.
func colMigrateClaims(db *pyDB) error {
	cols, err := colTableColumns(db, "usage_request_claims")
	if err != nil {
		return err
	}
	if len(cols) > 0 && !cols["inp"] {
		if _, err := db.exec("DROP TABLE usage_request_claims"); err != nil {
			return err
		}
		if err := db.script(colSchemaSQL); err != nil {
			return err
		}
	} else {
		for _, c := range []string{"model", "day"} {
			if len(cols) > 0 && !cols[c] {
				if _, err := db.exec("ALTER TABLE usage_request_claims ADD COLUMN " + c + " TEXT"); err != nil {
					return err
				}
			}
		}
	}
	if _, err := db.exec(colClaimsDayIndexSQL); err != nil {
		return err
	}
	return db.commit()
}

// colMigrateOriginColumn is trends.py:877-884.
func colMigrateOriginColumn(db *pyDB, table string) error {
	cols, err := colTableColumns(db, table)
	if err != nil {
		return err
	}
	if len(cols) > 0 && !cols["origin"] {
		if _, err := db.exec("ALTER TABLE " + table + " ADD COLUMN origin TEXT"); err != nil {
			return err
		}
		return db.commit()
	}
	return nil
}

// colMigrateUnmeasuredQuality is trends.py:891-900 (#360).
func colMigrateUnmeasuredQuality(e *colEnv, db *pyDB) error {
	row, err := db.queryRow("SELECT 1 FROM schema_migrations WHERE name='unmeasured_quality_null_v1'")
	if err != nil || row != nil {
		return err
	}
	n, err := colSchExec(db, "UPDATE session_log SET quality_score = NULL WHERE quality_grade = '?' AND quality_score IS NOT NULL")
	if err != nil {
		return err
	}
	if n > 0 {
		if err := colSchAggregates(e, db); err != nil {
			return err
		}
	}
	if _, err := db.exec("INSERT OR IGNORE INTO schema_migrations (name) VALUES ('unmeasured_quality_null_v1')"); err != nil {
		return err
	}
	return db.commit()
}

// colBackfillSessionUUID is trends.py:903-924.
func colBackfillSessionUUID(db *pyDB) error {
	if err := db.script("CREATE INDEX IF NOT EXISTS idx_session_log_uuid_date ON session_log (session_uuid, date DESC); CREATE INDEX IF NOT EXISTS idx_session_log_resume_activity ON session_log (COALESCE(NULLIF(last_activity_day,''),NULLIF(date,'')) DESC, COALESCE(collected_at,'') DESC, id DESC) WHERE session_uuid IS NOT NULL AND session_uuid != '';"); err != nil {
		return err
	}
	rows, err := db.query("SELECT id, jsonl_path FROM session_log " +
		"WHERE (session_uuid IS NULL OR session_uuid LIKE 'rollout-%') AND jsonl_path IS NOT NULL")
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		var updates [][]any
		for _, r := range rows {
			jp, ok := r[1].(string)
			if !ok {
				colFail("schema_session_uuid_path_not_text") // Path(bytes) TypeError, uncaught
			}
			stem := pyStem(jp)
			if stem != "" && stem != "unknown" {
				canonical := ptExtractSessionUUID(stem)
				if canonical == "" {
					canonical = stem
				}
				updates = append(updates, []any{canonical, r[0]})
			}
		}
		if len(updates) > 0 {
			if _, err := colExecMany(db, "UPDATE session_log SET session_uuid = ? WHERE id = ?", updates); err != nil {
				return err
			}
		}
	}
	return db.commit()
}

// colClaudeProjectsLikePatterns is trends._claude_projects_like_patterns().
func colClaudeProjectsLikePatterns(e *colEnv) []string {
	if e.ptQEnv == nil || e.claudeDir == "" {
		return nil
	}
	projects := filepath.Join(e.claudeDir, "projects")
	if e.Home != "" && strings.EqualFold(filepath.Clean(projects), filepath.Clean(filepath.Join(e.Home, ".claude", "projects"))) {
		return nil
	}
	form := strings.ReplaceAll(projects, `\`, "/")
	esc := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(form)
	return []string{esc + "/%"}
}

// colBackfillPlatform is trends.py:951-985: a read decides whether the
// UPDATEs (which take the write lock even when they match nothing) run.
func colBackfillPlatform(e *colEnv, db *pyDB) error {
	patterns := []any{"%/.claude/projects/%"}
	cfg := colClaudeProjectsLikePatterns(e)
	cfgWhere := ""
	if len(cfg) > 0 {
		parts := make([]string, len(cfg))
		for i := range cfg {
			parts[i] = colPlatformPathSQL + " LIKE ? ESCAPE '!'"
		}
		cfgWhere = strings.Join(parts, " OR ")
	}
	q := "SELECT 1 FROM session_log WHERE platform IS NULL AND (" + colPlatformPathSQL + " LIKE ?"
	if cfgWhere != "" {
		q += " OR " + cfgWhere
	}
	q += ") LIMIT 1"
	args := append([]any{}, patterns...)
	cfgArgs := make([]any, len(cfg))
	for i, p := range cfg {
		cfgArgs[i] = p
	}
	args = append(args, cfgArgs...)
	needs := true
	if row, err := db.queryRow(q, args...); err == nil {
		needs = row != nil
	} else if !colSchIsDBErr(err) {
		colDBFail(err)
	}
	if !needs {
		return nil
	}
	if _, err := colSchExec(db, "UPDATE session_log SET platform = ? WHERE platform IS NULL AND "+colPlatformPathSQL+" LIKE ?",
		"claude", "%/.claude/projects/%"); err != nil {
		return err
	}
	if cfgWhere != "" {
		if _, err := colSchExec(db, "UPDATE session_log SET platform = 'claude' WHERE platform IS NULL AND ("+cfgWhere+")",
			cfgArgs...); err != nil {
			return err
		}
	}
	return db.commit()
}

// colMigrateDailyStats is trends.py:987-999.
func colMigrateDailyStats(db *pyDB) error {
	cols, err := colTableColumns(db, "daily_stats")
	if err != nil {
		return err
	}
	for _, c := range [][2]string{{"session_count", "INTEGER"}, {"total_input", "INTEGER"},
		{"total_output", "INTEGER"}, {"total_duration", "REAL"}, {"avg_cache_hit", "REAL"},
		{"avg_quality_score", "REAL"}, {"worst_grade", "TEXT"}} {
		if !cols[c[0]] {
			if _, err := db.exec("ALTER TABLE daily_stats ADD COLUMN " + c[0] + " " + c[1]); err != nil {
				return err
			}
		}
	}
	return db.commit()
}

// colMigrateSavingsEvents is trends.py:1003-1031.
func colMigrateSavingsEvents(db *pyDB) error {
	cols, err := colTableColumns(db, "savings_events")
	if err != nil {
		return err
	}
	for _, c := range [][2]string{{"model", "TEXT"}, {"session_uuid", "TEXT"},
		{"unjoinable", "INTEGER DEFAULT 0"}, {"pause_key", "TEXT"}} {
		if !cols[c[0]] {
			if _, err := db.exec("ALTER TABLE savings_events ADD COLUMN " + c[0] + " " + c[1]); err != nil {
				return err
			}
		}
	}
	for _, s := range []string{
		"CREATE INDEX IF NOT EXISTS idx_savings_events_uuid ON savings_events (session_uuid)",
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_savings_events_pause_key ON savings_events (pause_key) WHERE pause_key IS NOT NULL",
	} {
		if _, err := db.exec(s); err != nil {
			return err
		}
	}
	return db.commit()
}

// colBackfillSavingsUUID is trends.py:1035-1069.
func colBackfillSavingsUUID(db *pyDB) error {
	rows, err := db.query("SELECT id, session_id FROM savings_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		var uuidUpdates, unjoinable [][]any
		for _, r := range rows {
			sid, ok := r[1].(string)
			if !ok {
				colFail("schema_savings_session_id_not_text")
			}
			if c := ptExtractSessionUUID(sid); c != "" {
				uuidUpdates = append(uuidUpdates, []any{c, r[0]})
				continue
			}
			switch sid {
			case "unknown", "test-123", "perf_test", "regtest", "demo":
				continue
			}
			if sid != "" && pyStrLen(sid) <= 20 && !strings.Contains(sid, "-") {
				unjoinable = append(unjoinable, []any{r[0]})
			}
		}
		if len(uuidUpdates) > 0 {
			if _, err := colExecMany(db, "UPDATE savings_events SET session_uuid = ? WHERE id = ?", uuidUpdates); err != nil {
				return err
			}
		}
		if len(unjoinable) > 0 {
			if _, err := colExecMany(db, "UPDATE savings_events SET unjoinable = 1 WHERE id = ?", unjoinable); err != nil {
				return err
			}
		}
	}
	return db.commit()
}

// colMigrateCompressionEvents is trends.py:1097-1130.
func colMigrateCompressionEvents(db *pyDB) error {
	cols, err := colTableColumns(db, "compression_events")
	if err != nil {
		return err
	}
	for _, c := range []string{"session_uuid", "model", "tier"} {
		if !cols[c] {
			if _, err := db.exec("ALTER TABLE compression_events ADD COLUMN " + c + " TEXT"); err != nil {
				return err
			}
		}
	}
	for _, s := range []string{
		"CREATE INDEX IF NOT EXISTS idx_compression_events_uuid ON compression_events (session_uuid)",
		"CREATE INDEX IF NOT EXISTS idx_compression_events_feature_tier ON compression_events (feature, tier)",
		"CREATE INDEX IF NOT EXISTS idx_compression_events_session_feature_ts ON compression_events (session_id, feature, timestamp)",
		"CREATE INDEX IF NOT EXISTS idx_savings_events_session_type_ts ON savings_events (session_id, event_type, timestamp)",
	} {
		if _, err := db.exec(s); err != nil {
			return err
		}
	}
	return db.commit()
}

// colBackfillCompressionUUID is trends.py:1132-1155.
func colBackfillCompressionUUID(db *pyDB) error {
	rows, err := db.query("SELECT id, session_id FROM compression_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		var updates [][]any
		for _, r := range rows {
			sid, ok := r[1].(string)
			if !ok {
				colFail("schema_compression_session_id_not_text")
			}
			if c := ptExtractSessionUUID(sid); c != "" {
				updates = append(updates, []any{c, r[0]})
			}
		}
		if len(updates) > 0 {
			if _, err := colExecMany(db, "UPDATE compression_events SET session_uuid = ? WHERE id = ?", updates); err != nil {
				return err
			}
		}
	}
	return db.commit()
}
