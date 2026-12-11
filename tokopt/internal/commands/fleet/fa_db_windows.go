//go:build windows

package fleet

// fa_db_windows.go: fleet.db (fleet.py _FLEET_SCHEMA, _init_fleet_db,
// _insert_run, _insert_waste, _update_daily_aggregates; shared.init_sqlite_db)
// over the package's sqlite driver (platform.SqlDB keeps CPython's legacy transaction
// behaviour). The CREATE statements are byte-for-byte fleet.py's, so
// sqlite_master holds the same schema text whichever side created the file.
//
// Planning reads fleet.db read-only (faOpenRO); the writes happen after.

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faSchema is _FLEET_SCHEMA.
const faSchema = `
CREATE TABLE IF NOT EXISTS fleet_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    source_path TEXT NOT NULL,
    system TEXT NOT NULL,
    session_id TEXT,
    date TEXT NOT NULL,
    agent_name TEXT,
    project TEXT,
    duration_seconds REAL,
    input_tokens INTEGER,
    output_tokens INTEGER,
    cache_read_tokens INTEGER,
    cache_write_tokens INTEGER,
    cost_usd REAL,
    model TEXT,
    context_window_size INTEGER,
    run_type TEXT,
    outcome TEXT,
    message_count INTEGER,
    error_message TEXT,
    exit_code INTEGER,
    collected_at TEXT,
    token_source TEXT,
    UNIQUE(system, source_path, session_id)
);

CREATE TABLE IF NOT EXISTS fleet_waste (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    system TEXT NOT NULL,
    agent_name TEXT,
    waste_type TEXT NOT NULL,
    tier INTEGER NOT NULL,
    severity TEXT,
    confidence REAL,
    description TEXT,
    monthly_waste_usd REAL,
    monthly_waste_tokens INTEGER,
    recommendation TEXT,
    fix_snippet TEXT,
    evidence_json TEXT,
    detected_at TEXT
);

CREATE TABLE IF NOT EXISTS fleet_daily (
    date TEXT,
    system TEXT,
    run_count INTEGER,
    total_input INTEGER,
    total_output INTEGER,
    total_cost REAL,
    empty_heartbeat_count INTEGER,
    PRIMARY KEY (date, system)
);

CREATE TABLE IF NOT EXISTS fleet_meta (
    key TEXT PRIMARY KEY,
    value TEXT
);
`

// faSchemaVersion is SCHEMA_VERSION.
const faSchemaVersion = "1"

// faDBTimeout is sqlite3.connect's default timeout.
const faDBTimeout = 5 * time.Second

// faRO is a read-only look at fleet.db for planning. db is nil when the file
// does not exist; tables lists what is there (Python's init would create the
// rest empty).
type faRO struct {
	db     *platform.SqlDB
	tables map[string]bool
}

// faOpenRO opens fleet.db read-only when it exists. A path Python's
// sqlite3.connect / executescript would fail on hands off.
func (e *faEnv) faOpenRO() *faRO {
	ro := &faRO{tables: map[string]bool{}}
	if !settings.SsStructExists(e.dbPath) {
		return ro
	}
	db, ok := platform.SqlConnectRO(e.dbPath, faDBTimeout)
	if !ok {
		pyx.PtQFail("fleet.db this port cannot open read-only")
	}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		db.Close()
		pyx.PtQFail("fleet.db that is not a readable SQLite database")
	}
	for _, r := range rows {
		if s, ok := r[0].(string); ok {
			ro.tables[s] = true
		}
	}
	ro.db = db
	return ro
}

func (ro *faRO) close() {
	if ro != nil && ro.db != nil {
		ro.db.Close()
	}
}

// query runs a planning query on a table that exists; a missing table is the
// empty result Python reads after its init created it.
func (ro *faRO) query(table, sql string, args ...any) [][]any {
	if ro.db == nil || !ro.tables[table] {
		return nil
	}
	rows, err := ro.db.Query(sql, args...)
	if err != nil {
		pyx.PtQFail("fleet.db planning query failed: " + err.Error())
	}
	return rows
}

// collected is the read-only _is_run_collected connection.
func (ro *faRO) collected() faCollectedDB {
	if ro.db == nil || !ro.tables["fleet_runs"] {
		return faCollectedDB{}
	}
	return faCollectedDB{db: ro.db}
}

// faInitDB is _init_fleet_db() (init_sqlite_db with WAL, busy_timeout, the
// schema, schema_version, the token_source migration).
func (e *faEnv) faInitDB() (*platform.SqlDB, error) {
	if err := os.MkdirAll(e.dbDir, 0o777); err != nil {
		return nil, err
	}
	db, err := platform.SqlConnect(e.dbPath, faDBTimeout, false)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*platform.SqlDB, error) {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		return fail(err)
	}
	if err := db.Script(faSchema); err != nil {
		return fail(err)
	}
	row, err := db.QueryRow("SELECT value FROM fleet_meta WHERE key = 'schema_version'")
	if err != nil {
		return fail(err)
	}
	if row == nil {
		if _, err := db.Exec("INSERT INTO fleet_meta (key, value) VALUES (?, ?)", "schema_version", faSchemaVersion); err != nil {
			return fail(err)
		}
		if err := db.Commit(); err != nil {
			return fail(err)
		}
	}
	cols, err := db.Query("PRAGMA table_info(fleet_runs)")
	if err != nil {
		return fail(err)
	}
	has := false
	for _, c := range cols {
		if s, ok := c[1].(string); ok && s == "token_source" {
			has = true
		}
	}
	if !has {
		if _, err := db.Exec("ALTER TABLE fleet_runs ADD COLUMN token_source TEXT"); err != nil {
			return fail(err)
		}
		if err := db.Commit(); err != nil {
			return fail(err)
		}
	}
	return db, nil
}

// faIsCollected is _is_run_collected on the write connection.
func faIsCollected(db *platform.SqlDB, system, source, sid string) (bool, error) {
	row, err := db.QueryRow("SELECT 1 FROM fleet_runs WHERE system = ? AND source_path = ? AND session_id = ?",
		system, source, sid)
	return row != nil, err
}

// faInsertRun is _insert_run(conn, run).
func faInsertRun(db *platform.SqlDB, r *faRun) error {
	_, err := db.Exec(`INSERT OR IGNORE INTO fleet_runs
        (source_path, system, session_id, date, agent_name, project,
         duration_seconds, input_tokens, output_tokens, cache_read_tokens,
         cache_write_tokens, cost_usd, model, context_window_size,
         run_type, outcome, message_count, error_message, exit_code, collected_at,
         token_source)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.sourcePath, r.system, r.sessionID, r.date, r.agentName, r.project,
		r.duration, r.tokens.in, r.tokens.out, r.tokens.cr,
		r.tokens.cw, r.cost.Value(), r.model, r.ctxWin,
		r.runType, r.outcome, r.msgCount, nil, nil, faUTCISO(time.Now()),
		nil) // token_source "" -> None
	return err
}

// faInsertWaste is _insert_waste(conn, finding).
func faInsertWaste(db *platform.SqlDB, f *faFinding) error {
	var evidence any
	if len(f.evidence) > 0 {
		evidence = pyx.JsonDumps(f.evidence, true, false)
	}
	_, err := db.Exec(`INSERT INTO fleet_waste
        (system, agent_name, waste_type, tier, severity, confidence,
         description, monthly_waste_usd, monthly_waste_tokens,
         recommendation, fix_snippet, evidence_json, detected_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.system, f.agentName, f.wasteType, f.tier, f.severity, f.confidence,
		f.description, f.usd.Value(), f.tokens,
		f.recommendation, f.fix, evidence, faUTCISO(time.Now()))
	return err
}

// faUpdateDaily is _update_daily_aggregates(conn).
func faUpdateDaily(db *platform.SqlDB) error {
	if _, err := db.Exec("DELETE FROM fleet_daily"); err != nil {
		return err
	}
	if _, err := db.Exec(`
        INSERT INTO fleet_daily (date, system, run_count, total_input, total_output, total_cost, empty_heartbeat_count)
        SELECT
            date, system,
            COUNT(*) as run_count,
            SUM(input_tokens) as total_input,
            SUM(output_tokens) as total_output,
            SUM(cost_usd) as total_cost,
            SUM(CASE WHEN run_type = 'heartbeat' AND outcome = 'empty' THEN 1 ELSE 0 END) as empty_heartbeat_count
        FROM fleet_runs
        GROUP BY date, system
    `); err != nil {
		return err
	}
	return db.Commit()
}

// faInitOnly is _init_fleet_db() followed by conn.close() for the commands
// that only read after it (report, dashboard).
func (e *faEnv) faInitOnly() error {
	db, err := e.faInitDB()
	if err != nil {
		return err
	}
	db.Close()
	return nil
}
