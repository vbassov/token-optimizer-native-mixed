//go:build windows

package desktop

// dk_mod_clean_windows.go: mod_compaction_booking.record (clean,
// clean-first): _record_verified with _boundary, then _observe and
// _existing_receipt. The local timestamps both writes need are computed
// before the first write, so a hand-off never follows one (the
// CREATE TABLE IF NOT EXISTS statements aside, which Python repeats as
// no-ops).

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dkModCreateReceipts = "CREATE TABLE IF NOT EXISTS mod_action_receipts " +
		"(action_id TEXT PRIMARY KEY, session_uuid TEXT NOT NULL, compaction_id TEXT NOT NULL, " +
		"compression_event_id INTEGER NOT NULL, cost_event_id INTEGER NOT NULL, action TEXT NOT NULL, ttl_kind TEXT, " +
		"UNIQUE(session_uuid, compaction_id))"
	dkModCreateObs = "CREATE TABLE IF NOT EXISTS mod_action_observations " +
		"(action_id TEXT PRIMARY KEY, session_uuid TEXT NOT NULL, action TEXT NOT NULL, " +
		"timestamp TEXT NOT NULL, reason TEXT NOT NULL)"
	dkModOldReceipts = "SELECT action_id, session_uuid, compaction_id, action FROM mod_action_receipts " +
		"WHERE action_id = ? OR (session_uuid = ? AND compaction_id = ?)"
	dkModExistingCredit = "SELECT 1 FROM savings_events WHERE (session_uuid=? OR session_id=?) " +
		"AND event_type != 'mod_compaction_cost' AND (detail LIKE ? OR " +
		"(instr(lower(coalesce(detail,'')), 'compaction_id=')=0 AND " +
		"(lower(coalesce(event_type,'')) LIKE '%compact%' OR lower(coalesce(detail,'')) LIKE '%compact%'))) " +
		"UNION ALL SELECT 1 FROM compression_events WHERE (session_uuid=? OR session_id=?) " +
		"AND feature NOT IN ('mod_clean','mod_clean_first') AND (detail LIKE ? OR " +
		"(instr(lower(coalesce(detail,'')), 'compaction_id=')=0 AND " +
		"(lower(coalesce(feature,'')) LIKE '%compact%' OR lower(coalesce(detail,'')) LIKE '%compact%'))) LIMIT 1"
	dkModInsertCompression = "INSERT INTO compression_events(timestamp,session_id,session_uuid,feature,command_pattern," +
		"original_tokens,compressed_tokens,compression_ratio,quality_preserved,verified,detail,model,tier) " +
		"VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)"
	dkModInsertCost = "INSERT INTO savings_events(timestamp,event_type,tokens_saved,cost_saved_usd,session_id," +
		"session_uuid,detail,model,unjoinable) VALUES(?,?,?,?,?,?,?,?,?)"
	dkModInsertReceipt = "INSERT INTO mod_action_receipts(action_id,session_uuid,compaction_id,compression_event_id,cost_event_id,action,ttl_kind) " +
		"VALUES(?,?,?,?,?,?,?)"
	dkModInsertObs = "INSERT OR IGNORE INTO mod_action_observations(action_id,session_uuid,action,timestamp,reason) " +
		"VALUES(?,?,?,?,?)"
)

// dkModObs is what _observe(facade, event, reason) needs; ok=false: it
// returns False before touching the database.
type dkModObs struct {
	ok                       bool
	ident, uuid, action, iso string
}

func observeInfo(c *keepwarm.DkModCtx, ev pyx.Dict) (o dkModObs) {
	defer platform.SwallowAs[dbcore.DkModExc]() // except Exception: return False
	tv, has := pyx.DictGet(ev, "timestamp")
	if !has {
		return dkModObs{}
	}
	stamp := keepwarm.DkModFloat(tv)
	sid, ok1 := dkModID(pyx.DictGetOr(ev, "session_id", nil))
	ident, ok2 := dkModID(pyx.DictGetOr(ev, "action_id", nil))
	action, _ := pyx.DictGetOr(ev, "action", nil).(string)
	if !ok1 || !ok2 || (action != "clean" && action != "clean-first") || !keepwarm.DkModFinite64(stamp) || stamp <= 0 {
		return dkModObs{}
	}
	uuid := pyx.ExtractSessionUUID(sid)
	if uuid == "" {
		return dkModObs{}
	}
	return dkModObs{ok: true, ident: ident, uuid: uuid, action: action, iso: dkModLocalISO(stamp)}
}

// observe is _observe(facade, event, reason).
func observe(c *keepwarm.DkModCtx, o dkModObs, reason string) bool {
	if !o.ok {
		return false
	}
	if ensureReady(c) != "" {
		return false // _init_trends_db raised: except Exception
	}
	db, err := store.ColConnectTrendsErr(c.E.TrendsPath)
	if err != nil {
		return false
	}
	defer db.Close()
	if _, err := db.Exec(dkModCreateObs); err != nil {
		return false
	}
	n, err := db.Exec(dkModInsertObs, o.ident, o.uuid, o.action, o.iso, reason)
	if err != nil || db.Commit() != nil {
		return false
	}
	row, err := db.QueryRow("SELECT session_uuid,action FROM mod_action_observations WHERE action_id=?", o.ident)
	if err != nil {
		return false
	}
	return n == 1 || (len(row) == 2 && keepwarm.DkModStrIs(row[0], o.uuid) && keepwarm.DkModStrIs(row[1], o.action))
}

// dkModBoundary is one (compaction uuid, epoch, preceding model) of _boundary.
type dkModBoundary struct {
	rid   string
	stamp float64
	model any
}

// boundary is _boundary(facade, event, sid, compact_id) (nil: None).
// verified: _record_verified, where an undecodable transcript hands off
// (which line raises first depends on the decoder's chunks); else
// _existing_receipt, where any exception means None.
func boundary(c *keepwarm.DkModCtx, ev pyx.Dict, sid string, compactID any, verified bool) *dkModBoundary {
	tpv, has := pyx.DictGet(ev, "transcript_path")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	tp, isS := tpv.(string)
	if !isS {
		keepwarm.DkModRaise("TypeError")
	}
	p := keepwarm.DkModTranscriptPath(tp)
	if p.Name != sid+".jsonl" || platform.IsSymlink(p.Str) {
		return nil
	}
	st, err := os.Stat(p.Str)
	if err != nil {
		keepwarm.DkModRaiseOS(err, false)
	}
	if st.Size() > dkModMaxTranscript {
		return nil
	}
	tv, has := pyx.DictGet(ev, "timestamp")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	sv := tv
	if v, has := pyx.DictGet(ev, "started_at"); has {
		sv = v
	}
	started := keepwarm.DkModFloat(sv)
	finished := keepwarm.DkModFloat(tv)
	if !keepwarm.DkModFinite64(started) || !keepwarm.DkModFinite64(finished) || started > finished {
		return nil
	}
	data, err := os.ReadFile(p.Str)
	if err != nil {
		keepwarm.DkModRaiseOS(err, false)
	}
	if !utf8.Valid(data) {
		// The decoder raises on the chunk holding the first bad byte; the
		// complete lines before it may be scanned first. Only one of them
		// raising AttributeError (a truthy non-dict compactMetadata) makes the
		// outcome depend on the chunk size; otherwise it is UnicodeDecodeError.
		if verified && dkModScanRaises(func() { scanBoundaries(c, dkModCompleteLines(data), sid, compactID, started, finished) }) {
			pyx.Fail("a transcript that is not UTF-8 after a line that raises AttributeError (depends on the decoder's chunk size)")
		}
		keepwarm.DkModRaise("UnicodeDecodeError")
	}
	found := scanBoundaries(c, keepwarm.DkModTextLines(string(data)), sid, compactID, started, finished)
	if len(found) == 1 {
		return &found[0]
	}
	return nil
}

// dkModCompleteLines is the text of every line terminated before the first
// byte that is not UTF-8: the most Python's chunked decoder can have read
// before it raises (which of them it did read depends on the chunk size).
func dkModCompleteLines(data []byte) []string {
	i := 0
	for i < len(data) {
		r, n := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && n <= 1 {
			break
		}
		i += n
	}
	cut := bytes.LastIndexAny(data[:i], "\r\n")
	if cut < 0 {
		return nil
	}
	return keepwarm.DkModTextLines(string(data[:cut+1]))
}

// dkModScanRaises reports whether fn raises a Python exception (dbcore.DkModExc).
func dkModScanRaises(fn func()) bool { return keepwarm.DkModTry(fn) != "" }

// scanBoundaries is _boundary's line loop.
func scanBoundaries(c *keepwarm.DkModCtx, lines []string, sid string, compactID any, started, finished float64) []dkModBoundary {
	var found []dkModBoundary
	var lastModel any
	for _, line := range lines {
		if !strings.Contains(line, "compact_boundary") && !strings.Contains(line, `"assistant"`) {
			continue
		}
		// quality.ColTSLoads: a huge int is the ValueError the loop skips.
		v, jerr := quality.ColTSLoads(line)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.Fail("transcript JSON nested deeper than this port reads")
		}
		row, isD := v.(pyx.Dict)
		if jerr != nil || !isD || pyx.PtQTruthy(pyx.DictGetOr(row, "isSidechain", nil)) {
			continue
		}
		if keepwarm.DkModStrIs(pyx.DictGetOr(row, "type", nil), "assistant") {
			if msg, isM := pyx.DictGetOr(row, "message", nil).(pyx.Dict); isM {
				lastModel = keepwarm.DkModOr(pyx.DictGetOr(msg, "model", nil), lastModel)
			}
		}
		if !keepwarm.DkModStrIs(pyx.DictGetOr(row, "type", nil), "system") || !keepwarm.DkModStrIs(pyx.DictGetOr(row, "subtype", nil), "compact_boundary") ||
			!keepwarm.DkModStrIs(pyx.DictGetOr(row, "sessionId", nil), sid) {
			continue
		}
		var meta pyx.Dict
		if m := pyx.DictGetOr(row, "compactMetadata", nil); pyx.PtQTruthy(m) {
			mo, isO := m.(pyx.Dict)
			if !isO {
				keepwarm.DkModRaise("AttributeError")
			}
			meta = mo
		}
		if !keepwarm.DkModStrIs(pyx.DictGetOr(meta, "trigger", nil), "manual") {
			continue
		}
		stamp := quality.KeepwarmEpoch(c.E.Env, pyx.DictGetOr(row, "timestamp", nil))
		rid, isS := pyx.DictGetOr(row, "uuid", nil).(string)
		if isS && dkModIDRe().MatchString(rid) && (!pyx.PtQTruthy(compactID) || keepwarm.DkModEq(rid, compactID)) &&
			stamp != nil && started-1 <= *stamp && *stamp <= finished+120 {
			if quality.ColTSHasSurrogate(lastModel) {
				pyx.Fail("a lone surrogate escape in the model before the boundary")
			}
			found = append(found, dkModBoundary{rid: rid, stamp: *stamp, model: lastModel})
		}
	}
	return found
}

// dkModBindValue is a JSON value as sqlite3 binds it (containers hand off:
// the binding error's class differs across Python versions).
func dkModBindValue(v any) any {
	switch x := v.(type) {
	case nil, string, bool, float64:
		return x
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, ok := keepwarm.DkModPyInt(x)
			if !ok {
				pyx.Fail("int bind")
			}
			return n
		}
		return pyx.FloatOf(x)
	}
	pyx.Fail("a container bound as a SQL parameter")
	return nil
}

// cleanVerified is _record_verified(facade, event).
func cleanVerified(c *keepwarm.DkModCtx, ev pyx.Dict) (res pyx.Dict) {
	defer dkModCatch(&res)
	action, _ := pyx.DictGetOr(ev, "action", nil).(string)
	sid, ok1 := dkModID(pyx.DictGetOr(ev, "session_id", nil))
	ident, ok2 := dkModID(pyx.DictGetOr(ev, "action_id", nil))
	cidV := pyx.DictGetOr(ev, "compaction_id", nil)
	if _, ok3 := dkModID(cidV); !ok1 || !ok2 || (cidV != nil && !ok3) {
		return dkModFail("invalid-identity")
	}
	uuid := pyx.ExtractSessionUUID(sid)
	if uuid == "" {
		return dkModFail("session-unjoinable")
	}
	bv, has := pyx.DictGet(ev, "before_tokens")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	av, has := pyx.DictGet(ev, "after_tokens")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	before, okB := keepwarm.DkModPyInt(bv)
	after, okA := keepwarm.DkModPyInt(av)
	if !okB || !okA || !(0 <= after && after < before) {
		return dkModFail("invalid-token-delta")
	}
	uv, has := pyx.DictGet(ev, "usage")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	usage, isD := uv.(pyx.Dict)
	var u [4]int64
	valid := isD
	for i, k := range dkModUsageKeys {
		if !valid {
			break
		}
		n, isInt := keepwarm.DkModPyInt(pyx.DictGetOr(usage, k, nil))
		if !isInt || n < 0 {
			valid = false
		}
		u[i] = n
	}
	if !valid {
		return dkModFail("usage-unavailable")
	}
	ttl := pyx.DictGetOr(ev, "ttl_kind", nil)
	creation := u[3]
	is1h, is5m := keepwarm.DkModStrIs(ttl, "1h"), keepwarm.DkModStrIs(ttl, "5m")
	if (creation != 0 || action == "clean-first") && !is1h && !is5m {
		return dkModFail("cache-write-class-unavailable")
	}
	b := boundary(c, ev, sid, cidV, true)
	if b == nil {
		return dkModFail("manual-boundary-unverified")
	}
	model := keepwarm.DkModOr(pyx.DictGetOr(ev, "model", nil), b.model)
	if !c.IsPriced(model) {
		return dkModFail("model-unpriced")
	}
	costV := pyx.DictGetOr(ev, "cost_usd", nil)
	var cost float64
	costInt, isInt := keepwarm.DkModPyInt(costV)
	switch x := costV.(type) {
	case bool:
		return dkModFail("cost-unavailable")
	case float64:
		cost = x
	case json.Number:
		if isInt {
			cost = float64(costInt)
		} else {
			cost = pyx.FloatOf(x)
		}
	default:
		return dkModFail("cost-unavailable")
	}
	if !keepwarm.DkModFinite64(cost) || cost < 0 || (cost == 0 && (u[0] != 0 || u[1] != 0 || u[2] != 0 || u[3] != 0)) {
		return dkModFail("cost-unavailable")
	}
	var cc1h, cc5m int64
	if is1h {
		cc1h = creation
	}
	if is5m {
		cc5m = creation
	}
	expected := c.Cost(model, u[0], u[1], u[2], creation, cc1h, cc5m)
	if !keepwarm.DkModFinite64(expected) || math.Abs(cost-expected) > max(0.00001, expected*0.01) {
		return dkModFail("cost-mismatch")
	}

	// Settled before the first write: the row values that could hand off.
	stamp := dkModLocalISO(b.stamp)
	ttlBind := dkModBindValue(ttl)
	ms, _ := model.(string) // priced: a str
	var negCost any = -cost
	if isInt {
		negCost = -costInt
	}
	feature := "mod_clean"
	if action == "clean-first" {
		feature = "mod_clean_first"
	}
	marker := "compaction_id=" + b.rid
	detail := "from the Claude Code mod; compaction cost from engine session cost delta; " + marker

	db := connect(c)
	defer dkModGuard(db)
	dkModExec(db, dkModCreateReceipts)
	dkModExec(db, dkModCreateObs)
	keepwarm.DkModDB(db.Commit())
	keepwarm.DkModDB(db.Begin("BEGIN IMMEDIATE"))
	observed := dkModQuery(db, "SELECT session_uuid, action FROM mod_action_observations WHERE action_id=?", ident)
	if len(observed) > 0 && !(len(observed[0]) == 2 && keepwarm.DkModStrIs(observed[0][0], uuid) && keepwarm.DkModStrIs(observed[0][1], action)) {
		keepwarm.DkModDB(db.Rollback())
		return dkModFail("identity-conflict")
	}
	old := dkModQuery(db, dkModOldReceipts, ident, uuid, b.rid)
	if len(old) > 0 {
		keepwarm.DkModDB(db.Rollback())
		for _, r := range old {
			if keepwarm.DkModStrIs(r[0], ident) && !keepwarm.DkModStrIs(r[3], action) {
				return dkModFail("identity-conflict")
			}
		}
		for _, r := range old {
			if !keepwarm.DkModStrIs(r[1], uuid) || !keepwarm.DkModStrIs(r[2], b.rid) {
				return dkModFail("identity-conflict")
			}
		}
		if _, isB := old[0][0].([]byte); isB {
			pyx.Fail("a blob action_id")
		}
		return pyx.Dict{{K: "ok", V: true}, {K: "duplicate", V: true}, {K: "canonical_action_id", V: old[0][0]}}
	}
	existing := dkModQuery(db, dkModExistingCredit, uuid, sid, "%"+marker+"%", uuid, sid, "%"+marker+"%")
	compressionID := int64(0) // no compression row when an older credit takes precedence
	if len(existing) == 0 {
		if dkModExec(db, dkModInsertCompression, stamp, sid, uuid, feature, "manual-compaction", before, after,
			float64(after)/float64(before), 0, 1, detail, ms, "measured") != 1 {
			keepwarm.DkModRaise("ValueError")
		}
		compressionID = db.C.LastInsertRowID()
	}
	if dkModExec(db, dkModInsertCost, stamp, "mod_compaction_cost", 0, negCost, sid, uuid, detail, ms, 0) != 1 {
		keepwarm.DkModRaise("ValueError")
	}
	costID := db.C.LastInsertRowID()
	if dkModExec(db, dkModInsertReceipt, ident, uuid, b.rid, compressionID, costID, action, ttlBind) != 1 {
		keepwarm.DkModRaise("ValueError")
	}
	keepwarm.DkModDB(db.Commit())
	removed := before - after
	if len(existing) > 0 {
		removed = 0
	}
	out := pyx.Dict{{K: "ok", V: true}, {K: "duplicate", V: false}, {K: "removed_tokens", V: removed}, {K: "cost_usd", V: costV}}
	if len(existing) > 0 {
		out = append(out, pyx.DictItem{K: "reason", V: "existing-compaction-credit"})
	}
	return out
}

// existingReceipt is _existing_receipt(facade, event) (nil: None).
func existingReceipt(c *keepwarm.DkModCtx, ev pyx.Dict) (canon any) {
	defer platform.SwallowAs[dbcore.DkModExc]() // except Exception: return None
	sid, isS := pyx.DictGetOr(ev, "session_id", nil).(string)
	if !isS {
		return nil // KeyError, (None, False) or AttributeError: None either way
	}
	uuid := pyx.ExtractSessionUUID(sid)
	if uuid == "" {
		return nil
	}
	b := boundary(c, ev, sid, pyx.DictGetOr(ev, "compaction_id", nil), false)
	if b == nil {
		return nil
	}
	db, ok := platform.SQLConnectRO(c.E.TrendsPath, time.Second)
	if !ok {
		return nil
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT action_id FROM mod_action_receipts WHERE session_uuid=? AND compaction_id=?", uuid, b.rid)
	if err != nil || row == nil {
		return nil
	}
	if _, isB := row[0].([]byte); isB {
		pyx.Fail("a blob action_id")
	}
	return row[0]
}

var dkModObservedReasons = []string{"invalid-token-delta", "existing-compaction-credit", "usage-unavailable",
	"cost-unavailable", "cost-mismatch", "cache-write-class-unavailable", "model-unpriced",
	"manual-boundary-unverified", "receipt-unavailable"}

// clean is mod_compaction_booking.record(facade, event).
func clean(c *keepwarm.DkModCtx, ev pyx.Dict) pyx.Dict {
	obs := observeInfo(c, ev)
	result := cleanVerified(c, ev)
	ok := pyx.DictGetOr(result, "ok", nil) == true
	if ok && pyx.PtQTruthy(pyx.DictGetOr(result, "duplicate", nil)) {
		if keepwarm.DkModEq(pyx.DictGetOr(result, "canonical_action_id", nil), pyx.DictGetOr(ev, "action_id", nil)) && !observe(c, obs, "verified") {
			return dkModFail("observation-unavailable")
		}
		return append(result, pyx.DictItem{K: "priced", V: true})
	}
	if ok {
		if observe(c, obs, "verified") {
			return append(result, pyx.DictItem{K: "priced", V: true})
		}
		return dkModFail("observation-unavailable")
	}
	observed := pyx.DictGetOr(ev, "observed_manual", nil) == true || pyx.DictGetOr(ev, "observed_action", nil) == true
	if observed {
		if canon := existingReceipt(c, ev); pyx.PtQTruthy(canon) {
			return pyx.Dict{{K: "ok", V: true}, {K: "priced", V: true}, {K: "duplicate", V: true}, {K: "canonical_action_id", V: canon}}
		}
	}
	reason, _ := pyx.DictGetOr(result, "reason", nil).(string)
	if observed && settings.ContainsStr(dkModObservedReasons, reason) {
		cls := pyx.DictGetOr(result, "exception_class", nil)
		full := reason
		if pyx.PtQTruthy(cls) {
			full += ":" + pyx.Str(cls)
		}
		if observe(c, obs, full) {
			out := pyx.Dict{{K: "ok", V: true}, {K: "priced", V: false}, {K: "reason", V: reason}}
			if pyx.PtQTruthy(cls) {
				out = append(out, pyx.DictItem{K: "exception_class", V: cls})
			}
			return out
		}
	}
	return result
}
