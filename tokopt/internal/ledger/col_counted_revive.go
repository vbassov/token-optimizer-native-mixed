package ledger

// col_counted_revive.go (P5a, inspect added by P5b): first_read_revive.reconcile(conn,
// snapshot_dir) (first_read_revive.py:71-137), run before each counted pass,
// with first_read_outcomes.inspect (first_read_outcomes.py:29-127, only what
// decides "confirmed" or raises) over setup_attachment_counter.read_transcript
// (setup_attachment_counter.py:176-185).

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type colRevSession struct {
	uuid any    // session_log.session_uuid as stored
	str  string // str(uuid)
	path any    // jsonl_path as stored
}

func colCtdReconcile(e *store.ColEnv, db *platform.SqlDB) {
	path := filepath.Join(e.SnapDir, "diagnostics", "first_read_pending.jsonl")
	if !ColIsFile(path) {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return // OSError / UnicodeDecodeError: `except Exception` -> 0
	}
	var pending []pyx.JsonObj
	for _, line := range strings.SplitAfter(quality.ColUniversalNewlines(string(raw)), "\n") {
		if line == "" {
			continue
		}
		v, err := pyx.JsonLoads(line)
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			store.ColFail("counted_first_read_pending_json")
		}
		if o, ok := v.(pyx.JsonObj); ok && err == nil {
			pending = append(pending, o)
		}
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS first_read_confirmations (exposure_id TEXT PRIMARY KEY, event_id INTEGER NOT NULL)"); err != nil {
		return
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS first_read_confirmation_scopes (event_id INTEGER PRIMARY KEY, tool_id_hash TEXT NOT NULL)"); err != nil {
		return
	}
	doneRows, err := db.Query("SELECT exposure_id FROM first_read_confirmations")
	if err != nil {
		return
	}
	done := map[string]bool{}
	for _, r := range doneRows {
		if s, ok := r[0].(string); ok {
			done[s] = true
		}
	}
	sessRows, err := db.Query("SELECT DISTINCT session_uuid,jsonl_path FROM session_log WHERE session_uuid IS NOT NULL AND jsonl_path IS NOT NULL")
	if err != nil {
		return
	}
	sessions := map[string][]colRevSession{}
	for _, r := range sessRows {
		var s string
		switch x := r[0].(type) {
		case string:
			s = x
		case int64:
			s = strconv.FormatInt(x, 10)
		default:
			store.ColFail("counted_first_read_uuid_type")
		}
		h := ColCtdSHA(s)
		sessions[h] = append(sessions[h], colRevSession{r[0], s, r[1]})
	}
	for _, row := range pending {
		ident := ColCtdGet(row, "exposure_id")
		k := ColOr(ColCtdGet(row, "parent_session_id"), ColCtdGet(row, "session_id"))
		var matches []colRevSession
		switch x := k.(type) {
		case string:
			matches = sessions[x]
		case pyx.JsonObj, []any:
			return // unhashable key: TypeError -> 0
		}
		if !store.ColTruthy(ident) {
			continue
		}
		id, isStr := ident.(string)
		if !isStr {
			store.ColFail("counted_first_read_ident_type")
		}
		if done[id] || len(matches) != 1 {
			continue
		}
		switch colRevConfirm(db, row, id, matches[0]) {
		case colRevNext:
			continue
		case colRevWritten:
			done[id] = true
		case colRevAbort:
			return
		}
	}
}

const (
	colRevNext    = iota // the row's `except (OSError, ValueError, TypeError, KeyError): continue`
	colRevWritten        // confirmed and recorded
	colRevAbort          // reconcile's outer `except Exception`: return 0
)

// colRevConfirm is the per-row body of reconcile (lines 101-127).
func colRevConfirm(db *platform.SqlDB, row pyx.JsonObj, ident string, m colRevSession) int {
	transcript, ok := m.path.(string)
	if !ok {
		store.ColFail("counted_first_read_path_type")
	}
	sid := ColCtdGet(row, "session_id")
	sidStr, sidIsStr := sid.(string)
	subagent := !(sidIsStr && sidStr == ColCtdSHA(m.str))
	if subagent {
		var cands []string
		for _, p := range colCtdSubagentFiles(transcript) {
			stem := filepath.Base(ColCtdWithoutSuffix(p))
			if strings.HasPrefix(stem, "agent-") && sidIsStr && ColCtdSHA(stem[6:]) == sidStr {
				cands = append(cands, p)
			}
		}
		if len(cands) != 1 {
			return colRevNext
		}
		transcript = cands[0]
	}
	ov, okO := colRevKey(row, "original_tokens")
	cv, okC := colRevKey(row, "compressed_tokens")
	if !okO {
		return colRevNext
	}
	original, st := ColCtdIntConv(ov)
	if st != CtdIntOK || !okC {
		return colRevNext
	}
	compressed, st := ColCtdIntConv(cv)
	if st != CtdIntOK {
		return colRevNext
	}
	tsv, okT := colRevKey(row, "timestamp_local")
	ts, tsIsStr := tsv.(string)
	if !okT || !tsIsStr {
		return colRevNext
	}
	if _, valid := ColTailISO(ts); !valid {
		return colRevNext
	}
	if original <= compressed || compressed <= 0 {
		return colRevNext
	}
	confirmed, status := colRevInspect(transcript, row)
	switch status {
	case colRevAbort:
		return colRevAbort
	case colRevNext:
		return colRevNext
	}
	if !confirmed {
		return colRevNext
	}
	lang, okL := colRevKey(row, "language")
	band, okB := colRevKey(row, "band")
	if !okL || !okB {
		store.ColFail("counted_first_read_row_keys") // KeyError after SAVEPOINT leaves it open
	}
	ls, ok1 := pyx.StrScalar(lang)
	bs, ok2 := pyx.StrScalar(band)
	if !ok1 || !ok2 {
		store.ColFail("counted_first_read_label_type")
	}
	tid, _ := colRevKey(row, "tool_use_id") // inspect confirmed it is a str
	abort := func() int {
		_, _ = db.Exec("ROLLBACK TO first_read_confirmation")
		_, _ = db.Exec("RELEASE first_read_confirmation")
		return colRevAbort
	}
	if _, err := db.Exec("SAVEPOINT first_read_confirmation"); err != nil {
		return abort()
	}
	detail := "repromoted target outline; quality not verified"
	if subagent {
		detail += "; subagent"
	}
	n, err := db.Exec("INSERT INTO compression_events(timestamp,session_id,session_uuid,feature,command_pattern,original_tokens,compressed_tokens,compression_ratio,quality_preserved,verified,detail,model,tier) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		ts, m.uuid, m.uuid, "first_read_skeleton", ls+"|"+bs, original, compressed,
		1-float64(compressed)/float64(original), 0, 1, detail, "unknown", "measured")
	if err != nil || n != 1 {
		return abort()
	}
	eventID := db.C.LastInsertRowID()
	rn, err := db.Exec("INSERT INTO first_read_confirmations(exposure_id,event_id) VALUES(?,?)", ident, eventID)
	if err != nil {
		return abort()
	}
	if subagent {
		if _, err := db.Exec("INSERT INTO first_read_confirmation_scopes(event_id,tool_id_hash) VALUES(?,?)", eventID, tid); err != nil {
			return abort()
		}
	}
	stored, err := db.QueryRow("SELECT original_tokens,compressed_tokens,tier FROM compression_events WHERE id=?", eventID)
	if err != nil || rn != 1 || stored == nil || !quality.ColCtdEqDB(stored[0], original) || !quality.ColCtdEqDB(stored[1], compressed) ||
		!quality.ColCtdEqDB(stored[2], "measured") {
		return abort()
	}
	if _, err := db.Exec("RELEASE first_read_confirmation"); err != nil {
		return abort()
	}
	return colRevWritten
}

func colRevKey(o pyx.JsonObj, k string) (any, bool) {
	for _, kv := range o {
		if kv.K == k {
			return kv.V, true
		}
	}
	return nil, false
}

// ColRevHashable: a json.loads value usable as a set member / dict key.
func ColRevHashable(v any) bool {
	switch v.(type) {
	case pyx.JsonObj, []any:
		return false
	}
	return true
}

// colRevHashEq is `_hash(v) == token` for a truthy v.
func colRevHashEq(v any, token string) bool {
	s, ok := pyx.StrScalar(v)
	if !ok {
		return false // str() of a container never hashes to a pending row's token
	}
	return ColCtdSHA(s) == token
}

// colRevContains is `needle in str(v)`; for the ASCII needles used here a
// container's repr holds the needle exactly when one of its strings does.
func colRevContains(v any, needle string) bool {
	switch x := v.(type) {
	case pyx.JsonObj:
		for _, kv := range x {
			if strings.Contains(kv.K, needle) || colRevContains(kv.V, needle) {
				return true
			}
		}
		return false
	case []any:
		for _, el := range x {
			if colRevContains(el, needle) {
				return true
			}
		}
		return false
	}
	s, _ := pyx.StrScalar(v)
	return strings.Contains(s, needle)
}

func colRevStrOrEmpty(v any) any {
	if !store.ColTruthy(v) {
		return ""
	}
	return v
}

// colRevBlocks is first_read_outcomes._blocks(row).
func colRevBlocks(row pyx.JsonObj) []any {
	msg := ColOr(ColCtdGet(row, "message"), pyx.JsonObj{})
	m, ok := msg.(pyx.JsonObj)
	if !ok {
		return nil
	}
	l, _ := ColCtdGet(m, "content").([]any)
	return l
}

// ColRevDict is `(row.get(k) or {})` used with .get: ok=false is the
// AttributeError of a truthy non-dict.
func ColRevDict(v any) (pyx.JsonObj, bool) {
	if !store.ColTruthy(v) {
		return pyx.JsonObj{}, true
	}
	o, ok := v.(pyx.JsonObj)
	return o, ok
}

// ColRevLines is setup_attachment_counter.read_transcript's line split
// (text mode, universal newlines, errors="replace").
func ColRevLines(raw []byte) [][]byte {
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	raw = bytes.ReplaceAll(raw, []byte("\r"), []byte("\n"))
	return bytes.SplitAfter(raw, []byte("\n"))
}

// colRevInspect is inspect(read_transcript(path), exposure)["confirmed"]
// (window 10). status: colRevNext for an OSError / TypeError (the row is
// skipped), colRevAbort for an AttributeError (reconcile returns).
func colRevInspect(path string, exposure pyx.JsonObj) (confirmed bool, status int) {
	const window = 10
	tokenV := ColCtdGet(exposure, "tool_use_id")
	arm, _ := ColCtdGet(exposure, "arm").(string)
	if !store.ColTruthy(tokenV) || (arm != "map" && arm != "no_map" && arm != "legacy_skeleton") {
		return false, colRevWritten
	}
	token, isStr := tokenV.(string)
	if !isStr {
		return false, colRevWritten // _hash(...) == <non-str> never holds
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, colRevNext
	}
	started, readOK, delivered := false, false, false
	turns := 0
	seenMessages := map[string]bool{}
	var sm pyx.SurMasker
	// hashEq is colRevHashEq; _hash encodes str(id) with errors="replace",
	// which turns a lone surrogate into "?".
	hashEq := func(v any) bool {
		if s, ok := v.(string); ok && sm.Leaked(s) {
			return ColCtdSHA(pyx.SurMaskReplace(s, "?")) == token
		}
		return colRevHashEq(v, token)
	}
	for _, line := range ColRevLines(raw) {
		if len(line) == 0 {
			continue
		}
		if !started && !(bytes.Contains(line, []byte(`\u`)) ||
			bytes.Contains(line, []byte("tool_use")) && bytes.Contains(line, []byte("Read"))) {
			continue // cannot hold a Read tool_use block
		}
		v, jerr := sm.Loads(pyx.CmDecodeUTF8Replace(line))
		if errors.Is(jerr, pyx.ErrPyJSONUnsure) {
			store.ColFail("counted_first_read_transcript_json")
		}
		row, ok := v.(pyx.JsonObj)
		if jerr != nil || !ok {
			continue
		}
		typ := ColCtdGet(row, "type")
		blocks := colRevBlocks(row)
		exposureTurn := false
		if !started {
			for _, b := range blocks {
				bo, ok := b.(pyx.JsonObj)
				if ok && ColCtdJSONEqStr(ColCtdGet(bo, "type"), "tool_use") && ColCtdJSONEqStr(ColCtdGet(bo, "name"), "Read") &&
					store.ColTruthy(ColCtdGet(bo, "id")) && hashEq(ColCtdGet(bo, "id")) {
					started = true
					break
				}
			}
			if !started {
				continue
			}
			exposureTurn = true
		} else if ColCtdJSONEqStr(typ, "assistant") {
			msg, ok := ColRevDict(ColCtdGet(row, "message"))
			if !ok {
				return false, colRevAbort
			}
			mid := ColOr(ColCtdGet(msg, "id"), ColCtdGet(row, "uuid"))
			if !ColRevHashable(mid) {
				return false, colRevNext
			}
			key := ColRevSetKey(mid)
			if mid == nil || !seenMessages[key] {
				turns++
				if mid != nil {
					seenMessages[key] = true
				}
			}
			if turns > window {
				break
			}
		}
		if ColCtdJSONEqStr(typ, "attachment") {
			a, ok := ColRevDict(ColCtdGet(row, "attachment"))
			if !ok {
				return false, colRevAbort
			}
			if tu := ColCtdGet(a, "toolUseID"); store.ColTruthy(tu) && hashEq(tu) {
				needle := "[Token Optimizer] Periphery skeletons"
				if arm == "legacy_skeleton" {
					needle = "large-file first read served as"
				}
				c, s := colRevStrOrEmpty(ColCtdGet(a, "content")), colRevStrOrEmpty(ColCtdGet(a, "stdout"))
				cs, ok1 := pyx.StrScalar(c)
				ss, ok2 := pyx.StrScalar(s)
				if ok1 && ok2 {
					delivered = delivered || strings.Contains(cs+ss, needle)
				} else {
					delivered = delivered || colRevContains(c, needle) || colRevContains(s, needle)
				}
			}
		}
		if ColCtdJSONEqStr(typ, "user") {
			if _, ok := ColRevDict(ColCtdGet(row, "message")); !ok {
				return false, colRevAbort
			}
		}
		for _, b := range blocks {
			bo, ok := b.(pyx.JsonObj)
			if !ok {
				continue
			}
			if ColCtdJSONEqStr(ColCtdGet(bo, "type"), "tool_result") {
				tid := ColCtdGet(bo, "tool_use_id")
				if store.ColTruthy(tid) && ColRevHashable(tid) && hashEq(tid) {
					if arm == "legacy_skeleton" {
						readOK = readOK || colRevContains(colRevStrOrEmpty(ColCtdGet(bo, "content")), "large-file first read served as")
					} else {
						iv, isBool := ColCtdGet(bo, "is_error").(bool)
						readOK = readOK || (isBool && !iv)
					}
				}
				if !ColRevHashable(tid) {
					return false, colRevNext // `tid in tests`: unhashable
				}
			}
			if exposureTurn || !ColCtdJSONEqStr(ColCtdGet(bo, "type"), "tool_use") || !store.ColTruthy(ColCtdGet(bo, "id")) {
				continue
			}
			if !ColRevHashable(ColCtdGet(bo, "id")) {
				return false, colRevNext // `tid in seen_tools`: unhashable
			}
		}
	}
	return readOK && (arm == "no_map" || delivered), colRevWritten
}

// ColRevSetKey is a set-membership key for a hashable json.loads value
// (1 == 1.0 == True as in Python).
func ColRevSetKey(v any) string {
	switch x := v.(type) {
	case string:
		return "s" + x
	case bool:
		if x {
			return "n1"
		}
		return "n0"
	}
	s, _ := pyx.StrScalar(v)
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return "n" + strconv.FormatFloat(f, 'g', -1, 64)
	}
	return "n" + s
}
