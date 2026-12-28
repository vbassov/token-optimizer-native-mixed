package store

// col_schema_views.go: the per-connection counted views.
//
//   - trends._ensure_counted_views (trends.py:581), _counted_table (trends.py:623),
//     _counted_view_statements (trends.py:538), _counted_media_candidate_statement
//     (trends.py:565), _counted_twin_sql (trends.py:503), _media_reexpand_pair_sql
//     (trends.py:520), _fixture_session_sql (trends.py:472), _sql_quote (trends.py:467)
//     with the constants of measure.py:1592-1611.
//   - fixture_context.excluded_session_sql / has_usage / _usage_in_file
//     (_measure/fixture_context.py), counted_cap.contradicted (_measure/counted_cap.py),
//     archive_void_evidence.proof_current / session_fingerprint / session_files
//     (_measure/archive_void_evidence.py:56-74), compression_fixture_void.view_filter
//     (_measure/compression_fixture_void.py:144), archive_verify.view_filter
//     (scripts/archive_verify.py:150).
//
// The SQL functions to_transcript_has_usage and archive_proof_current are
// registered with go-sqlite3's CreateFunction (Python's create_function).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/ncruces/go-sqlite3"
)

const (
	colCountedTwinWindow   = "3.0"    // _COUNTED_TWIN_WINDOW_SECONDS
	colCountedTwinWindowP1 = "4.0"    // _COUNTED_TWIN_WINDOW_SECONDS + 1.0
	colReexpandPairWindow  = "3600.0" // f"{_REEXPAND_PAIR_WINDOW_SECONDS}.0"
	colReexpandStubTokens  = "1200"   // _REEXPAND_PAIR_STUB_TOKENS
)

var (
	ColFixtureSessionGlobs = []string{"test-session-*", "test-failbuild-*", "failwire-*", "unit-c-never*",
		"torture-*", "f3bench-sess*", "sess_test*"}
	colMediaToolGlobs           = []string{"*claude-in-chrome__computer*", "*computer_use__*", "*[Ss]creenshot*"}
	colMediaArchiveEventTypes   = []string{"tool_archive", "tool_archive_refetch_block", "tool_archive_reexpand"}
	ColBenchTranscriptPatterns  = []string{"*/-private-var-folders-*-T-to-bench-M[0-9]-*/*.jsonl", "*/-var-folders-*-T-to-bench-M[0-9]-*/*.jsonl", "*/*-tmp-to-bench-M[0-9]-*/*.jsonl", "*/*-temp-to-bench-M[0-9]-*/*.jsonl", "*/*-Temp-to-bench-M[0-9]-*/*.jsonl", "*/*-TEMP-to-bench-M[0-9]-*/*.jsonl"}
	ColCountedSources           = map[string][2]string{"savings_events": {"counted_savings_events", "savings_events"}, "compression_events": {"counted_compression_events", "compression_events"}}
	colCountedViewSQL           = colCountedViewStatements()
	ColCountedMediaCandidateSQL = colCountedMediaCandidateStatement()
)

func colSQLQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func colFixtureSessionSQL(col string) string {
	parts := make([]string, len(ColFixtureSessionGlobs))
	for i, g := range ColFixtureSessionGlobs {
		parts[i] = col + " GLOB " + colSQLQuote(g)
	}
	return "(" + col + " IS NOT NULL AND (" + strings.Join(parts, " OR ") + "))"
}

func colMediaGlobSQL(alias string) string {
	parts := make([]string, len(colMediaToolGlobs))
	for i, g := range colMediaToolGlobs {
		parts[i] = alias + ".detail GLOB " + colSQLQuote(g)
	}
	return strings.Join(parts, " OR ")
}

// colExcludedSessionSQL is fixture_context.excluded_session_sql(alias).
func colExcludedSessionSQL(alias string) string {
	parts := make([]string, len(ColBenchTranscriptPatterns))
	for i, p := range ColBenchTranscriptPatterns {
		parts[i] = "replace(s.jsonl_path, char(92), '/') GLOB '" + p + "'"
	}
	return "COALESCE((SELECT CASE WHEN " + strings.Join(parts, " OR ") + " " +
		"THEN to_transcript_has_usage(s.jsonl_path) ELSE 1 END FROM session_log s " +
		"WHERE s.session_uuid=COALESCE(NULLIF(" + alias + ".session_uuid,''),NULLIF(" + alias + ".session_id,'')) ORDER BY s.id DESC LIMIT 1), 1)=1"
}

// colCountedCapContradicted is counted_cap.contradicted(alias).
func colCountedCapContradicted(a string) string {
	d := a + ".detail"
	chars := "CAST(REPLACE(substr(" + d + ", instr(" + d + ", '(')+1, instr(" + d + ", ' chars >=')-instr(" + d + ", '(')-1), ',', '') AS INTEGER)"
	capv := "CAST(REPLACE(substr(" + d + ", instr(" + d + ", 'cap=')+4, instr(" + d + ", ' tok,')-instr(" + d + ", 'cap=')-4), ',', '') AS INTEGER)"
	tool := "substr(" + d + ", 12, instr(substr(" + d + ", 12), ' result at cap')-1)"
	return "(CASE WHEN " + a + ".event_type = 'mcp_cap' THEN ((instr(" + d + ", ' chars >=') > 0 AND instr(" + d + ", 'cap=') > 0 " +
		"AND " + chars + " > 0 AND " + capv + " > 0 AND " + chars + " <= 4 * " + capv + ") OR " +
		"(COALESCE(" + a + ".session_id, '') != '' AND " + tool + " != '' AND EXISTS " +
		"(SELECT 1 FROM main.savings_events ar WHERE ar.event_type = 'tool_archive' " +
		"AND ar.session_id = " + a + ".session_id AND substr(ar.detail, 1, length('replaced ' || " + tool + " || ' (')) = 'replaced ' || " + tool + " || ' (' " +
		"AND abs((julianday(ar.timestamp)-julianday(" + a + ".timestamp))*86400) <= 3))) ELSE 0 END)"
}

// colCountedTwinSQL is _counted_twin_sql(alias, table, kind_col, same).
func colCountedTwinSQL(alias, table, kindCol, same string) string {
	return "EXISTS (SELECT 1 FROM main." + table + " p WHERE p.session_id = " + alias + ".session_id " +
		"AND p." + kindCol + " = " + alias + "." + kindCol + " AND " + same + " " +
		"AND p.timestamp <= " + alias + ".timestamp " +
		"AND p.timestamp >= strftime('%Y-%m-%dT%H:%M:%S', julianday(" + alias + ".timestamp) - " + colCountedTwinWindowP1 + " / 86400.0) " +
		"AND (p.timestamp < " + alias + ".timestamp OR p.id < " + alias + ".id) " +
		"AND (julianday(" + alias + ".timestamp) - julianday(p.timestamp)) * 86400.0 <= " + colCountedTwinWindow + ")"
}

// colMediaReexpandPairSQL is _media_reexpand_pair_sql(alias).
func colMediaReexpandPairSQL(alias string) string {
	return "EXISTS (SELECT 1 FROM main.savings_events a WHERE a.session_id = " + alias + ".session_id " +
		"AND a.event_type = 'tool_archive' AND a.detail IS NOT NULL AND (" + colMediaGlobSQL("a") + ") " +
		"AND a.timestamp <= " + alias + ".timestamp " +
		"AND a.timestamp >= strftime('%Y-%m-%dT%H:%M:%S', julianday(" + alias + ".timestamp) - " + colReexpandPairWindow + " / 86400.0) " +
		"AND " + alias + ".tokens_saved - a.tokens_saved BETWEEN 0 AND " + colReexpandStubTokens + " " +
		"AND NOT EXISTS (SELECT 1 FROM main.savings_events b WHERE b.session_id = " + alias + ".session_id " +
		"AND b.event_type = 'tool_archive' AND b.timestamp <= " + alias + ".timestamp AND b.timestamp > a.timestamp " +
		"AND " + alias + ".tokens_saved - b.tokens_saved BETWEEN 0 AND " + colReexpandStubTokens + "))"
}

func colSETwinSQL() string {
	return colCountedTwinSQL("e", "savings_events", "event_type",
		"p.tokens_saved = e.tokens_saved AND COALESCE(p.detail, '') = COALESCE(e.detail, '')")
}

// colCountedViewStatements is _counted_view_statements(): the two CREATE TEMP VIEW statements.
func colCountedViewStatements() [2]string {
	mediaTypes := make([]string, len(colMediaArchiveEventTypes))
	for i, t := range colMediaArchiveEventTypes {
		mediaTypes[i] = colSQLQuote(t)
	}
	ceTwin := colCountedTwinSQL("c", "compression_events", "feature",
		"p.original_tokens = c.original_tokens AND p.compressed_tokens = c.compressed_tokens "+
			"AND COALESCE(p.command_pattern, '') = COALESCE(c.command_pattern, '')")
	return [2]string{
		"CREATE TEMP VIEW IF NOT EXISTS counted_savings_events AS " +
			"SELECT e.* FROM main.savings_events e " +
			"WHERE NOT " + colFixtureSessionSQL("e.session_id") + " AND NOT " + colFixtureSessionSQL("e.session_uuid") + " AND " + colExcludedSessionSQL("e") +
			" AND NOT COALESCE(" + colCountedCapContradicted("e") + ", 0) AND NOT (e.event_type IN (" + strings.Join(mediaTypes, ", ") + ") AND e.detail IS NOT NULL AND (" + colMediaGlobSQL("e") + "))" +
			" AND NOT (e.event_type = 'tool_archive_reexpand' AND COALESCE(e.session_id, '') != '' AND " + colMediaReexpandPairSQL("e") + ")" +
			" AND NOT (e.tokens_saved > 0 AND COALESCE(e.session_id, '') != '' AND " + colSETwinSQL() + ")",
		"CREATE TEMP VIEW IF NOT EXISTS counted_compression_events AS " +
			"SELECT c.* FROM main.compression_events c " +
			"WHERE NOT " + colFixtureSessionSQL("c.session_id") + " AND NOT " + colFixtureSessionSQL("c.session_uuid") + " AND " + colExcludedSessionSQL("c") +
			" AND NOT (c.original_tokens > c.compressed_tokens AND COALESCE(c.session_id, '') != '' AND " + ceTwin + ")" +
			" AND NOT COALESCE(" + colHostStoredSQL("c") + ", 0)",
	}
}

// colCountedMediaCandidateStatement is _counted_media_candidate_statement() (one ? = the era start).
func colCountedMediaCandidateStatement() string {
	return "SELECT 'md:'||e.id, e.session_uuid, e.timestamp, 0, NULL, e.model " +
		"FROM main.savings_events e WHERE e.event_type = 'tool_archive' AND e.timestamp >= ? " +
		"AND e.detail IS NOT NULL AND (" + colMediaGlobSQL("e") + ") " +
		"AND NOT " + colFixtureSessionSQL("e.session_id") + " AND NOT " + colFixtureSessionSQL("e.session_uuid") + " AND " + colExcludedSessionSQL("e") + " " +
		"AND NOT (e.tokens_saved > 0 AND COALESCE(e.session_id, '') != '' AND " + colSETwinSQL() + ")"
}

// colHostStoredSQL matches a shortened Bash output that Claude Code had already stored.
// Past 30,000 characters it keeps the output in a file, hands the hook the first 30,000 and
// shows the model its own 2 KB preview whatever the hook returns, so nothing was saved. The
// row holds the size in tokens (3.3 characters each): 29,900 to 30,000 characters, the slack
// being terminal codes the hook strips. A row rebuilt from the transcript is proof that the
// short text was delivered.
func colHostStoredSQL(alias string) string {
	return "(" + alias + ".original_tokens BETWEEN 9061 AND 9091 AND (" + alias + ".feature GLOB 'bash_*' OR " + alias + ".feature GLOB 'cmd_*' OR " +
		alias + ".feature IN ('pipe_compress', 'build_output_compress', 'large_output_policy')) " +
		"AND COALESCE(" + alias + ".detail, '') NOT GLOB 'rebuilt from transcript marker*')"
}

// colCopiedBookingSQL isstructural_dedupe.copied_booking_filter(alias, table): a booking
// rebuilt from a transcript counts once per tool call. A copied transcript (a session
// resumed or restored under a new id) holds the same calls under its own session id, and
// the backfill keys its rows "<session id>:<tool call id>". The copy with the most requests
// counts, then the oldest row; the others stay stored. The list is read once per statement.
func colCopiedBookingSQL(alias, table string) string {
	return "(" + alias + ".backfill_key IS NULL OR " + alias + ".id NOT IN (SELECT id FROM (SELECT b.id AS id, ROW_NUMBER() OVER (" +
		"PARTITION BY substr(b.backfill_key, instr(b.backfill_key, ':') + 1) ORDER BY COALESCE(" +
		"(SELECT MAX(s.api_calls) FROM main.session_log s WHERE s.session_uuid = b.session_uuid), 0) DESC, b.id) AS place " +
		"FROM main." + table + " b WHERE b.backfill_key IS NOT NULL AND b.origin = 'transcript_backfill') WHERE place > 1))"
}

// ColEnsureCountedViews is _ensure_counted_views(conn): true when the TEMP
// views counted_savings_events / counted_compression_events are usable.
func ColEnsureCountedViews(db *platform.SQLDB) bool {
	ok, err := colEnsureCountedViewsErr(db)
	if err != nil {
		if !colSchIsDBErr(err) {
			ColDBFail(err)
		}
		_, _ = db.Exec("DROP VIEW IF EXISTS temp.counted_savings_events")
		_, _ = db.Exec("DROP VIEW IF EXISTS temp.counted_compression_events")
		return false
	}
	return ok
}

func colEnsureCountedViewsErr(db *platform.SQLDB) (bool, error) {
	if err := db.C.CreateFunction("to_transcript_has_usage", 1, 0, colSQLHasUsage); err != nil {
		return false, platform.SQLErr(err)
	}
	rows, err := db.Query("SELECT name FROM sqlite_temp_master WHERE type='view'")
	if err != nil {
		return false, err
	}
	have := map[string]bool{}
	for _, r := range rows {
		if s, ok := r[0].(string); ok {
			have[s] = true
		}
	}
	if have["counted_savings_events"] && have["counted_compression_events"] {
		return true, nil
	}
	st := colCountedViewSQL
	tableExists := func(name string) (bool, error) {
		row, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", name)
		return row != nil, err
	}
	if ok, err := tableExists("archive_void_evidence_v2"); err != nil {
		return false, err
	} else if ok {
		if err := db.C.CreateFunction("archive_proof_current", 5, 0, colSQLProofCurrent); err != nil {
			return false, platform.SQLErr(err)
		}
		st[0] += " AND NOT EXISTS (SELECT 1 FROM main.archive_void_evidence_v2 v WHERE v.event_id=e.id AND archive_proof_current(v.path,v.size,v.mtime_ns,v.parent,v.fingerprint)=1)"
	}
	if ok, err := tableExists("archive_verifications"); err != nil {
		return false, err
	} else if ok {
		// The table is not indexed by event_id: NOT IN reads it once per statement, where a
		// correlated NOT EXISTS read it once per event (seconds per query).
		st[0] += " AND e.id NOT IN (SELECT w.event_id FROM main.archive_verifications w WHERE w.verdict='full' AND w.event_id IS NOT NULL)"
	}
	if ok, err := tableExists("compression_fixture_verdicts"); err != nil {
		return false, err
	} else if ok {
		st[1] += " AND NOT EXISTS (SELECT 1 FROM main.compression_fixture_verdicts v WHERE v.event_id=c.id AND v.verdict='fixture')"
	}
	for i, t := range [2][2]string{{"e", "savings_events"}, {"c", "compression_events"}} {
		cols, err := db.Query("SELECT COUNT(*) FROM pragma_table_info('" + t[1] + "') WHERE name IN ('backfill_key', 'origin')")
		if err != nil {
			return false, err
		}
		if cols[0][0] == int64(2) {
			st[i] += " AND " + colCopiedBookingSQL(t[0], t[1])
		}
	}
	for _, s := range st {
		if _, err := db.Exec(s); err != nil {
			return false, err
		}
	}
	for _, s := range []string{"SELECT 1 FROM counted_savings_events LIMIT 0", "SELECT 1 FROM counted_compression_events LIMIT 0"} {
		if _, err := db.Query(s); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ColCountedTable is _counted_table(conn, table).
func ColCountedTable(db *platform.SQLDB, table string) string {
	if ColEnsureCountedViews(db) {
		return ColCountedSources[table][0]
	}
	return table
}

// ---- to_transcript_has_usage -------------------------------------------------------

var (
	colUsageMemoMu sync.Mutex
	colUsageMemo   = map[string]bool{} // fixture_context._usage_in_file lru_cache
)

// colSQLHasUsage is fixture_context.has_usage(path) as a SQL function.
func colSQLHasUsage(ctx sqlite3.Context, arg ...sqlite3.Value) {
	if arg[0].Type() != sqlite3.TEXT {
		ctx.ResultBool(false) // os.stat(None) TypeError; ints/bytes never reach here from jsonl_path
		return
	}
	ctx.ResultBool(ColHasUsage(arg[0].Text()))
}

func ColHasUsage(path string) bool {
	if strings.ContainsRune(path, 0) {
		return false
	}
	p := path
	if p == "" {
		return false // os.stat("") FileNotFoundError
	}
	st, err := os.Stat(p)
	if err != nil {
		return false
	}
	key := path + "\x00" + strconv.FormatInt(st.Size(), 10) + "\x00" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	colUsageMemoMu.Lock()
	v, hit := colUsageMemo[key]
	colUsageMemoMu.Unlock()
	if hit {
		return v
	}
	v = colUsageInFile(path)
	colUsageMemoMu.Lock()
	colUsageMemo[key] = v
	colUsageMemoMu.Unlock()
	return v
}

// colUsageInFile is _usage_in_file: an assistant record whose message.usage
// holds a positive number.
func colUsageInFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	found := false
	_ = colSchEachLine(f, func(line string) bool {
		if !strings.Contains(line, `"usage"`) || !strings.Contains(line, `"assistant"`) {
			return true
		}
		obj, ok := colLoadsLoose(line)
		if !ok {
			return true
		}
		msg, ok := pyx.DictGetOr(obj, "message", nil).(pyx.Dict)
		if !ok {
			return true
		}
		if t, _ := pyx.DictGetOr(obj, "type", nil).(string); t != "assistant" {
			return true
		}
		usage, ok := pyx.DictGetOr(msg, "usage", nil).(pyx.Dict)
		if !ok {
			return true
		}
		for _, kv := range usage {
			if colPositiveNumber(kv.V) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// colLoadsLoose is json.loads(line) for a dict, ok=false on ValueError or a
// non-dict. When the faithful parser is unsure (lone surrogate escapes, deep
// nesting) encoding/json decides; an int literal over 4300 digits is ValueError.
func colLoadsLoose(line string) (pyx.Dict, bool) {
	v, err := pyx.Loads(line)
	if err == nil {
		o, ok := v.(pyx.Dict)
		return o, ok
	}
	if err != pyx.ErrPyJSONUnsure || colSchHugeInt(line) {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var raw any
	if dec.Decode(&raw) != nil {
		return nil, false
	}
	return colFromStd(raw), true
}

// colFromStd turns a decoded top-level object into a pyx.Dict (nested objects
// become pyx.Dict too; key order does not matter for the usage test).
func colFromStd(v any) pyx.Dict {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := pyx.Dict{}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := m[k]
		if sub, ok := val.(map[string]any); ok {
			val = colFromStd(sub)
		}
		out = append(out, pyx.DictItem{K: k, V: val})
	}
	return out
}

// colPositiveNumber: isinstance(v, (int, float)) and not bool and v > 0.
func colPositiveNumber(v any) bool {
	switch x := v.(type) {
	case float64:
		return x > 0
	case json.Number:
		s := string(x)
		if strings.HasPrefix(s, "-") {
			return false
		}
		if !strings.ContainsAny(s, ".eE") {
			return strings.Trim(s, "0") != ""
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f > 0
	case int64:
		return x > 0
	case int:
		return x > 0
	}
	return false
}

// ---- archive_proof_current --------------------------------------------------------

// colSQLProofCurrent is archive_void_evidence.proof_current(path, size, mtime_ns, parent, fingerprint).
func colSQLProofCurrent(ctx sqlite3.Context, arg ...sqlite3.Value) {
	ctx.ResultInt(colProofCurrent(colSQLArg(arg[0]), colSQLArg(arg[1]), colSQLArg(arg[2]), colSQLArg(arg[3]), colSQLArg(arg[4])))
}

func colSQLArg(v sqlite3.Value) any {
	switch v.Type() {
	case sqlite3.INTEGER:
		return v.Int64()
	case sqlite3.FLOAT:
		return v.Float()
	case sqlite3.TEXT:
		return v.Text()
	case sqlite3.BLOB:
		return v.Blob(nil)
	}
	return nil
}

// colPyNumEq is `stat_value == arg` for an int stat value and a SQLite value.
func colPyNumEq(stat int64, v any) bool {
	switch x := v.(type) {
	case int64:
		return stat == x
	case float64:
		return float64(stat) == x && int64(x) == stat
	}
	return false
}

func colProofCurrent(path, size, mtimeNS, parent, fingerprint any) int {
	p, ok := path.(string)
	if !ok || strings.ContainsRune(p, 0) {
		return 0
	}
	if p == "" {
		p = "." // Path("") is "."
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	if !colPyNumEq(st.Size(), size) || !colPyNumEq(st.ModTime().UnixNano(), mtimeNS) {
		return 0
	}
	par, ok := parent.(string)
	if !ok || strings.ContainsRune(par, 0) {
		return 0
	}
	fp, ok := ColSessionFingerprint(par)
	if !ok {
		return 0 // ValueError (empty name, unencodable) -> 0
	}
	if fp == "" {
		if fingerprint == nil {
			return 1 // None == None
		}
		return 0
	}
	if s, isStr := fingerprint.(string); isStr && s == fp {
		return 1
	}
	return 0
}

// ColWinPathStr is str(PureWindowsPath(s)): "/" folded to "\", empty and "."
// parts dropped, ".." kept.
func ColWinPathStr(s string) string {
	s = strings.ReplaceAll(s, "/", `\`)
	vol := filepath.VolumeName(s)
	rest := s[len(vol):]
	root := ""
	if strings.HasPrefix(rest, `\`) {
		root = `\`
	}
	var parts []string
	for _, part := range strings.Split(rest, `\`) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	out := vol + root + strings.Join(parts, `\`)
	if out == "" {
		return "."
	}
	return out
}

// ColSessionFingerprint is archive_void_evidence.session_fingerprint(parent):
// "" is None (an OSError); ok=false is a ValueError Python raises.
func ColSessionFingerprint(parent string) (fp string, ok bool) {
	now := time.Now()
	colFingerprintMu.Lock()
	if e, hit := colFingerprints[parent]; hit && now.Sub(e.at) < colFingerprintTTL {
		colFingerprintMu.Unlock()
		return e.fp, e.ok
	}
	colFingerprintMu.Unlock()
	fp, ok = colSessionFingerprintCompute(parent)
	colFingerprintMu.Lock()
	if colFingerprints == nil || len(colFingerprints) > 4096 {
		colFingerprints = map[string]colFingerprintEntry{}
	}
	colFingerprints[parent] = colFingerprintEntry{fp, ok, now}
	colFingerprintMu.Unlock()
	return fp, ok
}

// The fingerprint of a session is asked once per counted row through
// archive_proof_current, and a session has many rows; each answer is a directory
// listing plus a stat per file. It is reused for a moment: a query sees one
// state of the files either way.
const colFingerprintTTL = 2 * time.Second

type colFingerprintEntry struct {
	fp string
	ok bool
	at time.Time
}

var (
	colFingerprintMu sync.Mutex
	colFingerprints  map[string]colFingerprintEntry
)

func colSessionFingerprintCompute(parent string) (fp string, ok bool) {
	ps := ColWinPathStr(parent)
	name := filepath.Base(ps)
	if ps == "." || strings.HasSuffix(ps, `\`) || name == "" {
		return "", false // with_suffix('') of an empty name
	}
	stem := ps[:len(ps)-len(ColSchSuffix(name))]
	dir := stem + `\subagents`
	files := []string{ps}
	if entries, err := os.ReadDir(dir); err == nil {
		var names []string
		for _, en := range entries {
			n := en.Name()
			ln := strings.ToLower(n)
			if strings.HasPrefix(ln, "agent-") && strings.HasSuffix(ln, ".jsonl") && len(ln) >= len("agent-.jsonl") {
				names = append(names, n)
			}
		}
		sort.Slice(names, func(i, j int) bool {
			a, b := strings.ToLower(names[i]), strings.ToLower(names[j])
			if a != b {
				return a < b
			}
			return names[i] < names[j]
		})
		for _, n := range names {
			files = append(files, dir+`\`+n)
		}
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return "", true
		}
		if i > 0 {
			b.WriteString(", ")
		}
		r, ok := ColPyReprStr(f)
		if !ok {
			return "", false
		}
		b.WriteString("(" + r + ", " + strconv.FormatInt(st.Size(), 10) + ", " + strconv.FormatInt(st.ModTime().UnixNano(), 10) + ")")
	}
	b.WriteByte(']')
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), true
}

// ColPyReprStr is repr(str) (ok=false: the string is not valid UTF-8, which
// Python's encode() would refuse).
func ColPyReprStr(s string) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	q := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + colHex(int(r), 2))
		case r < 0x80 || colIsPrintable(r):
			b.WriteRune(r)
		case r < 0x100:
			b.WriteString(`\x` + colHex(int(r), 2))
		case r < 0x10000:
			b.WriteString(`\u` + colHex(int(r), 4))
		default:
			b.WriteString(`\U` + colHex(int(r), 8))
		}
	}
	b.WriteByte(q)
	return b.String(), true
}

func colHex(n, width int) string {
	s := strconv.FormatInt(int64(n), 16)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

// colIsPrintable is str.isprintable() for one non-ASCII character.
func colIsPrintable(r rune) bool {
	if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zl, unicode.Zp, unicode.Zs) {
		return false
	}
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S) // Cn (unassigned) is not printable
}
