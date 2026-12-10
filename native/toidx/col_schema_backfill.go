package main

// col_schema_backfill.go: the one-time, cursor-batched backfills of
// _init_trends_db.
//
//   - trends._backfill_is_sidechain (trends.py:52, batch_limit 500 via
//     measure's binding) with trends._classify_jsonl_is_sidechain (trends.py:6,
//     max_lines 200), sessions._sidechain_path_reason (sessions.py:392) and
//     sessions._osrc_prompt_text (sessions.py:401).
//   - trends._backfill_reported_token_usage (trends.py:141, batch_limit 500):
//     it parses each transcript with _parse_session_jsonl, P2's colParseSession,
//     reached through colSchemaParseSession (wired by the lead).

import (
	"bufio"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const colSchBackfillBatch = 500

// colSchemaParseSession is sessions._parse_session_jsonl (P2's colParseSession);
// nil is Python's falsy result.
var colSchemaParseSession = func(e *colEnv, path string) jsonObj {
	colFail("schema_reported_backfill_parse_unwired")
	return nil
}

func colSchMetaTable(db *sqlDB) error {
	_, err := db.exec("CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)")
	return err
}

// colSchCursor reads the int cursor of a batched backfill (0 when absent).
func colSchCursor(db *sqlDB, key string) (int64, error) {
	row, err := db.queryRow("SELECT value FROM token_optimizer_meta WHERE key = '" + key + "'")
	if err != nil || row == nil {
		return 0, err
	}
	n, ok := sqlColInt(row[0])
	if !ok {
		colFail("schema_backfill_cursor_not_int") // int(value) raises ValueError, uncaught in Python
	}
	return n, nil
}

// colSchFinishBackfill writes the done marker and drops the cursor.
func colSchFinishBackfill(db *sqlDB, done, cursor string) error {
	if _, err := db.exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES ('" + done + "', datetime('now'))"); err != nil {
		return err
	}
	_, err := db.exec("DELETE FROM token_optimizer_meta WHERE key = '" + cursor + "'")
	return err
}

// colBackfillIsSidechain is _backfill_is_sidechain(conn, batch_limit=500):
// (rows updated, transcripts missing).
func colBackfillIsSidechain(db *sqlDB) (changed, missing int, err error) {
	if err := colSchMetaTable(db); err != nil {
		return 0, 0, err
	}
	if row, err := db.queryRow("SELECT 1 FROM token_optimizer_meta WHERE key = 'sidechain_classifier_v2_done'"); err != nil || row != nil {
		return 0, 0, err
	}
	cols, err := colTableColumns(db, "session_log")
	if err != nil {
		return 0, 0, err
	}
	hasReason := cols["sidechain_reason"]
	cursorID, err := colSchCursor(db, "sidechain_classifier_v2_cursor")
	if err != nil {
		return 0, 0, err
	}
	rows, err := db.query("SELECT id, jsonl_path FROM session_log WHERE jsonl_path IS NOT NULL AND id > ? ORDER BY id LIMIT ?",
		cursorID, int64(colSchBackfillBatch))
	if err != nil {
		return 0, 0, err
	}
	if len(rows) == 0 {
		if err := colSchFinishBackfill(db, "sidechain_classifier_v2_done", "sidechain_classifier_v2_cursor"); err != nil {
			return 0, 0, err
		}
		return 0, 0, db.commit()
	}
	updates := [][]any{}
	lastID := any(cursorID)
	for _, r := range rows {
		path, ok := r[1].(string)
		if !ok {
			colFail("schema_sidechain_path_not_text")
		}
		verdict, reason := colClassifyJSONLIsSidechain(path, 200)
		lastID = r[0]
		if verdict == nil {
			missing++
			continue
		}
		v := int64(0)
		if *verdict {
			v = 1
		}
		var rv any
		if reason != "" {
			rv = reason
		}
		if hasReason {
			updates = append(updates, []any{v, rv, r[0]})
		} else {
			updates = append(updates, []any{v, r[0]})
		}
	}
	if len(updates) > 0 {
		sql := "UPDATE session_log SET is_sidechain = ? WHERE id = ?"
		if hasReason {
			sql = "UPDATE session_log SET is_sidechain = ?, sidechain_reason = ? WHERE id = ?"
		}
		if _, err := colExecMany(db, sql, updates); err != nil {
			return 0, 0, err
		}
	}
	if _, err := db.exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES ('sidechain_classifier_v2_cursor', ?)",
		colSchStr(lastID)); err != nil {
		return 0, 0, err
	}
	if len(rows) < colSchBackfillBatch {
		if err := colSchFinishBackfill(db, "sidechain_classifier_v2_done", "sidechain_classifier_v2_cursor"); err != nil {
			return 0, 0, err
		}
	}
	return len(updates), missing, db.commit()
}

// colSchStr is str(v) for an id read from SQLite.
func colSchStr(v any) string {
	switch x := v.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	case float64:
		return pyRepr(x)
	}
	colFail("schema_backfill_cursor_id_type")
	return ""
}

// colSchSidechainPathReason is sessions._sidechain_path_reason: "nested_path" or "".
func colSchSidechainPathReason(path string) string {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "subagents" {
			return "nested_path"
		}
	}
	name := filepath.Base(path)
	if strings.HasPrefix(name, "agent-") && colSchSuffix(name) == ".jsonl" {
		return "nested_path"
	}
	return ""
}

// colSchSuffix is PurePath.suffix of a name.
func colSchSuffix(name string) string {
	i := strings.LastIndex(name, ".")
	if i > 0 && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// colClassifyJSONLIsSidechain is _classify_jsonl_is_sidechain(path, max_lines):
// verdict nil is Python's None (the transcript could not be read).
func colClassifyJSONLIsSidechain(path string, maxLines int) (*bool, string) {
	yes, no := true, false
	if r := colSchSidechainPathReason(path); r != "" {
		return &yes, r
	}
	if strings.ContainsRune(path, 0) {
		return nil, "" // ValueError: embedded null byte
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ""
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return nil, ""
	}
	parsed := 0
	firstUserSeen := false
	var sm surMasker
	result := (*bool)(nil)
	reason := ""
	done := false
	err = colSchEachLine(f, func(line string) bool {
		if parsed >= maxLines {
			return false
		}
		line = stripSpace(line)
		if line == "" {
			return true
		}
		v, perr := sm.loads(line) // only flags and prompt markers are read: stand-ins are exact
		if perr == errPyJSONUnsure {
			if colSchHugeInt(line) {
				result, done = nil, true // int() ValueError: the whole scan returns (None, None)
				return false
			}
			colFail("schema_sidechain_json_unsure")
		}
		if perr != nil {
			return true
		}
		parsed++
		rec, ok := v.(jsonObj)
		if !ok {
			colFail("schema_sidechain_record_not_dict") // AttributeError, uncaught in Python
		}
		if b, ok := ptQGet(rec, "isSidechain", nil).(bool); ok && b {
			result, reason, done = &yes, "isSidechain", true
			return false
		}
		if t, _ := ptQGet(rec, "type", nil).(string); t == "user" && !firstUserSeen {
			prompt := colOsrcPromptText(rec)
			if prompt != "" {
				firstUserSeen = true
			}
			if prompt != "" && (strings.Contains(prompt, "OSRC::PROGRESS") || strings.Contains(prompt, "OSRC::DONE")) {
				result, reason, done = &yes, "osrc_prompt", true
				return false
			}
		}
		return true
	})
	if err != nil {
		return nil, ""
	}
	if done {
		return result, reason
	}
	return &no, ""
}

// colSchHugeInt: the line holds an integer literal of more than 4300 digits
// (json.loads raises ValueError there).
func colSchHugeInt(line string) bool {
	run := 0
	for i := 0; i < len(line); i++ {
		if line[i] >= '0' && line[i] <= '9' {
			run++
			if run > 4300 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// colOsrcPromptText is sessions._osrc_prompt_text(record).
func colOsrcPromptText(rec jsonObj) string {
	if t, _ := ptQGet(rec, "type", nil).(string); t != "user" {
		return ""
	}
	message := ptQGet(rec, "message", nil)
	if !ptQTruthy(message) {
		message = jsonObj{}
	}
	content := message
	if m, ok := message.(jsonObj); ok {
		content = ptQGet(m, "content", nil)
	}
	switch c := content.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, len(c))
		for i, block := range c {
			switch b := block.(type) {
			case jsonObj:
				if t, _ := ptQGet(b, "type", nil).(string); t == "text" {
					txt := ptQGet(b, "text", nil)
					if !ptQTruthy(txt) {
						continue
					}
					s, ok := txt.(string)
					if !ok {
						colFail("schema_osrc_text_not_str") // str.join TypeError, uncaught
					}
					parts[i] = s
				}
			case string:
				parts[i] = b
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// colSchEachLine iterates a text file the way `for line in open(path,
// encoding="utf-8", errors="replace")` does: universal newlines, invalid
// UTF-8 replaced. fn returns false to stop.
func colSchEachLine(r io.Reader, fn func(string) bool) error {
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		chunk, err := br.ReadString('\n')
		if chunk != "" {
			body := strings.TrimSuffix(chunk, "\n")
			nl := len(body) < len(chunk)
			if strings.HasSuffix(body, "\r") && nl {
				body = strings.TrimSuffix(body, "\r")
			}
			pieces := strings.Split(body, "\r")
			for i, p := range pieces {
				if !utf8.ValidString(p) {
					p = strings.ToValidUTF8(p, "�")
				}
				if i < len(pieces)-1 || nl {
					p += "\n"
				}
				if !fn(p) {
					return nil
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// colBackfillReportedTokenUsage is _backfill_reported_token_usage(conn, batch_limit=500).
func colBackfillReportedTokenUsage(e *colEnv, db *sqlDB) (int, error) {
	if err := colSchMetaTable(db); err != nil {
		return 0, err
	}
	if row, err := db.queryRow("SELECT 1 FROM token_optimizer_meta WHERE key = 'reported_token_backfill_done'"); err != nil || row != nil {
		return 0, err
	}
	cursorID, err := colSchCursor(db, "reported_token_backfill_cursor")
	if err != nil {
		return 0, err
	}
	rows, err := db.query("SELECT id, jsonl_path FROM session_log WHERE jsonl_path IS NOT NULL AND id > ? ORDER BY id LIMIT ?",
		cursorID, int64(colSchBackfillBatch))
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		if err := colSchFinishBackfill(db, "reported_token_backfill_done", "reported_token_backfill_cursor"); err != nil {
			return 0, err
		}
		return 0, db.commit()
	}
	updates := [][]any{}
	lastID := any(cursorID)
	for _, r := range rows {
		path, ok := r[1].(string)
		if !ok {
			colFail("schema_reported_path_not_text")
		}
		parsed := colSchemaParseSession(e, path)
		lastID = r[0]
		if len(parsed) == 0 {
			continue
		}
		var usage any = jsonObj{}
		if v, ok := jsonObjGet(parsed, "reported_model_usage"); ok {
			usage = v
		}
		updates = append(updates, []any{
			colSchIntOrZero(ptQGet(parsed, "reported_input_tokens", int64(0))),
			colSchIntOrZero(ptQGet(parsed, "reported_output_tokens", int64(0))),
			jsonDumps(usage, true, false),
			r[0],
		})
	}
	if len(updates) > 0 {
		if _, err := colExecMany(db, "UPDATE session_log SET reported_input_tokens = ?, "+
			"reported_output_tokens = ?, reported_model_usage_json = ? WHERE id = ?", updates); err != nil {
			return 0, err
		}
	}
	if _, err := db.exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES ('reported_token_backfill_cursor', ?)",
		colSchStr(lastID)); err != nil {
		return 0, err
	}
	if len(rows) < colSchBackfillBatch {
		if err := colSchFinishBackfill(db, "reported_token_backfill_done", "reported_token_backfill_cursor"); err != nil {
			return 0, err
		}
	}
	return len(updates), db.commit()
}

// colSchIntOrZero is int(v or 0) for a parsed-session value.
func colSchIntOrZero(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case bool:
		return 1
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > 9e18 {
			colFail("schema_reported_int_overflow")
		}
		return int64(math.Trunc(x))
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil || math.Abs(f) > 9e18 || !strings.ContainsAny(string(x), ".eE") {
			colFail("schema_reported_int_overflow")
		}
		return int64(math.Trunc(f))
	case string:
		if n, ok := pyParseIntStr(x); ok {
			return n
		}
	}
	colFail("schema_reported_int_type")
	return 0
}
