package codemap

// PrrCodemapSchema is codemap_ledger._SCHEMA, byte for byte (sqlite_master keeps its text).
const PrrCodemapSchema = `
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
