package main

// prr_codemap.go: _codemap("note_read", file_path) (read_cache.py 1463), i.e.
// codemap_reread.note_read -> codemap_ledger.note_read. A code-map lookup that
// answered a question writes <snap>/codemap/pending.json (the files it covered
// and a follow-up window); a Read of a covered file inside the window means the
// lookup did not replace that read, and is recorded in trends.db:
//
//	INSERT INTO codemap_reads VALUES (event_id, path, now)
//	UPDATE codemap_events SET reads_after = reads_after + 1 WHERE id = event_id
//
// A pending file whose window closed is deleted by the next Read of anything.
// Everything is best-effort: any error is swallowed (codemap_reread.note_read
// wraps the call in try/except Exception).

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrCodemapSchema is codemap_ledger._SCHEMA, byte for byte (sqlite_master keeps its text).
const prrCodemapSchema = `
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

// prrCodemapNote is a decided note_read.
type prrCodemapNote struct {
	pending string  // <snap>/codemap/pending.json
	expired bool    // the window closed: the file is deleted
	ids     []int64 // lookups that covered this file
	path    string
}

// prrPlanCodemap plans note_read for a file; (nil, true) when it does nothing.
// ok=false hands the read off (a pending file this port cannot read as Python does).
func prrPlanCodemap(snap, filePath string) (*prrCodemapNote, bool) {
	pending := filepath.Join(snap, "codemap", "pending.json")
	st, err := os.Stat(pending)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, true // the fast path: no lookup is pending
		}
		return nil, true // read_text raises OSError, which _read_pending turns into {}
	}
	if st.IsDir() {
		return nil, true // PermissionError: {}
	}
	if st.Size() > 16<<20 {
		return nil, false
	}
	raw, err := os.ReadFile(pending)
	if err != nil {
		return nil, true // OSError: {}
	}
	if !bytesValidUTF8(raw) {
		return nil, true // UnicodeDecodeError is a ValueError: {}
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, false // a BOM: json.loads refuses it, not followed here
	}
	v, jerr := pyx.JsonLoads(string(raw))
	if jerr == pyx.ErrPyJSONUnsure {
		return nil, false
	}
	data, isObj := v.(pyx.JsonObj)
	if jerr != nil || !isObj || len(data) == 0 {
		return nil, true // {} (a non-object counts as {} too)
	}
	// paths = data.get("paths") or {}; .get on anything but a dict raises: swallowed
	pv, _ := pyx.JsonObjGet(data, "paths")
	var paths pyx.JsonObj
	if pyx.TruthyAny(pv) {
		po, isMap := pv.(pyx.JsonObj)
		if !isMap {
			return nil, true
		}
		paths = po
	}
	var ids any
	for _, kv := range paths { // dict: the last duplicate key wins
		if kv.K == filePath {
			ids = kv.V
		}
	}
	// float(data.get("until") or 0) < now
	uv, _ := pyx.JsonObjGet(data, "until")
	until := 0.0
	if pyx.TruthyAny(uv) {
		switch x := uv.(type) {
		case bool:
			until = 1
		case json.Number:
			f, perr := strconv.ParseFloat(string(x), 64)
			if perr != nil {
				if pyx.NumberIsInt(x) {
					return nil, true // float(huge int): OverflowError, swallowed
				}
				f = math.Inf(1)
				if len(x) > 0 && x[0] == '-' {
					f = math.Inf(-1)
				}
			}
			until = f
		case string:
			return nil, false // float(str)
		default:
			return nil, true // TypeError, swallowed
		}
	}
	if until < platform.PtNow() {
		return &prrCodemapNote{pending: pending, expired: true}, true
	}
	if !pyx.TruthyAny(ids) {
		return nil, true
	}
	list, isList := ids.([]any)
	if !isList {
		return nil, false // iterating a str / dict: not followed
	}
	n := &prrCodemapNote{path: filePath}
	for _, x := range list {
		num, isNum := x.(json.Number)
		if !isNum || !pyx.NumberIsInt(num) {
			return nil, false // int(eid) of a non-int
		}
		id, perr := strconv.ParseInt(pyx.IntRepr(num), 10, 64)
		if perr != nil {
			return nil, false
		}
		n.ids = append(n.ids, id)
	}
	return n, true
}

// run performs the note; every failure is swallowed.
func prrCodemapNoteRun(n *prrCodemapNote, snap string) {
	if n == nil {
		return
	}
	if n.expired {
		_ = os.Remove(n.pending)
		return
	}
	if err := store.MkdirLeafMode(snap, 0o777); err != nil {
		return
	}
	db, err := platform.SqlConnect(filepath.Join(snap, "trends.db"), 3*time.Second, false)
	if err != nil {
		return
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA busy_timeout=3000"); err != nil {
		return
	}
	if err := db.Script(prrCodemapSchema); err != nil {
		return
	}
	rows, err := db.Query("PRAGMA table_info(codemap_failures)")
	if err != nil {
		return
	}
	cols := map[string]bool{}
	for _, r := range rows {
		if name, ok := r[1].(string); ok {
			cols[name] = true
		}
	}
	for _, c := range []string{"stage", "code"} {
		if !cols[c] {
			if _, err := db.Exec("ALTER TABLE codemap_failures ADD COLUMN " + c + " TEXT"); err != nil {
				return
			}
		}
	}
	now := platform.PtNow()
	for _, id := range n.ids {
		if _, err := db.Exec("INSERT INTO codemap_reads VALUES (?,?,?)", id, n.path, now); err != nil {
			_ = db.Rollback()
			return
		}
		if _, err := db.Exec("UPDATE codemap_events SET reads_after=reads_after+1 WHERE id=?", id); err != nil {
			_ = db.Rollback()
			return
		}
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
	}
}
