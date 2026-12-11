package ledger

// col_counted.go (P5a): the counted_reread ledger pass of `tokopt collect`.
// Ports of savings.py: _counted_candidate_events (478-513),
// _counted_session_path (516-535), _counted_pricing_detail (538-544),
// _ensure_counted_pricing_schema (547-551), _reprice_counted_rows_once
// (554-573), _counted_file_proof (576-597), _counted_mark_incomplete
// (600-605), _counted_store_score (635-687), _counted_stored_rows (690-694),
// _update_counted_cumulative (697-834); counted_orphans.can_relocate (146-151).
//
// Python wraps the pass in `try: ... except Exception: pass` and returns the
// stats gathered so far; writes not yet committed stay in the open
// transaction for the caller's next commit. dbcore.ColCtdAbort is that exception
// (any sqlite3.Error, TypeError or OSError Python does not catch closer).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/ncruces/go-sqlite3"
)

// Sentinels for ColCountedMarkerBackfill's maxFiles.
const (
	ColMarkerDefault   = -1 // the Python default, _COUNTED_MARKER_FILES_PER_PASS (120)
	ColMarkerUnlimited = -2 // max_files=None
)

const (
	ColCtdMarkerFilesPerPass = 120 // measure._COUNTED_MARKER_FILES_PER_PASS
	ColCtdPricingVersion     = "9" // measure._COUNTED_PRICING_VERSION
	colCtdMetaPricing        = "counted_pricing_version"
	ColCtdMetaMarkerDone     = "counted_marker_backfill_done"
	colCtdMetaMarkerCursor   = "counted_marker_backfill_cursor"
	ColCtdEraStart           = "2026-05-01" // measure._COUNTED_LEDGER_ERA_START
	colCtdMarkerMedianTokens = 3100
)

var (
	colCtdSETypes = []any{"tool_archive", "tool_archive_reexpand", "tool_archive_refetch_block", "structure_map",
		"delta_read", "delta_read_reread", "codemap_outline", "builtin_grep", "builtin_glob", "big_read_preview"}
	colCtdCEExcluded = []any{"quality_nudge", "loop_detection", "cohort_demoted", "fresh_session_nudge",
		"cache_drop_warning", "first_read_edit_followup", "delta_read", "delta_read_reread", "structure_map",
		"big_read_preview"}
)

func ColCtdRaise() { panic(dbcore.ColCtdAbort{}) }

// colCtdGuard runs body as Python's try/except Exception: an abort or a
// sqlite3.Error ends it quietly; a hand-off still hands off.
func colCtdGuard(body func()) {
	exc, _ := platform.CatchWhere(body, func(p any) bool {
		switch x := p.(type) {
		case dbcore.ColCtdAbort, store.ColDBError, pyx.FallbackErr:
			return true
		case error:
			return store.ColDBErr(x) != nil
		}
		return false
	})
	if x, isFallback := exc.(pyx.FallbackErr); isFallback {
		panic(store.ColHandoff{Why: "counted_" + dbcore.ColReasonSlug(x.Reason)})
	}
}

// colCtdExec is conn.execute(...) whose sqlite3.Error ends the pass.
func colCtdExec(db *platform.SqlDB, sql string, args ...any) {
	if _, err := db.Exec(sql, args...); err != nil {
		ColCtdRaise()
	}
}

func colCtdQueryRow(db *platform.SqlDB, sql string, args ...any) []any {
	row, err := db.QueryRow(sql, args...)
	if err != nil {
		ColCtdRaise()
	}
	return row
}

func colCtdCommit(db *platform.SqlDB) {
	if err := db.Commit(); err != nil {
		ColCtdRaise()
	}
}

// ---- Python value semantics -------------------------------------------------------

// ColCtdJSONEqInt is v == n for a json.loads value.
func ColCtdJSONEqInt(v any, n int64) bool {
	switch x := v.(type) {
	case json.Number:
		if pyx.NumberIsInt(x) {
			m, err := strconv.ParseInt(string(x), 10, 64)
			return err == nil && m == n
		}
		return quality.ColCtdIntEqFloat(n, pyx.FloatOf(x))
	case float64:
		return quality.ColCtdIntEqFloat(n, x)
	case bool:
		return (x && n == 1) || (!x && n == 0)
	}
	return false
}

func ColCtdJSONEqStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// colCtdJSONEqPair is v == [a, b].
func colCtdJSONEqPair(v any, a, b int64) bool {
	l, ok := v.([]any)
	return ok && len(l) == 2 && ColCtdJSONEqInt(l[0], a) && ColCtdJSONEqInt(l[1], b)
}

const (
	CtdIntOK = iota
	ctdIntRaises
)

// ColCtdIntConv is int(v) for a sqlite or json.loads value: ctdIntRaises
// where Python raises TypeError / ValueError / OverflowError.
func ColCtdIntConv(v any) (int64, int) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, CtdIntOK
		}
		return 0, CtdIntOK
	case int64:
		return x, CtdIntOK
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, ctdIntRaises
		}
		if x >= 9.2e18 || x <= -9.2e18 {
			store.ColFail("counted_int_beyond_int64")
		}
		return int64(x), CtdIntOK
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				store.ColFail("counted_int_beyond_int64")
			}
			return n, CtdIntOK
		}
		return ColCtdIntConv(pyx.FloatOf(x))
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			store.ColFail("counted_int_of_text")
		}
		if !valid {
			return 0, ctdIntRaises
		}
		return n, CtdIntOK
	case nil, pyx.JsonObj, []any:
		return 0, ctdIntRaises
	}
	store.ColFail("counted_int_of_unexpected_type")
	return 0, ctdIntRaises
}

// colCtdInt is int(v); an exception ends the pass.
func colCtdInt(v any) int64 {
	n, st := ColCtdIntConv(v)
	if st != CtdIntOK {
		ColCtdRaise()
	}
	return n
}

// ColCtdIntOr0 is int(v or 0).
func ColCtdIntOr0(v any) int64 {
	if !store.ColTruthy(v) {
		return 0
	}
	return colCtdInt(v)
}

// colCtdFloatOr0 is float(v or 0) for a sqlite value.
func colCtdFloatOr0(v any) float64 {
	if !store.ColTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	}
	store.ColFail("counted_float_of_text")
	return 0
}

// ---- rows -------------------------------------------------------------------------

type ColCtdRow map[string]any

// ColCtdStoredRows is _counted_stored_rows(conn): rows in table order, by key.
func ColCtdStoredRows(db *platform.SqlDB) ([]ColCtdRow, map[string]ColCtdRow) {
	st, _, err := db.C.Prepare("SELECT * FROM counted_reread")
	if err != nil {
		ColCtdRaise()
	}
	defer st.Close()
	var list []ColCtdRow
	byKey := map[string]ColCtdRow{}
	for st.Step() {
		row := ColCtdRow{}
		var first any
		for i := 0; i < st.ColumnCount(); i++ {
			var v any
			switch st.ColumnType(i) {
			case sqlite3.INTEGER:
				v = st.ColumnInt64(i)
			case sqlite3.FLOAT:
				v = st.ColumnFloat(i)
			case sqlite3.TEXT:
				v = st.ColumnText(i)
			case sqlite3.BLOB:
				v = st.ColumnBlob(i, nil)
			}
			if i == 0 {
				first = v
			}
			row[st.ColumnName(i)] = v
		}
		k, ok := first.(string)
		if !ok {
			store.ColFail("counted_row_key_type")
		}
		list = append(list, row)
		byKey[k] = row
	}
	if err := st.Err(); err != nil {
		ColCtdRaise()
	}
	return list, byKey
}

// colCtdDetail is _counted_pricing_detail(raw).
func colCtdDetail(raw any) pyx.JsonObj {
	switch x := raw.(type) {
	case nil:
		return pyx.JsonObj{}
	case string:
		if x == "" {
			return pyx.JsonObj{}
		}
		v, err := pyx.JsonLoads(x)
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			store.ColFail("counted_pricing_detail_json")
		}
		if o, ok := v.(pyx.JsonObj); ok && err == nil {
			return o
		}
		return pyx.JsonObj{}
	case int64, float64:
		return pyx.JsonObj{} // json.loads(0 or "{}") / TypeError
	}
	if b, ok := raw.([]byte); ok && len(b) == 0 {
		return pyx.JsonObj{}
	}
	store.ColFail("counted_pricing_detail_blob")
	return nil
}

func ColCtdRowDetail(r ColCtdRow) pyx.JsonObj { return colCtdDetail(r["pricing_detail"]) }

func ColCtdGet(o pyx.JsonObj, k string) any {
	v, _ := pyx.JsonObjGet(o, k)
	return v
}

// colCtdGetDef is d.get(k, def).
func colCtdGetDef(o pyx.JsonObj, k string, def any) any {
	if v, ok := pyx.JsonObjGet(o, k); ok {
		return v
	}
	return def
}

// colCtdSet is dict(o, k=v) for one key: a key already there keeps its place.
func colCtdSet(o pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyx.JsonKV{K: k, V: v})
}

// ---- schema / meta ----------------------------------------------------------------

// colCtdReprice is _reprice_counted_rows_once(conn) (sqlite3.Error -> False).
func colCtdReprice(db *platform.SqlDB) {
	run := func() error {
		cols, err := db.Query("PRAGMA table_info(counted_reread)")
		if err != nil {
			return err
		}
		has := false
		for _, c := range cols {
			if c[1] == "pricing_detail" {
				has = true
			}
		}
		if !has {
			if _, err := db.Exec("ALTER TABLE counted_reread ADD COLUMN pricing_detail TEXT"); err != nil {
				return err
			}
		}
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)"); err != nil {
			return err
		}
		row, err := db.QueryRow("SELECT value FROM token_optimizer_meta WHERE key = ?", colCtdMetaPricing)
		if err != nil {
			return err
		}
		if row != nil && row[0] == ColCtdPricingVersion {
			return nil
		}
		if _, err := db.Exec("DELETE FROM token_optimizer_meta WHERE key IN (?, ?)", ColCtdMetaMarkerDone, colCtdMetaMarkerCursor); err != nil {
			return err
		}
		if _, err := db.Exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES (?, ?)", colCtdMetaPricing, ColCtdPricingVersion); err != nil {
			return err
		}
		return db.Commit()
	}
	if err := run(); err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}
}

// ColCtdCandidates is _counted_candidate_events(conn).
func ColCtdCandidates(db *platform.SqlDB) []ColCtdEvent {
	seT := store.ColCountedTable(db, "savings_events")
	ceT := store.ColCountedTable(db, "compression_events")
	sql := "SELECT 'se:'||id, session_uuid, timestamp, " +
		"  CASE WHEN event_type IN ('tool_archive_reexpand','delta_read_reread') THEN -tokens_saved " +
		"       ELSE tokens_saved END, cost_saved_usd, model " +
		"FROM " + seT + " " +
		"WHERE event_type IN (" + ColCtdInClause(len(colCtdSETypes)) + ") AND timestamp >= ? " +
		"UNION ALL " +
		"SELECT 'ce:'||id, session_uuid, timestamp, " +
		"  original_tokens - compressed_tokens, NULL, model " +
		"FROM " + ceT + " " +
		"WHERE (tier IS NULL OR tier = 'measured') AND verified = 1 " +
		"  AND original_tokens > compressed_tokens " +
		"  AND feature NOT IN (" + ColCtdInClause(len(colCtdCEExcluded)) + ") AND timestamp >= ?"
	args := append(append(append(append([]any{}, colCtdSETypes...), ColCtdEraStart), colCtdCEExcluded...), ColCtdEraStart)
	rows, err := db.Query(sql, args...)
	if err != nil {
		ColCtdRaise()
	}
	if store.ColCountedTable(db, "savings_events") == "counted_savings_events" {
		if more, err := db.Query(store.ColCountedMediaCandidateSQL, ColCtdEraStart); err == nil {
			rows = append(rows, more...)
		} else if store.ColDBErr(err) == nil {
			panic(err)
		}
	}
	out := make([]ColCtdEvent, 0, len(rows))
	for _, r := range rows {
		k, ok := r[0].(string)
		if !ok || len(r) < 6 {
			store.ColFail("counted_candidate_shape")
		}
		switch r[1].(type) {
		case nil, string:
		default:
			store.ColFail("counted_uuid_type")
		}
		out = append(out, ColCtdEvent{Key: k, Uuid: r[1], Ts: r[2], Tok: r[3], cost: r[4], model: r[5]})
	}
	return out
}

// ColCtdSessionPath is _counted_session_path(conn, session_uuid): ok=false is None.
func ColCtdSessionPath(e *store.ColEnv, db *platform.SqlDB, uuid any) (string, bool) {
	row, err := db.QueryRow("SELECT jsonl_path FROM session_log WHERE session_uuid = ? ORDER BY id DESC LIMIT 1", ColBind(uuid))
	if err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}
	if err == nil && row != nil && store.ColTruthy(row[0]) {
		p, ok := row[0].(string)
		if !ok {
			store.ColFail("counted_jsonl_path_type")
		}
		if colCtdExists(p) {
			return p, true
		}
	}
	name := ""
	switch x := uuid.(type) {
	case nil:
		name = "None"
	case string:
		name = x
	default:
		store.ColFail("counted_uuid_type")
	}
	if strings.ContainsAny(name, `*?[]/\`) {
		store.ColFail("counted_uuid_glob_chars")
	}
	// The glob over every project folder is memoized for the collect run: the
	// counted tail asks it for every event of a session that has no row, which
	// cost thousands of stat calls (seconds) on every flush.
	if hit, ok := e.CtdGlobMemo[name]; ok {
		return hit, hit != ""
	}
	base := filepath.Join(e.ClaudeDir, "projects")
	if !colCtdExists(base) {
		return "", false
	}
	if e.CtdGlobMemo == nil {
		// Each project folder is listed once; a name then costs one map lookup
		// and a stat per folder that holds it (names are case-insensitive, as
		// the stat of <folder>/<name>.jsonl was).
		e.CtdProjIndex = map[string][]string{}
		for _, d := range colCtdGlobLevel([]string{base}, colCtdAny, true) {
			ents, err := quality.ColListDir(d)
			if err != nil {
				continue
			}
			for _, en := range ents {
				k := strings.ToLower(en.Name())
				if strings.HasSuffix(k, ".jsonl") {
					e.CtdProjIndex[k] = append(e.CtdProjIndex[k], d)
				}
			}
		}
		e.CtdGlobMemo = map[string]string{}
	}
	best, bestM := "", 0.0
	defer func() { e.CtdGlobMemo[name] = best }()
	for _, d := range e.CtdProjIndex[strings.ToLower(name+".jsonl")] {
		p := filepath.Join(d, name+".jsonl")
		st, err := os.Stat(p)
		if err != nil {
			continue // not a glob match
		}
		m := keepwarm.ColStatMtime(st)
		if best == "" || m > bestM {
			best, bestM = p, m
		}
	}
	return best, best != ""
}

// ---- proofs -----------------------------------------------------------------------

// ColCtdProof is _counted_file_proof's result; full=false is the
// {"mtime_ns", "file_size"} stand-in used only as an attempted source.
type ColCtdProof struct {
	size     int64
	sha      string
	Prefixes map[int64]string
	mtimeNS  int64
	full     bool
}

var errCtdChanged = errors.New("transcript changed while reading")

// ColCtdFileProof is _counted_file_proof(path, prefix_sizes); err is the OSError.
func ColCtdFileProof(path string, sizes []any) (*ColCtdProof, error) {
	before, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if before.IsDir() {
		return nil, errCtdChanged // open(dir) raises
	}
	stopSet := map[int64]bool{before.Size(): true}
	for _, n := range sizes {
		v := colCtdInt(n)
		if 0 < v && v <= before.Size() {
			stopSet[v] = true
		}
	}
	stops := make([]int64, 0, len(stopSet))
	for s := range stopSet {
		stops = append(stops, s)
	}
	sort.Slice(stops, func(a, b int) bool { return stops[a] < stops[b] })
	h := sha256.New()
	var offset int64
	prefixes := map[int64]string{}
	buf := make([]byte, 1<<20)
	for _, stop := range stops {
		for offset < stop {
			want := min(int64(len(buf)), stop-offset)
			n, _ := io.ReadFull(f, buf[:want])
			if n == 0 { // an empty read: the file shrank, or a read error
				return nil, errCtdChanged
			}
			h.Write(buf[:n])
			offset += int64(n)
		}
		prefixes[stop] = hex.EncodeToString(h.Sum(nil))
	}
	after, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if before.Size() != after.Size() || before.ModTime().UnixNano() != after.ModTime().UnixNano() {
		return nil, errCtdChanged
	}
	return &ColCtdProof{size: offset, sha: hex.EncodeToString(h.Sum(nil)), Prefixes: prefixes,
		mtimeNS: after.ModTime().UnixNano(), full: true}, nil
}

// colCtdPrefix is proof["prefixes"].get(size) (an unhashable size raises).
func colCtdPrefix(p *ColCtdProof, size any) (string, bool) {
	var k int64
	switch x := size.(type) {
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				return "", false
			}
			k = n
		} else {
			f := pyx.FloatOf(x)
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) >= 9.2e18 {
				return "", false
			}
			k = int64(f)
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) || math.Abs(x) >= 9.2e18 {
			return "", false
		}
		k = int64(x)
	case bool:
		if x {
			k = 1
		}
	case string:
		return "", false
	default:
		ColCtdRaise() // dict / list: TypeError (unhashable)
	}
	s, ok := p.Prefixes[k]
	return s, ok
}

// colCtdPrefixMatches is proof["prefixes"].get(size) == detail.get("file_sha256").
func colCtdPrefixMatches(p *ColCtdProof, size, sha any) bool {
	got, ok := colCtdPrefix(p, size)
	if !ok {
		return sha == nil
	}
	s, isStr := sha.(string)
	return isStr && s == got
}

// colCtdMarkIncomplete is _counted_mark_incomplete(conn, key, detail, proof).
func colCtdMarkIncomplete(db *platform.SqlDB, key string, detail pyx.JsonObj, proof *ColCtdProof) {
	d := ColCopyObj(detail)
	d = colCtdSet(d, "refresh_incomplete", true)
	d = colCtdSet(d, "attempted_version", ColCtdPricingVersion)
	var src any
	if proof != nil {
		src = []any{proof.mtimeNS, proof.size}
	}
	d = colCtdSet(d, "attempted_source", src)
	colCtdExec(db, "UPDATE counted_reread SET pricing_detail=? WHERE event_key=?", ColDumps(d), key)
}

// colCtdCanRelocate is counted_orphans.can_relocate(old, key, source, ts, tokens, proven).
func colCtdCanRelocate(old ColCtdRow, key, source string, ts any, tokens int64, proven bool) bool {
	return proven && old != nil && old["event_key"] == key && old["source"] == source &&
		!store.ColTruthy(old["session_uuid"]) && quality.ColCtdEqDB(old["event_ts"], ts) &&
		ColCtdIntOr0(old["tokens"]) == tokens && old["transcript_mtime"] == nil &&
		ColCtdIntOr0(old["turns_counted"]) == 0 && ColCtdIntOr0(old["reread_tokens"]) == 0 &&
		colCtdFloatOr0(old["reread_usd"]) == 0
}

// colCtdStoreScore is _counted_store_score(...).
func colCtdStoreScore(db *platform.SqlDB, key, source string, uuid, ts any, tokens int64, score colCtdScore, mtime float64,
	proof *ColCtdProof, old ColCtdRow, basis string, allowUnobserved bool, appendCheck func(ColCtdRow) bool,
	identityVerified bool) bool {
	detail := pyx.JsonObj{}
	if old != nil {
		detail = ColCtdRowDetail(old)
	}
	if colCtdCanRelocate(old, key, source, ts, tokens, identityVerified) {
		old = nil
	}
	if old != nil {
		var continuous bool
		if size := ColCtdGet(detail, "file_size"); size != nil {
			continuous = colCtdPrefixMatches(proof, size, ColCtdGet(detail, "file_sha256"))
		} else {
			same := score.turnsCounted == ColCtdIntOr0(old["turns_counted"]) &&
				score.rereadTokens == ColCtdIntOr0(old["reread_tokens"])
			if old["transcript_mtime"] == nil {
				continuous = identityVerified && same
			} else {
				continuous = (quality.ColCtdEqDB(old["transcript_mtime"], mtime) && same) ||
					(appendCheck != nil && appendCheck(old))
			}
		}
		identity := quality.ColCtdEqDB(old["source"], source) && quality.ColCtdEqDB(old["session_uuid"], uuid) &&
			quality.ColCtdEqDB(old["event_ts"], ts)
		previous := ColCtdIntOr0(old["turns_counted"]) != 0 || colCtdFloatOr0(old["oneshot_usd"]) != 0 ||
			store.ColTruthy(ColCtdGet(detail, "priced_oneshot_events")) ||
			store.ColTruthy(ColCtdGet(detail, "oneshot_unpriced_credit_tokens")) ||
			store.ColTruthy(ColCtdGet(detail, "oneshot_unpriced_debit_tokens"))
		if !continuous || !identity || ColCtdIntOr0(old["tokens"]) != tokens ||
			(!score.Observed && (!allowUnobserved || previous)) {
			colCtdMarkIncomplete(db, key, detail, proof)
			return false
		}
	}
	if !score.Observed && !allowUnobserved {
		return false
	}
	nd := pyx.JsonObj{}
	for i, k := range ColCtdCoverage {
		nd = append(nd, pyx.JsonKV{K: k, V: score.Cov[i]})
	}
	scope := score.scope
	if scope == "" {
		scope = "parent"
	}
	var agent any
	if score.hasAgent {
		agent = score.agent
	}
	var mb any
	if basis != "" {
		mb = basis
	}
	nd = append(nd,
		pyx.JsonKV{K: "oneshot_class_premium_usd", V: colCtdRound6(score.classPremium)},
		pyx.JsonKV{K: "reread_miss_turns", V: score.missTurns},
		pyx.JsonKV{K: "reread_miss_premium_usd", V: colCtdRound6(score.missPremium)},
		pyx.JsonKV{K: "version", V: ColCtdPricingVersion},
		pyx.JsonKV{K: "refresh_incomplete", V: false},
		pyx.JsonKV{K: "scope", V: scope},
		pyx.JsonKV{K: "resolved_agent", V: agent},
		pyx.JsonKV{K: "magnitude_basis", V: mb},
		pyx.JsonKV{K: "file_size", V: proof.size},
		pyx.JsonKV{K: "file_sha256", V: proof.sha})
	colCtdExec(db, "INSERT OR REPLACE INTO counted_reread (event_key,source,session_uuid,event_ts,"+
		"event_month,tokens,oneshot_usd,reread_tokens,reread_usd,turns_counted,"+
		"transcript_mtime,computed_at,pricing_detail) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
		key, source, ColBind(uuid), ColBind(ts), pyx.RuneHead(colCtdStrTS(ts), 7), tokens, colCtdRound6(score.oneshotUSD),
		score.rereadTokens, colCtdRound6(score.RereadUSD), score.turnsCounted, mtime,
		pyx.PtPyNowISO(time.Now()), ColDumps(nd))
	return true
}

// colCtdRound6 is round(x, 6) for a float.
func colCtdRound6(x float64) float64 { return pyx.RoundN(pyx.Fl(x), 6).Float() }

// ColCtdTables is PRICING_TIERS.get(_load_pricing_tier(), PRICING_TIERS["anthropic"]).
func ColCtdTables(e *store.ColEnv) dbcore.UpsPriceTables {
	s := keepwarm.ColCtxFor(e)
	t := s.Prices().Tier(s.Tier)
	if t == nil {
		store.ColFail("counted_no_pricing_tier")
	}
	return dbcore.UpsPriceTables{Models: t.Models, Lc: t.Lc}
}

// ---- _update_counted_cumulative ---------------------------------------------------------

type colCtdUpdStats struct {
	walked, rows, pending, unmeasured int
}

type colCtdTodo struct {
	mtime float64
	grp   *colCtdGroup
	path  string
}

// ColCountedUpdate is _update_counted_cumulative(conn, max_sessions,
// deadline_seconds, quiet): it returns stats["pending_sessions"].
// deadlineSeconds <= 0 is None (no deadline; orphan events are resolved
// against every transcript, as the full drain does).
func ColCountedUpdate(e *store.ColEnv, maxSessions int, deadlineSeconds float64) (pending int) {
	db := e.DB
	colCtdReconcile(e, db)
	st := &colCtdUpdStats{}
	colCtdGuard(func() { colCtdUpdate(e, db, maxSessions, deadlineSeconds, st) })
	return st.pending
}

func colCtdUpdate(e *store.ColEnv, db *platform.SqlDB, maxSessions int, deadline float64, st *colCtdUpdStats) {
	started := Monotonic(e)
	colCtdReprice(db)
	colCtdCommit(db) // the event grouping below reads transcripts' paths: not under the write lock
	events := ColCtdCandidates(db)
	mod := colCtdModFeatures(db)
	if len(events) == 0 {
		return
	}
	_, stored := ColCtdStoredRows(db)
	groups, direct := colCtdGroupEvents(e, db, events, deadline <= 0)
	tables := ColCtdTables(e)
	var todo []colCtdTodo
	for _, g := range groups.order {
		if g.none || g.uuid == "" {
			st.unmeasured += len(g.evs)
			continue
		}
		path, ok := ColCtdSessionPath(e, db, g.uuid)
		if !ok {
			for _, ev := range g.evs {
				if row, in := stored[ev.Key]; in {
					colCtdMarkIncomplete(db, ev.Key, ColCtdRowDetail(row), nil)
				}
			}
			st.unmeasured += len(g.evs)
			continue
		}
		pst, err := os.Stat(path)
		if err != nil {
			continue
		}
		fresh := true
		for _, ev := range g.evs {
			if !colCtdFreshEvent(stored, direct, ev.Key, path) {
				fresh = false
				break
			}
		}
		if !fresh {
			todo = append(todo, colCtdTodo{keepwarm.ColStatMtime(pst), g, path})
		}
	}
	st.pending = len(todo)
	sort.SliceStable(todo, func(a, b int) bool { // todo.sort(reverse=True)
		if todo[a].mtime != todo[b].mtime {
			return todo[a].mtime > todo[b].mtime
		}
		return todo[a].grp.uuid > todo[b].grp.uuid
	})
	// Commit before each transcript walk and after it, so hook writers never
	// wait for a walk (each session's rows stand on their own).
	colCtdCommit(db)
	for i, t := range todo {
		if i >= maxSessions {
			break
		}
		if deadline > 0 && Monotonic(e)-started > deadline {
			break
		}
		colCtdSession(e, db, t, stored, direct, mod, tables, st)
		colCtdCommit(db)
	}
	colCtdCommit(db)
	if !e.Quiet && st.rows > 0 {
		ColEnvPrint(e, fmt.Sprintf("[Token Optimizer] counted-cumulative: walked %d session(s), %d row(s), %d pending.",
			st.walked, st.rows, st.pending))
	}
}

// colCtdFreshEvent is fresh_event(key) of _update_counted_cumulative.
func colCtdFreshEvent(stored map[string]ColCtdRow, direct map[string]string, key, path string) bool {
	row, in := stored[key]
	if !in {
		return false
	}
	p := path
	if d, ok := direct[key]; ok {
		p = d
	}
	if colCtdNeedsResume(p) {
		return false
	}
	detail := ColCtdRowDetail(row)
	fst, err := os.Stat(p)
	if err != nil {
		ColCtdRaise() // the OSError leaves the pass
	}
	ns, size := fst.ModTime().UnixNano(), fst.Size()
	if store.ColTruthy(ColCtdGet(detail, "refresh_incomplete")) {
		return ColCtdJSONEqStr(ColCtdGet(detail, "attempted_version"), ColCtdPricingVersion) &&
			colCtdJSONEqPair(ColCtdGet(detail, "attempted_source"), ns, size)
	}
	return quality.ColCtdEqDB(row["transcript_mtime"], keepwarm.ColStatMtime(fst)) &&
		ColCtdJSONEqInt(ColCtdGet(detail, "file_size"), size) &&
		ColCtdJSONEqStr(ColCtdGet(detail, "version"), ColCtdPricingVersion)
}

// colCtdSession is one session of the todo loop.
func colCtdSession(e *store.ColEnv, db *platform.SqlDB, t colCtdTodo, stored map[string]ColCtdRow, direct map[string]string,
	mod map[string]colCtdModFeature, tables dbcore.UpsPriceTables, st *colCtdUpdStats) {
	path, evs := t.path, t.grp.evs
	var proof *ColCtdProof
	var turns []ColCtdTurn
	var compacts []int64
	walked := func() bool {
		var sizes []any
		for _, ev := range evs {
			if row, in := stored[ev.Key]; in {
				sizes = append(sizes, colCtdGetDef(ColCtdRowDetail(row), "file_size", int64(0)))
			}
		}
		p, err := ColCtdFileProof(path, sizes)
		if err != nil {
			return false
		}
		proof = p
		d := ColCtdWalk(path, false)
		turns, compacts = d.Turns, d.Compacts
		colCtdNeedsResume(path)
		now, err := os.Stat(path)
		if err != nil || now.ModTime().UnixNano() != proof.mtimeNS || now.Size() != proof.size {
			return false
		}
		return true
	}
	if !walked() {
		if proof == nil {
			if now, err := os.Stat(path); err == nil {
				proof = &ColCtdProof{mtimeNS: now.ModTime().UnixNano(), size: now.Size()}
			}
		}
		for _, ev := range evs {
			if row, in := stored[ev.Key]; in {
				colCtdMarkIncomplete(db, ev.Key, ColCtdRowDetail(row), proof)
			}
		}
		st.pending--
		return
	}
	var media []colCtdMedia
	mediaUsed := map[int]bool{}
	mediaDetails := map[int64]any{}
	var ids []any
	for _, ev := range evs {
		if strings.HasPrefix(ev.Key, "md:") {
			ids = append(ids, colCtdInt(ev.Key[3:]))
		}
	}
	if len(ids) > 0 {
		media = colCtdMediaResults(path)
		for c := 0; c < len(ids); c += 500 {
			part := ids[c:min(c+500, len(ids))]
			rows, err := db.Query("SELECT id, detail FROM savings_events WHERE id IN ("+ColCtdInClause(len(part))+")", part...)
			if err != nil {
				ColCtdRaise()
			}
			for _, r := range rows {
				id, ok := r[0].(int64)
				if !ok {
					store.ColFail("counted_event_id_type")
				}
				mediaDetails[id] = r[1]
			}
		}
	}
	evts := make([]ColCtdEvTS, len(evs))
	own := map[string]string{}
	for i, ev := range evs {
		evts[i] = ColCtdEvTS{ev.Key, ev.Ts}
		if p, ok := direct[ev.Key]; ok {
			own[ev.Key] = p
		}
	}
	scope := ColCtdNewScope(db, path, evts)
	scope.ApplyScope(own, path)
	proofs := map[string]*ColCtdProof{}
	sorted := append([]ColCtdEvent(nil), evs...)
	sort.SliceStable(sorted, func(a, b int) bool { return colCtdStrTS(sorted[a].Ts) < colCtdStrTS(sorted[b].Ts) })
	for _, ev := range sorted {
		key := ev.Key
		evDT, ok := ColCtdEventUTC(ev.Ts)
		if scope.Unresolved[key] {
			st.unmeasured++
			continue
		}
		row, isStored := stored[key]
		if !ok || len(turns) == 0 {
			if isStored {
				colCtdMarkIncomplete(db, key, ColCtdRowDetail(row), proof)
			}
			st.unmeasured++
			continue
		}
		md := strings.HasPrefix(key, "md:")
		basis := "metered"
		var tok int64
		if md {
			tok, basis = colCtdMediaNetTokens(media, mediaUsed, evDT, mediaDetails[colCtdInt(key[3:])])
		} else {
			tok = ColCtdIntOr0(ev.Tok)
		}
		evPath := path
		if p, in := direct[key]; in {
			evPath = p
		}
		before, err := os.Stat(evPath)
		if err != nil {
			ColCtdRaise()
		}
		evTurns, evCompacts, evScope := scope.TurnsFor(key, turns, compacts)
		score := ColCtdScoreDetail(evTurns, evCompacts, evDT, tok, tables, md)
		score.scope = evScope
		if _, in := direct[key]; in && evScope == "subagent" {
			score.agent, score.hasAgent = filepath.Base(evPath), true
		}
		if f, in := mod[key]; in {
			score = colCtdAdjustScore(f, evTurns, evDT, tok, tables, score)
		}
		var oldSize any = int64(0)
		if isStored {
			if v := colCtdGetDef(ColCtdRowDetail(row), "file_size", int64(0)); store.ColTruthy(v) {
				oldSize = v
			}
		}
		pk := strings.ToLower(evPath) + "|" + pyx.JsonDumps(oldSize, true, false) + "|" +
			strconv.FormatInt(before.ModTime().UnixNano(), 10) + "|" + strconv.FormatInt(before.Size(), 10)
		evProof, have := proofs[pk]
		if !have {
			p, err := ColCtdFileProof(evPath, []any{oldSize})
			if err != nil {
				ColCtdRaise() // OSError outside the walk's try
			}
			evProof = p
			proofs[pk] = p
		}
		evStat, err := os.Stat(evPath)
		if err != nil {
			ColCtdRaise()
		}
		colCtdNeedsResume(evPath)
		if before.ModTime().UnixNano() != evProof.mtimeNS || before.Size() != evProof.size ||
			evStat.ModTime().UnixNano() != evProof.mtimeNS || evStat.Size() != evProof.size {
			st.unmeasured++
			continue
		}
		var old ColCtdRow
		if isStored {
			old = row
		}
		check := func(o ColCtdRow) bool {
			return colCtdLegacyAppend(o, evTurns, evCompacts, evDT, tok, tables)
		}
		_, verified := direct[key]
		if !colCtdStoreScore(db, key, strings.SplitN(key, ":", 2)[0], t.grp.uuid, ev.Ts, tok, score,
			keepwarm.ColStatMtime(evStat), evProof, old, basis, true, check, verified) {
			st.unmeasured++
			continue
		}
		st.rows++
	}
	st.walked++
	st.pending--
	colCtdCommit(db)
}

// colCtdLegacyAppend is _counted_legacy_append_continuous(old, turns,
// compacts, ev_dt, tokens, tier_data).
func colCtdLegacyAppend(old ColCtdRow, turns []ColCtdTurn, compacts []int64, ev, tokens int64, tables dbcore.UpsPriceTables) bool {
	var f float64
	switch x := old["transcript_mtime"].(type) {
	case nil:
		return false
	case int64:
		f = float64(x)
	case float64:
		f = x
	default:
		store.ColFail("counted_mtime_type")
	}
	// datetime.fromtimestamp(f, timezone.utc): ValueError / OverflowError / OSError -> False
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 32536850399 {
		return false
	}
	ip, frac := math.Modf(f)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		us -= 1e6
		ip++
	}
	cutoff := int64(ip)*1_000_000 + int64(us)
	var pre []ColCtdTurn
	for _, t := range turns {
		if t.Us <= cutoff {
			pre = append(pre, t)
		}
	}
	if len(pre) == 0 || len(pre) >= len(turns) {
		return false
	}
	var pc []int64
	for _, c := range compacts {
		if c <= cutoff {
			pc = append(pc, c)
		}
	}
	s := ColCtdScoreDetail(pre, pc, ev, tokens, tables, false)
	if !s.Observed {
		return false
	}
	tc, st := colCtdIntConvOr0(old["turns_counted"])
	if st != CtdIntOK || s.turnsCounted != tc {
		return false
	}
	rt, st := colCtdIntConvOr0(old["reread_tokens"])
	return st == CtdIntOK && s.rereadTokens == rt
}

// colCtdIntConvOr0 is int(v or 0) with its exception reported.
func colCtdIntConvOr0(v any) (int64, int) {
	if !store.ColTruthy(v) {
		return 0, CtdIntOK
	}
	return ColCtdIntConv(v)
}
