//go:build windows

package main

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

func (c *dkModCtx) observeInfo(ev jsonObj) (o dkModObs) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dkModExc); !ok {
				panic(r)
			}
			o = dkModObs{}
		}
	}()
	tv, has := jsonObjGet(ev, "timestamp")
	if !has {
		return dkModObs{}
	}
	stamp := dkModFloat(tv)
	sid, ok1 := dkModID(ptQGet(ev, "session_id", nil))
	ident, ok2 := dkModID(ptQGet(ev, "action_id", nil))
	action, _ := ptQGet(ev, "action", nil).(string)
	if !ok1 || !ok2 || (action != "clean" && action != "clean-first") || !dkModFinite64(stamp) || stamp <= 0 {
		return dkModObs{}
	}
	uuid := ptExtractSessionUUID(sid)
	if uuid == "" {
		return dkModObs{}
	}
	return dkModObs{ok: true, ident: ident, uuid: uuid, action: action, iso: dkModLocalISO(stamp)}
}

// observe is _observe(facade, event, reason).
func (c *dkModCtx) observe(o dkModObs, reason string) bool {
	if !o.ok {
		return false
	}
	if c.ensureReady() != "" {
		return false // _init_trends_db raised: except Exception
	}
	db, err := colConnectTrendsErr(c.e.TrendsPath)
	if err != nil {
		return false
	}
	defer db.close()
	if _, err := db.exec(dkModCreateObs); err != nil {
		return false
	}
	n, err := db.exec(dkModInsertObs, o.ident, o.uuid, o.action, o.iso, reason)
	if err != nil || db.commit() != nil {
		return false
	}
	row, err := db.queryRow("SELECT session_uuid,action FROM mod_action_observations WHERE action_id=?", o.ident)
	if err != nil {
		return false
	}
	return n == 1 || (len(row) == 2 && dkModStrIs(row[0], o.uuid) && dkModStrIs(row[1], o.action))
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
func (c *dkModCtx) boundary(ev jsonObj, sid string, compactID any, verified bool) *dkModBoundary {
	tpv, has := jsonObjGet(ev, "transcript_path")
	if !has {
		dkModRaise("KeyError")
	}
	tp, isS := tpv.(string)
	if !isS {
		dkModRaise("TypeError")
	}
	p := dkModTranscriptPath(tp)
	if p.name != sid+".jsonl" || isSymlink(p.str) {
		return nil
	}
	st, err := os.Stat(p.str)
	if err != nil {
		dkModRaiseOS(err, false)
	}
	if st.Size() > dkModMaxTranscript {
		return nil
	}
	tv, has := jsonObjGet(ev, "timestamp")
	if !has {
		dkModRaise("KeyError")
	}
	sv := tv
	if v, has := jsonObjGet(ev, "started_at"); has {
		sv = v
	}
	started := dkModFloat(sv)
	finished := dkModFloat(tv)
	if !dkModFinite64(started) || !dkModFinite64(finished) || started > finished {
		return nil
	}
	data, err := os.ReadFile(p.str)
	if err != nil {
		dkModRaiseOS(err, false)
	}
	if !utf8.Valid(data) {
		// The decoder raises on the chunk holding the first bad byte; the
		// complete lines before it may be scanned first. Only one of them
		// raising AttributeError (a truthy non-dict compactMetadata) makes the
		// outcome depend on the chunk size; otherwise it is UnicodeDecodeError.
		if verified && dkModScanRaises(func() { c.scanBoundaries(dkModCompleteLines(data), sid, compactID, started, finished) }) {
			ptQFail("a transcript that is not UTF-8 after a line that raises AttributeError (depends on the decoder's chunk size)")
		}
		dkModRaise("UnicodeDecodeError")
	}
	found := c.scanBoundaries(dkModTextLines(string(data)), sid, compactID, started, finished)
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
	return dkModTextLines(string(data[:cut+1]))
}

// dkModScanRaises reports whether fn raises a Python exception (dkModExc).
func dkModScanRaises(fn func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dkModExc); !ok {
				panic(r)
			}
			raised = true
		}
	}()
	fn()
	return false
}

// scanBoundaries is _boundary's line loop.
func (c *dkModCtx) scanBoundaries(lines []string, sid string, compactID any, started, finished float64) []dkModBoundary {
	var found []dkModBoundary
	var lastModel any
	for _, line := range lines {
		if !strings.Contains(line, "compact_boundary") && !strings.Contains(line, `"assistant"`) {
			continue
		}
		// colTSLoads: a huge int is the ValueError the loop skips.
		v, jerr := colTSLoads(line)
		if jerr == errPyJSONUnsure {
			ptQFail("transcript JSON nested deeper than this port reads")
		}
		row, isD := v.(jsonObj)
		if jerr != nil || !isD || ptQTruthy(ptQGet(row, "isSidechain", nil)) {
			continue
		}
		if dkModStrIs(ptQGet(row, "type", nil), "assistant") {
			if msg, isM := ptQGet(row, "message", nil).(jsonObj); isM {
				lastModel = dkModOr(ptQGet(msg, "model", nil), lastModel)
			}
		}
		if !dkModStrIs(ptQGet(row, "type", nil), "system") || !dkModStrIs(ptQGet(row, "subtype", nil), "compact_boundary") ||
			!dkModStrIs(ptQGet(row, "sessionId", nil), sid) {
			continue
		}
		var meta jsonObj
		if m := ptQGet(row, "compactMetadata", nil); ptQTruthy(m) {
			mo, isO := m.(jsonObj)
			if !isO {
				dkModRaise("AttributeError")
			}
			meta = mo
		}
		if !dkModStrIs(ptQGet(meta, "trigger", nil), "manual") {
			continue
		}
		stamp := c.e.keepwarmEpoch(ptQGet(row, "timestamp", nil))
		rid, isS := ptQGet(row, "uuid", nil).(string)
		if isS && dkModIDRe().MatchString(rid) && (!ptQTruthy(compactID) || dkModEq(rid, compactID)) &&
			stamp != nil && started-1 <= *stamp && *stamp <= finished+120 {
			if colTSHasSurrogate(lastModel) {
				ptQFail("a lone surrogate escape in the model before the boundary")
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
		if pyNumberIsInt(x) {
			n, ok := dkModPyInt(x)
			if !ok {
				ptQFail("int bind")
			}
			return n
		}
		return pyFloatOf(x)
	}
	ptQFail("a container bound as a SQL parameter")
	return nil
}

// cleanVerified is _record_verified(facade, event).
func (c *dkModCtx) cleanVerified(ev jsonObj) (res jsonObj) {
	defer dkModCatch(&res)
	action, _ := ptQGet(ev, "action", nil).(string)
	sid, ok1 := dkModID(ptQGet(ev, "session_id", nil))
	ident, ok2 := dkModID(ptQGet(ev, "action_id", nil))
	cidV := ptQGet(ev, "compaction_id", nil)
	if _, ok3 := dkModID(cidV); !ok1 || !ok2 || (cidV != nil && !ok3) {
		return dkModFail("invalid-identity")
	}
	uuid := ptExtractSessionUUID(sid)
	if uuid == "" {
		return dkModFail("session-unjoinable")
	}
	bv, has := jsonObjGet(ev, "before_tokens")
	if !has {
		dkModRaise("KeyError")
	}
	av, has := jsonObjGet(ev, "after_tokens")
	if !has {
		dkModRaise("KeyError")
	}
	before, okB := dkModPyInt(bv)
	after, okA := dkModPyInt(av)
	if !okB || !okA || !(0 <= after && after < before) {
		return dkModFail("invalid-token-delta")
	}
	uv, has := jsonObjGet(ev, "usage")
	if !has {
		dkModRaise("KeyError")
	}
	usage, isD := uv.(jsonObj)
	var u [4]int64
	valid := isD
	for i, k := range dkModUsageKeys {
		if !valid {
			break
		}
		n, isInt := dkModPyInt(ptQGet(usage, k, nil))
		if !isInt || n < 0 {
			valid = false
		}
		u[i] = n
	}
	if !valid {
		return dkModFail("usage-unavailable")
	}
	ttl := ptQGet(ev, "ttl_kind", nil)
	creation := u[3]
	is1h, is5m := dkModStrIs(ttl, "1h"), dkModStrIs(ttl, "5m")
	if (creation != 0 || action == "clean-first") && !is1h && !is5m {
		return dkModFail("cache-write-class-unavailable")
	}
	b := c.boundary(ev, sid, cidV, true)
	if b == nil {
		return dkModFail("manual-boundary-unverified")
	}
	model := dkModOr(ptQGet(ev, "model", nil), b.model)
	if !c.isPriced(model) {
		return dkModFail("model-unpriced")
	}
	costV := ptQGet(ev, "cost_usd", nil)
	var cost float64
	costInt, isInt := dkModPyInt(costV)
	switch x := costV.(type) {
	case bool:
		return dkModFail("cost-unavailable")
	case float64:
		cost = x
	case json.Number:
		if isInt {
			cost = float64(costInt)
		} else {
			cost = pyFloatOf(x)
		}
	default:
		return dkModFail("cost-unavailable")
	}
	if !dkModFinite64(cost) || cost < 0 || (cost == 0 && (u[0] != 0 || u[1] != 0 || u[2] != 0 || u[3] != 0)) {
		return dkModFail("cost-unavailable")
	}
	var cc1h, cc5m int64
	if is1h {
		cc1h = creation
	}
	if is5m {
		cc5m = creation
	}
	expected := c.cost(model, u[0], u[1], u[2], creation, cc1h, cc5m)
	if !dkModFinite64(expected) || math.Abs(cost-expected) > max(0.00001, expected*0.01) {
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

	db := c.connect()
	defer dkModGuard(db)
	dkModExec(db, dkModCreateReceipts)
	dkModExec(db, dkModCreateObs)
	dkModDB(db.commit())
	dkModDB(db.begin("BEGIN IMMEDIATE"))
	observed := dkModQuery(db, "SELECT session_uuid, action FROM mod_action_observations WHERE action_id=?", ident)
	if len(observed) > 0 && !(len(observed[0]) == 2 && dkModStrIs(observed[0][0], uuid) && dkModStrIs(observed[0][1], action)) {
		dkModDB(db.rollback())
		return dkModFail("identity-conflict")
	}
	old := dkModQuery(db, dkModOldReceipts, ident, uuid, b.rid)
	if len(old) > 0 {
		dkModDB(db.rollback())
		for _, r := range old {
			if dkModStrIs(r[0], ident) && !dkModStrIs(r[3], action) {
				return dkModFail("identity-conflict")
			}
		}
		for _, r := range old {
			if !dkModStrIs(r[1], uuid) || !dkModStrIs(r[2], b.rid) {
				return dkModFail("identity-conflict")
			}
		}
		if _, isB := old[0][0].([]byte); isB {
			ptQFail("a blob action_id")
		}
		return jsonObj{{"ok", true}, {"duplicate", true}, {"canonical_action_id", old[0][0]}}
	}
	existing := dkModQuery(db, dkModExistingCredit, uuid, sid, "%"+marker+"%", uuid, sid, "%"+marker+"%")
	compressionID := int64(0) // no compression row when an older credit takes precedence
	if len(existing) == 0 {
		if dkModExec(db, dkModInsertCompression, stamp, sid, uuid, feature, "manual-compaction", before, after,
			float64(after)/float64(before), 0, 1, detail, ms, "measured") != 1 {
			dkModRaise("ValueError")
		}
		compressionID = db.c.LastInsertRowID()
	}
	if dkModExec(db, dkModInsertCost, stamp, "mod_compaction_cost", 0, negCost, sid, uuid, detail, ms, 0) != 1 {
		dkModRaise("ValueError")
	}
	costID := db.c.LastInsertRowID()
	if dkModExec(db, dkModInsertReceipt, ident, uuid, b.rid, compressionID, costID, action, ttlBind) != 1 {
		dkModRaise("ValueError")
	}
	dkModDB(db.commit())
	removed := before - after
	if len(existing) > 0 {
		removed = 0
	}
	out := jsonObj{{"ok", true}, {"duplicate", false}, {"removed_tokens", removed}, {"cost_usd", costV}}
	if len(existing) > 0 {
		out = append(out, jsonKV{"reason", "existing-compaction-credit"})
	}
	return out
}

// existingReceipt is _existing_receipt(facade, event) (nil: None).
func (c *dkModCtx) existingReceipt(ev jsonObj) (canon any) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dkModExc); !ok {
				panic(r)
			}
			canon = nil
		}
	}()
	sid, isS := ptQGet(ev, "session_id", nil).(string)
	if !isS {
		return nil // KeyError, (None, False) or AttributeError: None either way
	}
	uuid := ptExtractSessionUUID(sid)
	if uuid == "" {
		return nil
	}
	b := c.boundary(ev, sid, ptQGet(ev, "compaction_id", nil), false)
	if b == nil {
		return nil
	}
	db, ok := sqlConnectRO(c.e.TrendsPath, time.Second)
	if !ok {
		return nil
	}
	defer db.close()
	row, err := db.queryRow("SELECT action_id FROM mod_action_receipts WHERE session_uuid=? AND compaction_id=?", uuid, b.rid)
	if err != nil || row == nil {
		return nil
	}
	if _, isB := row[0].([]byte); isB {
		ptQFail("a blob action_id")
	}
	return row[0]
}

var dkModObservedReasons = []string{"invalid-token-delta", "existing-compaction-credit", "usage-unavailable",
	"cost-unavailable", "cost-mismatch", "cache-write-class-unavailable", "model-unpriced",
	"manual-boundary-unverified", "receipt-unavailable"}

// clean is mod_compaction_booking.record(facade, event).
func (c *dkModCtx) clean(ev jsonObj) jsonObj {
	obs := c.observeInfo(ev)
	result := c.cleanVerified(ev)
	ok := ptQGet(result, "ok", nil) == true
	if ok && ptQTruthy(ptQGet(result, "duplicate", nil)) {
		if dkModEq(ptQGet(result, "canonical_action_id", nil), ptQGet(ev, "action_id", nil)) && !c.observe(obs, "verified") {
			return dkModFail("observation-unavailable")
		}
		return append(result, jsonKV{"priced", true})
	}
	if ok {
		if c.observe(obs, "verified") {
			return append(result, jsonKV{"priced", true})
		}
		return dkModFail("observation-unavailable")
	}
	observed := ptQGet(ev, "observed_manual", nil) == true || ptQGet(ev, "observed_action", nil) == true
	if observed {
		if canon := c.existingReceipt(ev); ptQTruthy(canon) {
			return jsonObj{{"ok", true}, {"priced", true}, {"duplicate", true}, {"canonical_action_id", canon}}
		}
	}
	reason, _ := ptQGet(result, "reason", nil).(string)
	if observed && containsStr(dkModObservedReasons, reason) {
		cls := ptQGet(result, "exception_class", nil)
		full := reason
		if ptQTruthy(cls) {
			full += ":" + ptQStr(cls)
		}
		if c.observe(obs, full) {
			out := jsonObj{{"ok", true}, {"priced", false}, {"reason", reason}}
			if ptQTruthy(cls) {
				out = append(out, jsonKV{"exception_class", cls})
			}
			return out
		}
	}
	return result
}
