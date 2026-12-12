package store

// trends_schema.go: the one definition of the trends.db tables that hooks
// write directly. collect's schema script (ColSchemaSQL), its migrations, the
// hook writers and the spool drain (trends_spool.go) all take the DDL and the
// late-added columns from here, so a hook can never create a table collect
// does not expect.
//
// Hooks keep CREATE ... IF NOT EXISTS semantics and stay fail-open: a table
// is created on first use, and a column added after the table first shipped
// is added when it is missing (once per database, usually by collect first).

import (
	"errors"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// trendsSavingsEventsSQL is the savings_events table as measure._SCHEMA made it.
const trendsSavingsEventsSQL = `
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
`

// trendsCompressionEventsSQL is the compression_events table as measure._SCHEMA made it.
const trendsCompressionEventsSQL = `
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
`

// TrendsNudgeEventsSQL is nudge_followthrough's table (one statement: the
// dashboard runs it with exec inside its own transaction).
const TrendsNudgeEventsSQL = `CREATE TABLE IF NOT EXISTS nudge_events (id INTEGER PRIMARY KEY, session_uuid TEXT NOT NULL, kind TEXT NOT NULL, ` +
	`ts TEXT NOT NULL, context_tokens INTEGER, model TEXT, transcript_path TEXT, status TEXT NOT NULL DEFAULT "pending", ` +
	`action_ts TEXT, savings_event_id INTEGER)`

// trendsBashCoverageSQL is coverage_funnel's table and index.
const trendsBashCoverageSQL = `
CREATE TABLE IF NOT EXISTS bash_coverage (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    session_uuid TEXT,
    gate TEXT NOT NULL,
    reason TEXT,
    pattern TEXT,
    tokens INTEGER DEFAULT 0,
    removed_tokens INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bash_coverage_ts ON bash_coverage(timestamp);
`

// trendsSetupBudgetSQL is setup_budget_monitor._SCHEMA, byte for byte
// (sqlite_master keeps the statement text).
const trendsSetupBudgetSQL = "CREATE TABLE IF NOT EXISTS setup_budget_observations (\n" +
	" event_id TEXT PRIMARY KEY, session_id TEXT NOT NULL, project TEXT NOT NULL,\n" +
	" transcript_path TEXT NOT NULL, budget INTEGER, observed_at TEXT NOT NULL\n" +
	")"

// TrendsCodemapSchemaSQL is codemap_ledger._SCHEMA, byte for byte
// (sqlite_master keeps its text): the code-map ledger tables. The Read hook
// writes codemap_reads and codemap_events rows; the codemap commands use it
// too (codemap.PrrCodemapSchema).
const TrendsCodemapSchemaSQL = `
CREATE TABLE IF NOT EXISTS codemap_failures (
    id INTEGER PRIMARY KEY, ts_epoch REAL NOT NULL, stage TEXT, code TEXT
);
CREATE TABLE IF NOT EXISTS codemap_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp TEXT NOT NULL,
    ts_epoch REAL NOT NULL,
    session_id TEXT,
    kind TEXT NOT NULL,
    command TEXT,
    root_hash TEXT,
    answer_tokens INTEGER DEFAULT 0,
    covered TEXT,
    status TEXT,
    reads_after INTEGER DEFAULT 0,
    avoided_tokens INTEGER DEFAULT 0,
    resolved_ts REAL
);
CREATE TABLE IF NOT EXISTS codemap_reads (
    event_id INTEGER, path TEXT, ts_epoch REAL
);
CREATE INDEX IF NOT EXISTS codemap_events_status ON codemap_events(status, ts_epoch);
`

// trendsTable is one hook-written table: its DDL and the columns added after
// it first shipped (name, declared type), in the order they were added.
type trendsTable struct {
	create string
	late   [][2]string
}

// TrendsTables lists every table a hook writes and the spool may replay.
var TrendsTables = map[string]trendsTable{
	"savings_events": {trendsSavingsEventsSQL, [][2]string{{"model", "TEXT"}, {"session_uuid", "TEXT"},
		{"unjoinable", "INTEGER DEFAULT 0"}, {"pause_key", "TEXT"}, {"origin", "TEXT"}}},
	"compression_events": {trendsCompressionEventsSQL, [][2]string{{"session_uuid", "TEXT"}, {"model", "TEXT"},
		{"tier", "TEXT"}, {"origin", "TEXT"}}},
	"nudge_events":              {TrendsNudgeEventsSQL, nil},
	"bash_coverage":             {trendsBashCoverageSQL, nil},
	"setup_budget_observations": {trendsSetupBudgetSQL, nil},
	// The code-map ledger: one script creates all its tables. codemap_failures'
	// late stage and code columns are the commands' concern (codemap.cmLedger).
	"codemap_events": {TrendsCodemapSchemaSQL, nil},
	"codemap_reads":  {TrendsCodemapSchemaSQL + trendsCodemapReadsIndexSQL, nil},
}

// trendsCodemapReadsIndexSQL serves the NOT EXISTS that makes a codemap_reads
// row idempotent (trendsSpoolV3Tables) and resolve_pending's lookup by
// event_id. Ours, not codemap_ledger's: older binaries ignore it.
const trendsCodemapReadsIndexSQL = "CREATE INDEX IF NOT EXISTS codemap_reads_event ON codemap_reads(event_id, path);\n"

// trendsSpoolV3Tables are tables a drain of 6.1.0 or older does not know: their
// queued rows carry the .pending3 name it skips (it would remove them as
// foreign). A row of one is idempotent: it is written only when no row has
// all its values (TrendsRow.uniqueCols), so a replay after a lost receipt
// writes nothing and runs no Then. Two real rows never share every value: each
// carries its own float ts_epoch.
var trendsSpoolV3Tables = map[string]bool{"codemap_events": true, "codemap_reads": true}

var errTrendsUnknownTable = errors.New("trends: not a hook-written table")

// TrendsEnsureTable creates table when missing and adds its late columns that
// are missing. cols is the table's columns afterwards, nil for a table with
// no late columns (nothing was read). An ALTER that fails stops there: cols
// then holds what the table has and err says why (a locked database, say), so
// a fail-open caller can still write the columns that exist.
func TrendsEnsureTable(db *platform.SQLDB, table string) (cols map[string]bool, err error) {
	t, ok := TrendsTables[table]
	if !ok {
		return nil, errTrendsUnknownTable
	}
	if err := db.Script(t.create); err != nil {
		return nil, err
	}
	if len(t.late) == 0 {
		return nil, nil
	}
	cols, err = ColTableColumns(db, table)
	if err != nil {
		return nil, err
	}
	return cols, trendsAddLateColumns(db, table, t.late, cols)
}

// trendsAddLateColumns adds each missing column of late to table, recording it
// in cols.
func trendsAddLateColumns(db *platform.SQLDB, table string, late [][2]string, cols map[string]bool) error {
	for _, c := range late {
		if cols[c[0]] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + c[0] + " " + c[1]); err != nil {
			return err
		}
		cols[c[0]] = true
	}
	return nil
}
