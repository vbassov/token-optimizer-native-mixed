package collect

// col_tail_backfill.go (P5b): transcript_backfill.collect_pass(conn, m, drain,
// budgets, quiet) (transcript_backfill.py:393-419) with run (319-390),
// scan_transcript (82-145), unmatched_markers (188-224), build_rows (227-259),
// write_rows (270-288), _cursor (291-301), candidate_sessions (307-316),
// local_event_sessions (176-185), ensure_schema (164-173), and
// upgrade_drain_control.transcript_progress / commit_transcript /
// commit_drain_session (upgrade_drain_control.py:129-152).
// The three evidence collectors it runs after are in col_tail_evidence.go.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colTBStats is collect_pass's stats dict (insertion order kept).
type colTBStats = pyx.JsonObj

const (
	ColTBOrigin       = "transcript_backfill"
	ColTBMetaCursor   = "transcript_backfill_cursor_mixed_v2"
	colTBBashFeature  = "bash_compress_pipeline"
	colTBLineBytes    = 16 * 1024 * 1024 // transcript_stream.LINE_BYTES
	colTBCEInsert     = "INSERT OR IGNORE INTO compression_events (timestamp, session_id, feature, original_tokens, compressed_tokens, compression_ratio, quality_preserved, verified, detail, session_uuid, model, tier, origin, backfill_key) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)"
	colTBSEInsert     = "INSERT OR IGNORE INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, detail, model, session_uuid, unjoinable, origin, backfill_key) VALUES (?,?,?,?,?,?,?,?,?,?,?)"
	colTBPyWS         = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
	colTBPyWordClass  = `\p{L}\p{N}_`
	colTBPointerChars = `\p{Nd}{1,3}(?:,\p{Nd}{3})*|\p{Nd}+`
)

// POINTER_RX with Python's Unicode \d, \w, \s, \b spelled out for RE2
// (`[^\n]*\bexpand` after a newline is "empty, or ending in a non-word char").
var colTBPointerRX = pyx.LazyRe(`\[Full result archived \((?P<chars>` + colTBPointerChars + `) chars` +
	`(?: \((?P<kind>[a-z]+)\))?(?P<truncated>, truncated to 5MB)?\)` +
	`(?:\.\]| — saved to disk, not lost\.\n(?:[^\n]*\n){0,3}?(?:[^\n]*[^` + colTBPyWordClass + `\n])?expand [` +
	colTBPyWordClass + `\-]+(?:\]|\n\]))[` + colTBPyWS + `]*\z`)

var colTBUnsized = []struct {
	name string
	rx   func() *regexp.Regexp
}{
	{"lines_omitted", pyx.LazyRe(`(?m)^\.\.\. \p{Nd}+ lines omitted(?: \(kept \p{Nd}+ error/warning lines\))? \.\.\.$`)},
	{"crossturn_identical", pyx.LazyRe("\\A\\[Token Optimizer: identical to your previous `")},
	{"crossturn_delta", pyx.LazyRe("\\A\\[Token Optimizer: same as your previous `")},
	{"search_results", pyx.LazyRe(`\A\[Search results: \p{Nd}+ matches across \p{Nd}+ files\. `)},
}

var (
	colTBHookAttachments = []string{"hook_system_message", "hook_additional_context", "hook_success",
		"hook_non_blocking_error", "hook_cancelled"}
	colTBHookTraces = []string{"[Token Optimizer]", "bash_compress_hook budget exceeded"}
)

// ---- Python exceptions inside the fail-open blocks ----------------------------------

// ColTBExc is an exception that one of collect_pass's `except Exception`
// blocks turns into stats[...] = type(exc).__name__.
type ColTBExc struct{ name string }

func colTBRaise(name string) { panic(ColTBExc{name}) }

// colTBTry runs f as `try: f() except Exception as exc: name = type(exc).__name__`.
func colTBTry(f func()) string {
	exc, _ := platform.CatchWhere(f, func(p any) bool {
		switch p.(type) {
		case ColTBExc, store.ColDBError, dbcore.ColCtdAbort:
			return true
		}
		return false
	})
	switch x := exc.(type) {
	case ColTBExc:
		return x.name
	case store.ColDBError:
		if pe := store.ColDBErr(x.Err); pe != nil {
			return pe.Class
		}
		return "OperationalError"
	case dbcore.ColCtdAbort:
		return "Error"
	}
	return ""
}

func colTBCheck(err error) {
	if err == nil {
		return
	}
	if pe := store.ColDBErr(err); pe != nil {
		colTBRaise(pe.Class)
	}
	colTBRaise("OSError")
}

func colTBExec(db *platform.SqlDB, sql string, args ...any) int64 {
	n, err := db.Exec(sql, args...)
	colTBCheck(err)
	return n
}

func ColTBQuery(db *platform.SqlDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
	colTBCheck(err)
	return rows
}

func colTBCommit(db *platform.SqlDB) { colTBCheck(db.Commit()) }

// colTBYield commits what an evidence pass wrote so far before it reads the
// next transcript, so the trends.db write lock is never held across a read
// (audit D1: up to a second per pass). Each session's or file's rows stand on
// their own (INSERT OR IGNORE / REPLACE, re-derived when missing), as the
// upgrade drain's per-session commits already relied on.
func colTBYield(db *platform.SqlDB) {
	if db.InTransaction() {
		colTBCommit(db)
	}
}

func ColTBColumns(db *platform.SqlDB, table string) map[string]bool {
	cols := map[string]bool{}
	for _, r := range ColTBQuery(db, "PRAGMA table_info("+table+")") {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	return cols
}

// colTBCommitDrainSession is upgrade_drain_control.commit_drain_session(conn).
func colTBCommitDrainSession(e *store.ColEnv, db *platform.SqlDB) {
	if v, _ := e.LookupEnv("TOKEN_OPTIMIZER_UPGRADE_DRAIN"); pyx.StripSpace(v) == "1" {
		colTBCommit(db)
	}
}

// ---- collect_pass ---------------------------------------------------------------------

// colTranscriptCollectPass is transcript_backfill.collect_pass(conn, m, drain,
// budgets, quiet). Python's `except` blocks are reproduced; only a hand-off
// or a Go bug escapes.
func colTranscriptCollectPass(e *store.ColEnv) colTBStats {
	db := e.DB
	maxFiles, deadline := -1, -1.0 // None
	switch e.Drain {
	case "full":
	case "inline":
		if s := budgets(e).CountedSeconds; s > 0 {
			deadline = s // 0 is None
		}
	default:
		maxFiles, deadline = ledger.ColCtdMarkerFilesPerPass, colCountedPassDeadline
	}
	started := ledger.Monotonic(e)
	run := &ColTBRunStats{}
	stats := ColTBRun(e, db, ledger.ColCtdEraStart, maxFiles, deadline, run)
	remaining := func() float64 {
		if deadline < 0 {
			return -1
		}
		return max(0.0, deadline-(ledger.Monotonic(e)-started))
	}
	limit := 8
	if e.Drain == "full" {
		limit = -1
	}
	var av pyx.JsonObj
	if name := colTBTry(func() { av = colTBArchiveVoid(e, db, limit, remaining()) }); name != "" {
		stats = append(stats, pyx.JsonKV{K: "archive_void_error", V: name})
	} else {
		stats = append(stats, pyx.JsonKV{K: "archive_void", V: av})
	}
	var fv pyx.JsonObj
	if name := colTBTry(func() { fv = colTBFixtureVoid(e, db, remaining()) }); name != "" {
		stats = append(stats, pyx.JsonKV{K: "fixture_void_error", V: name})
	} else {
		stats = append(stats, pyx.JsonKV{K: "fixture_void", V: fv})
	}
	var lr pyx.JsonObj
	if name := colTBTry(func() { lr = colTBLeanReceivers(e, db, limit, remaining()) }); name != "" {
		stats = append(stats, pyx.JsonKV{K: "lean_receivers_error", V: name})
	} else {
		stats = append(stats, pyx.JsonKV{K: "lean_receivers", V: lr})
	}
	if !e.Quiet && run.rowsWritten > 0 {
		ledger.ColEnvPrint(e, fmt.Sprintf("[Token Optimizer] transcript backfill: %d session(s), %d row(s).", run.toRanLedgerEmpty, run.rowsWritten))
	}
	return stats
}

// colTBBackfillPending is upgrade_drain_control.backfill_pending(stats).
func colTBBackfillPending(stats colTBStats) bool { return colBackfillPending(stats) }

// ---- run ------------------------------------------------------------------------------

type ColTBRunStats struct {
	considered, filesScanned, toRanLedgerEmpty, mixed, rowsWritten, sizedMarkers, unsizedMarkers, noTranscript, pending int
}

func ColTBRun(e *store.ColEnv, db *platform.SqlDB, since string, maxFiles int, deadline float64, st *ColTBRunStats) pyx.JsonObj {
	errName := colTBTry(func() { colTBRunBody(e, db, since, maxFiles, deadline, st) })
	out := pyx.JsonObj{{K: "sessions_considered", V: st.considered}, {K: "files_scanned", V: st.filesScanned},
		{K: "to_ran_ledger_empty", V: st.toRanLedgerEmpty}, {K: "mixed_sessions", V: st.mixed}, {K: "rows_written", V: st.rowsWritten},
		{K: "sized_markers", V: st.sizedMarkers}, {K: "unsized_markers", V: st.unsizedMarkers}, {K: "no_transcript", V: st.noTranscript},
		{K: "pending", V: st.pending}}
	if errName != "" {
		out = append(out, pyx.JsonKV{K: "error", V: errName})
	}
	return out
}

func colTBRunBody(e *store.ColEnv, db *platform.SqlDB, since string, maxFiles int, deadline float64, st *ColTBRunStats) {
	for _, table := range []string{"compression_events", "savings_events"} {
		cols := ColTBColumns(db, table)
		if !cols["origin"] {
			colTBExec(db, "ALTER TABLE "+table+" ADD COLUMN origin TEXT")
		}
		if !cols["backfill_key"] {
			colTBExec(db, "ALTER TABLE "+table+" ADD COLUMN backfill_key TEXT")
		}
		colTBExec(db, "CREATE UNIQUE INDEX IF NOT EXISTS idx_"+table+"_backfill_key ON "+table+" (backfill_key) "+
			"WHERE backfill_key IS NOT NULL")
	}
	tables := ledger.ColCtdTables(e)
	inputRate := func(model any) any {
		m, ok := model.(string)
		if !ok || m == "" {
			return nil
		}
		card := dbcore.UpsExactCard(m, tables, nil)
		if r, ok := card["input"]; ok {
			return r
		}
		return nil
	}
	cursor := colTBCursor(db)
	local := colTBLocalEventSessions(db)
	spool := store.NewTrendsSpoolIndex(e.SnapDir)
	started := ledger.Monotonic(e)
	uuids, paths := colTBCandidates(db, since)
	for i, uuid := range uuids {
		st.considered++
		path, hasPath := "", false
		if lp, ok := paths[i].(string); ok && lp != "" && ledger.ColIsFile(lp) {
			path, hasPath = lp, true
		}
		if !hasPath {
			path, hasPath = ledger.ColCtdSessionPath(e, db, uuid)
		}
		if !hasPath {
			st.noTranscript++
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			st.noTranscript++
			continue
		}
		size, mtimeNS := info.Size(), info.ModTime().UnixNano()
		if colTBEqStamp(ColGet(cursor, uuid), size, mtimeNS) && !colTBNeedsResume(path) {
			continue // unchanged since the last scan
		}
		if (maxFiles >= 0 && st.filesScanned >= maxFiles) || (deadline >= 0 && ledger.Monotonic(e)-started > deadline) {
			st.pending++
			continue
		}
		st.filesScanned++
		scan := colTBScanTranscript(path)
		if scan.err {
			continue
		}
		ran := scan.pointerResults > 0 || len(scan.traces) > 0
		isLocal := local[uuid]
		if ran && len(scan.sized) > 0 {
			// Checked after the read: a marker in it has its hook row queued
			// or, drained since `local` was read, in trends.db.
			if spool.Queued(uuid) {
				// Scanned again (the cursor stays) once a drain wrote the row.
				st.pending++
				continue
			}
			isLocal = isLocal || colTBSessionHasLocal(db, uuid)
		}
		if ran && isLocal {
			st.mixed++
		}
		if ran {
			if !isLocal {
				st.toRanLedgerEmpty++
			}
			st.sizedMarkers += len(scan.sized)
			for _, n := range scan.unsized {
				st.unsizedMarkers += n
			}
			if isLocal {
				scan.sized = colTBUnmatched(db, uuid, scan.sized)
			}
			ce, se := colTBBuildRows(uuid, scan.sized, inputRate)
			st.rowsWritten += colTBWriteRows(db, ce, se)
		}
		if !colTBNeedsResume(path) {
			cursor = ColTailObjSet(cursor, uuid, []any{size, mtimeNS})
			colTBExec(db, "INSERT INTO transcript_backfill_progress (session_uuid, size, mtime_ns) VALUES (?, ?, ?) "+
				"ON CONFLICT(session_uuid) DO UPDATE SET size=excluded.size, mtime_ns=excluded.mtime_ns", uuid, size, mtimeNS)
			colTBCommit(db)
		}
	}
	colTBExec(db, "INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES (?, ?)", ColTBMetaCursor, ColTailDumpsCompact(cursor))
	colTBCommit(db)
}

// colTBNeedsResume is transcript_stream.needs_resume(path).
func colTBNeedsResume(path string) bool {
	return ledger.ColTSNeedsResume(path)
}

// colTBEqStamp is `cursor.get(uuid) == [size, mtime_ns]`.
func colTBEqStamp(v any, size, mtime int64) bool {
	l, ok := v.([]any)
	if !ok || len(l) != 2 {
		return false
	}
	eq := func(x any, n int64) bool {
		if i, ok := x.(int64); ok {
			return i == n
		}
		return ledger.ColCtdJSONEqInt(x, n)
	}
	return eq(l[0], size) && eq(l[1], mtime)
}

// colTBCursor is _cursor(conn).
func colTBCursor(db *platform.SqlDB) pyx.JsonObj {
	colTBExec(db, "CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)")
	rows := ColTBQuery(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", ColTBMetaCursor)
	value := pyx.JsonObj{}
	if len(rows) > 0 && store.ColTruthy(rows[0][0]) {
		s, isStr := rows[0][0].(string)
		if !isStr {
			if _, isBytes := rows[0][0].([]byte); isBytes {
				store.ColFail("transcript_backfill_cursor_blob")
			}
			colTBRaise("TypeError") // json.loads(<number>)
		}
		v, err := pyx.JsonLoads(s)
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			store.ColFail("transcript_backfill_cursor_json")
		}
		if o, ok := v.(pyx.JsonObj); ok && err == nil {
			value = o
		}
	}
	colTBExec(db, "CREATE TABLE IF NOT EXISTS transcript_backfill_progress "+
		"(session_uuid TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL)")
	for _, r := range ColTBQuery(db, "SELECT session_uuid, size, mtime_ns FROM transcript_backfill_progress") {
		sid, ok := r[0].(string)
		if !ok {
			store.ColFail("transcript_backfill_progress_key_type")
		}
		value = ColTailObjSet(value, sid, []any{r[1], r[2]})
	}
	return value
}

// colTBLocalEventSessions is local_event_sessions(conn) (only str members can
// equal a candidate uuid).
func colTBLocalEventSessions(db *platform.SqlDB) map[string]bool {
	found := map[string]bool{}
	for _, table := range []string{"savings_events", "compression_events"} {
		var rows [][]any
		if ColTBColumns(db, table)["origin"] {
			rows = ColTBQuery(db, "SELECT session_uuid, session_id FROM "+table+" WHERE origin IS NULL OR origin != ?", ColTBOrigin)
		} else {
			rows = ColTBQuery(db, "SELECT session_uuid, session_id FROM "+table)
		}
		for _, r := range rows {
			for _, v := range r {
				if s, ok := v.(string); ok && s != "" {
					found[s] = true
				}
			}
		}
	}
	return found
}

// colTBSessionHasLocal is local_event_sessions(conn) for one session, read
// now: a hook row a drain wrote after the pass began counts.
func colTBSessionHasLocal(db *platform.SqlDB, uuid string) bool {
	for _, table := range []string{"savings_events", "compression_events"} {
		if len(ColTBQuery(db, "SELECT 1 FROM "+table+" WHERE (session_uuid = ? OR session_id = ?) "+
			"AND (origin IS NULL OR origin != ?) LIMIT 1", uuid, uuid, ColTBOrigin)) > 0 {
			return true
		}
	}
	return false
}

// colTBCandidates is candidate_sessions(conn, since_date, _is_fixture_session_id):
// uuids in first-seen order, each with its newest truthy logged path.
func colTBCandidates(db *platform.SqlDB, since string) ([]string, []any) {
	rows := ColTBQuery(db, "SELECT session_uuid, jsonl_path FROM session_log WHERE session_uuid IS NOT NULL AND date >= ? "+
		"ORDER BY id", since)
	var uuids []string
	var paths []any
	pos := map[string]int{}
	for _, r := range rows {
		if !store.ColTruthy(r[0]) {
			continue
		}
		uuid, ok := r[0].(string)
		if !ok {
			store.ColFail("transcript_backfill_uuid_type")
		}
		if ColTBIsFixture(uuid) {
			continue
		}
		p := ""
		switch x := r[1].(type) {
		case nil:
		case string:
			p = x
		default:
			store.ColFail("transcript_backfill_path_type")
		}
		if !ledger.ColCtdAllowedPath(p) {
			continue
		}
		i, seen := pos[uuid]
		if !seen {
			pos[uuid] = len(uuids)
			uuids = append(uuids, uuid)
			paths = append(paths, nil)
			i = len(uuids) - 1
		}
		if p != "" {
			paths[i] = p
		}
	}
	return uuids, paths
}

// ColTBIsFixture is trends._is_fixture_session_id(session_id).
func ColTBIsFixture(sid string) bool {
	if sid == "" {
		return false
	}
	for _, g := range store.ColFixtureSessionGlobs {
		if ledger.ColFnmatchCase(sid, g) {
			return true
		}
	}
	return false
}

// ---- scan_transcript ------------------------------------------------------------------

type colTBSized struct {
	tid, ts, tool, model, command any
	chars                         int64
	text                          string
}

type colTBScan struct {
	traces         map[string]int
	sized          []colTBSized
	unsized        map[string]int
	pointerResults int
	err            bool
}

type colTBToolUse struct{ name, model, command any }

// colTBEachRawLine is transcript_stream._raw_lines: "\n"-terminated byte
// lines, a line over LINE_BYTES dropped whole, each decoded with errors="replace".
func colTBEachRawLine(raw []byte, fn func(line string)) {
	for len(raw) > 0 {
		i := bytes.IndexByte(raw[:min(len(raw), colTBLineBytes+1)], '\n')
		if i < 0 && len(raw) > colTBLineBytes {
			j := bytes.IndexByte(raw, '\n')
			if j < 0 {
				return
			}
			raw = raw[j+1:]
			continue
		}
		var line []byte
		if i >= 0 {
			line, raw = raw[:i+1], raw[i+1:]
		} else {
			line, raw = raw, nil
		}
		if len(line) > colTBLineBytes {
			continue
		}
		fn(pyx.CmDecodeUTF8Replace(line))
	}
}

// colTBTexts is _texts(content).
func colTBTexts(content any) []string {
	switch x := content.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, b := range x {
			if bo, ok := b.(pyx.JsonObj); ok && ledger.ColCtdJSONEqStr(ColGet(bo, "type"), "text") {
				if t, ok := ColGet(bo, "text").(string); ok {
					out = append(out, t)
				}
			}
		}
		return out
	}
	return nil
}

// colTBHookTrace is _hook_trace(attachment): "" is None.
func colTBHookTrace(att any) string {
	a, ok := att.(pyx.JsonObj)
	if !ok {
		return ""
	}
	known := false
	for _, k := range colTBHookAttachments {
		if ledger.ColCtdJSONEqStr(ColGet(a, "type"), k) {
			known = true
		}
	}
	if !known {
		return ""
	}
	for _, field := range []string{"content", "stdout", "stderr"} {
		if v, ok := ColGet(a, field).(string); ok {
			for _, t := range colTBHookTraces {
				if strings.Contains(v, t) {
					return t
				}
			}
		}
	}
	return ""
}

// colTBScanTranscript is scan_transcript(path).
func colTBScanTranscript(path string) *colTBScan {
	out := &colTBScan{traces: map[string]int{}, unsized: map[string]int{}}
	info, err := os.Stat(path)
	if err != nil {
		out.err = true
		return out
	}
	toolUses := map[string]colTBToolUse{}
	var sm pyx.SurMasker
	if info.Size() > transcript.LargeBytes {
		// open_transcript reads it through the transcript index: valid UTF-8 lines.
		r, err := quality.ColTSOpenIndexed(path)
		if err != nil {
			out.err = true
			return out
		}
		defer r.Close()
		keepwarm.ColTSEachLine(r, func(line []byte) { colTBScanLine(string(line), toolUses, out, &sm) })
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		out.err = true
		return out
	}
	colTBEachRawLine(raw, func(line string) { colTBScanLine(line, toolUses, out, &sm) })
	return out
}

// colTBScanLine reads one line; a lone surrogate is a stand-in (sm). The
// result text is only measured; a stand-in in what build_rows stores or
// compares (id, tool, model, command, timestamp) hands off.
func colTBScanLine(line string, toolUses map[string]colTBToolUse, out *colTBScan, sm *pyx.SurMasker) {
	isAssistant := strings.Contains(line, `"tool_use"`) && strings.Contains(line, `"assistant"`)
	isResult := strings.Contains(line, `"tool_result"`)
	isHook := false
	if strings.Contains(line, `"attachment"`) {
		for _, t := range colTBHookTraces {
			if strings.Contains(line, t) {
				isHook = true
				break
			}
		}
	}
	if !(isAssistant || isResult || isHook) {
		return
	}
	v, jerr := sm.Loads(line)
	if errors.Is(jerr, pyx.ErrPyJSONUnsure) {
		store.ColFail("transcript_backfill_json")
	}
	rec, ok := v.(pyx.JsonObj)
	if jerr != nil || !ok || store.ColTruthy(ColGet(rec, "isSidechain")) {
		return
	}
	if isHook && ledger.ColCtdJSONEqStr(ColGet(rec, "type"), "attachment") {
		if t := colTBHookTrace(ColGet(rec, "attachment")); t != "" {
			out.traces[t]++
		}
		return
	}
	msg, ok := ColGet(rec, "message").(pyx.JsonObj)
	if !ok {
		return
	}
	content, ok := ColGet(msg, "content").([]any)
	if !ok {
		return
	}
	if ledger.ColCtdJSONEqStr(ColGet(rec, "type"), "assistant") {
		var model any
		if m, ok := ColGet(msg, "model").(string); ok && m != "" && !strings.HasPrefix(m, "<") {
			model = m
		}
		for _, b := range content {
			bo, ok := b.(pyx.JsonObj)
			if !ok || !ledger.ColCtdJSONEqStr(ColGet(bo, "type"), "tool_use") || !store.ColTruthy(ColGet(bo, "id")) {
				continue
			}
			var command any
			if args, ok := ColGet(bo, "input").(pyx.JsonObj); ok {
				command = ColGet(args, "command")
			}
			toolUses[colTBKey(ColGet(bo, "id"))] = colTBToolUse{ColGet(bo, "name"), model, command}
		}
		return
	}
	if !ledger.ColCtdJSONEqStr(ColGet(rec, "type"), "user") {
		return
	}
	for _, b := range content {
		bo, ok := b.(pyx.JsonObj)
		if !ok || !ledger.ColCtdJSONEqStr(ColGet(bo, "type"), "tool_result") {
			continue
		}
		text := strings.Join(colTBTexts(ColGet(bo, "content")), "\n")
		if text == "" {
			continue
		}
		if m := colTBPointerRX().FindStringSubmatch(text); m != nil {
			out.pointerResults++
			tid := ColGet(bo, "tool_use_id")
			use := toolUses[colTBKey(tid)]
			n, err := strconv.ParseInt(strings.ReplaceAll(m[1], ",", ""), 10, 64)
			if err != nil {
				store.ColFail("transcript_backfill_marker_chars") // Unicode digits or beyond int64
			}
			ts := ColGet(rec, "timestamp")
			for _, x := range []any{tid, ts, use.name, use.model, use.command} {
				if sm.LeakedValue(x) {
					store.ColFail("transcript_backfill_lone_surrogate")
				}
			}
			out.sized = append(out.sized, colTBSized{tid: tid, ts: ts, tool: use.name,
				model: use.model, command: use.command, chars: n, text: text})
			continue
		}
		for _, u := range colTBUnsized {
			if u.rx().MatchString(text) {
				out.unsized[u.name]++
				break
			}
		}
	}
}

// colTBKey is a dict key for a hashable json.loads value (an unhashable one
// raises TypeError in Python, which fails the run).
func colTBKey(v any) string {
	if !ledger.ColRevHashable(v) {
		colTBRaise("TypeError")
	}
	if v == nil {
		return "\x00none"
	}
	return ledger.ColRevSetKey(v)
}

// ---- unmatched_markers / build_rows / write_rows --------------------------------------

// colTBUnmatched is unmatched_markers(conn, session_uuid, scan, ...)["sized"].
func colTBUnmatched(db *platform.SqlDB, uuid string, sized []colTBSized) []colTBSized {
	ce := ColTBQuery(db, "SELECT timestamp, original_tokens, command_pattern FROM compression_events WHERE "+
		"(session_uuid=? OR session_id=?) AND (origin IS NULL OR origin!=?) "+
		"AND (feature LIKE 'bash_%' OR feature LIKE 'cmd_%' OR feature IN ('build_output_compress','crossturn_dedup','pipe_compress','large_output_policy'))",
		uuid, uuid, ColTBOrigin)
	se := ColTBQuery(db, "SELECT timestamp, tokens_saved, detail FROM savings_events WHERE "+
		"(session_uuid=? OR session_id=?) AND (origin IS NULL OR origin!=?) "+
		"AND event_type='tool_archive'", uuid, uuid, ColTBOrigin)
	near := func(stamp string, other any) bool {
		d, ok := colTailSubUS(stamp, other)
		return ok && d <= 20_000_000 && d >= -20_000_000
	}
	// same_command(a, b): `not a or not b or a == b`, then shlex.split(a) ==
	// shlex.split(b) with ValueError -> False; shlex.split(<non-str>) raises
	// AttributeError (no .read), which escapes to run's except.
	sameCommand := func(a string, hasA bool, b any) bool {
		if !hasA || a == "" || !store.ColTruthy(b) {
			return true
		}
		bs, bStr := b.(string)
		if bStr && a == bs {
			return true
		}
		x, err1 := settings.PtShlexSplit(a)
		if err1 != nil {
			return false
		}
		if !bStr {
			if _, isBytes := b.([]byte); !isBytes {
				colTBRaise("AttributeError")
			}
			store.ColFail("transcript_backfill_command_pattern_blob")
		}
		y, err2 := settings.PtShlexSplit(bs)
		if err2 != nil {
			return false
		}
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i] != y[i] {
				return false
			}
		}
		return true
	}
	var missing []colTBSized
	for _, ev := range sized {
		stamp := ColTailLocalNaive(ev.ts)
		if stamp == "" || !store.ColTruthy(ev.tool) {
			continue
		}
		tool, isStr := ev.tool.(string)
		match := false
		if isStr && tool == "Bash" {
			cmd, hasCmd := ev.command.(string)
			if hasCmd {
				cmd = ledger.ColCtdStoredCommand(cmd)
			}
			for _, r := range ce {
				if near(stamp, r[0]) && sameCommand(cmd, hasCmd, r[2]) {
					match = true
					break
				}
			}
		} else {
			for _, r := range se {
				if !near(stamp, r[0]) {
					continue
				}
				if !store.ColTruthy(r[2]) {
					match = true
					break
				}
				d, ok := r[2].(string)
				_, isBytes := r[2].([]byte)
				if !ok && !isBytes {
					colTBRaise("AttributeError") // <int/float>.startswith
				}
				if !isStr || isBytes {
					colTBRaise("TypeError") // 'replaced ' + <non-str>, or bytes.startswith(str)
				}
				if strings.HasPrefix(d, "replaced "+tool+" (") {
					match = true
					break
				}
			}
		}
		if !match {
			missing = append(missing, ev)
		}
	}
	return missing
}

// colTBBuildRows is build_rows(session_uuid, scan, ...) without the skipped counts.
func colTBBuildRows(uuid string, sized []colTBSized, inputRate func(any) any) (ce, se [][]any) {
	for _, ev := range sized {
		if !store.ColTruthy(ev.tid) {
			continue
		}
		ts := ColTailLocalNaive(ev.ts)
		if ts == "" {
			continue
		}
		original := ColTailTokensFromBytes(ev.chars)
		compressed := pyx.PtEstimateTokens(ev.text)
		if original <= compressed {
			continue
		}
		key := uuid + ":" + ColTailStr(ev.tid, "transcript_backfill_tool_use_id_type")
		model := ledger.ColBind(ev.model)
		if ledger.ColCtdJSONEqStr(ev.tool, "Bash") {
			ratio := pyx.RoundN(pyx.Fl(float64(compressed)/float64(original)), 4).Float()
			ce = append(ce, []any{ts, uuid, colTBBashFeature, original, compressed, ratio, 1, 1,
				"rebuilt from transcript marker (" + colTailThousands(ev.chars) + " chars)",
				uuid, model, "measured", ColTBOrigin, key})
			continue
		}
		saved := original - compressed
		var cost any
		if r, ok := inputRate(ev.model).(float64); ok {
			cost = float64(saved) * r / 1e6
		}
		tool := "unknown tool"
		if store.ColTruthy(ev.tool) {
			tool = ColTailStr(ev.tool, "transcript_backfill_tool_name_type")
		}
		se = append(se, []any{ts, "tool_archive", saved, cost, uuid,
			"replaced " + tool + " (" + colTailThousands(ev.chars) + " chars -> " +
				colTailThousands(int64(utf8.RuneCountInString(ev.text))) + " chars)",
			model, uuid, 0, ColTBOrigin, key})
	}
	return ce, se
}

// colTBWriteRows is write_rows(conn, ce_rows, se_rows).
func colTBWriteRows(db *platform.SqlDB, ce, se [][]any) int {
	var keys []string
	for _, r := range ce {
		keys = append(keys, r[len(r)-1].(string))
	}
	for _, r := range se {
		keys = append(keys, r[len(r)-1].(string))
	}
	before := colTBExisting(db, keys)
	for _, r := range ce {
		colTBExec(db, colTBCEInsert, r...)
	}
	for _, r := range se {
		colTBExec(db, colTBSEInsert, r...)
	}
	after := colTBExisting(db, keys)
	n := 0
	for k := range after {
		if !before[k] {
			n++
		}
	}
	return n
}

func colTBExisting(db *platform.SqlDB, keys []string) map[string]bool {
	found := map[string]bool{}
	for i := 0; i < len(keys); i += 400 {
		part := keys[i:min(i+400, len(keys))]
		args := make([]any, len(part))
		for j, k := range part {
			args[j] = k
		}
		for _, table := range []string{"compression_events", "savings_events"} {
			for _, r := range ColTBQuery(db, "SELECT backfill_key FROM "+table+" WHERE backfill_key IN ("+ledger.ColCtdInClause(len(part))+")", args...) {
				if s, ok := r[0].(string); ok {
					found[s] = true
				}
			}
		}
	}
	return found
}
