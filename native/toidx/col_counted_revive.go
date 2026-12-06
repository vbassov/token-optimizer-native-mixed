package main

// col_counted_revive.go (P5a): first_read_revive.reconcile(conn,
// snapshot_dir) (first_read_revive.py:71-137), run before each counted pass.
// Native for the steady states: no pending file, or every pending row
// already confirmed, unmatched or ambiguous. A row that would need its
// transcript inspected (first_read_outcomes.inspect over
// setup_attachment_counter.read_transcript) hands off.

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

func colCtdReconcile(e *colEnv, db *pyDB) {
	path := filepath.Join(e.SnapDir, "diagnostics", "first_read_pending.jsonl")
	if !colIsFile(path) {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return // OSError / UnicodeDecodeError: `except Exception` -> 0
	}
	var pending []pyObj
	for _, line := range strings.SplitAfter(colUniversalNewlines(string(raw)), "\n") {
		if line == "" {
			continue
		}
		v, err := pyJSONLoads(line)
		if errors.Is(err, errPyJSONUnsure) {
			colFail("counted_first_read_pending_json")
		}
		if o, ok := v.(pyObj); ok && err == nil {
			pending = append(pending, o)
		}
	}
	if _, err := db.exec("CREATE TABLE IF NOT EXISTS first_read_confirmations (exposure_id TEXT PRIMARY KEY, event_id INTEGER NOT NULL)"); err != nil {
		return
	}
	if _, err := db.exec("CREATE TABLE IF NOT EXISTS first_read_confirmation_scopes (event_id INTEGER PRIMARY KEY, tool_id_hash TEXT NOT NULL)"); err != nil {
		return
	}
	doneRows, err := db.query("SELECT exposure_id FROM first_read_confirmations")
	if err != nil {
		return
	}
	done := map[string]bool{}
	for _, r := range doneRows {
		if s, ok := r[0].(string); ok {
			done[s] = true
		}
	}
	sessRows, err := db.query("SELECT DISTINCT session_uuid,jsonl_path FROM session_log WHERE session_uuid IS NOT NULL AND jsonl_path IS NOT NULL")
	if err != nil {
		return
	}
	sessions := map[string]int{}
	for _, r := range sessRows {
		var s string
		switch x := r[0].(type) {
		case string:
			s = x
		case int64:
			s = strconv.FormatInt(x, 10)
		default:
			colFail("counted_first_read_uuid_type")
		}
		sessions[colCtdSHA(s)]++
	}
	for _, row := range pending {
		ident := colCtdGet(row, "exposure_id")
		k := colOr(colCtdGet(row, "parent_session_id"), colCtdGet(row, "session_id"))
		matches := 0
		switch x := k.(type) {
		case string:
			matches = sessions[x]
		case pyObj, []any:
			return // unhashable key: TypeError -> 0
		}
		if !colTruthy(ident) {
			continue
		}
		id, isStr := ident.(string)
		if !isStr {
			colFail("counted_first_read_ident_type")
		}
		if done[id] || matches != 1 {
			continue
		}
		colFail("counted_first_read_reconcile") // needs first_read_outcomes.inspect on the transcript
	}
}
