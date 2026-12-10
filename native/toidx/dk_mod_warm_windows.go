//go:build windows

package main

// dk_mod_warm_windows.go: the keep-warm actions of
// mod_action_booking.record: warm-prepare (_prepare), warm-cancel (_cancel),
// warm-unproved (_unproved) and warm (the booking), with _snapshot and
// _snapshot_still_usable. Everything that can hand off is settled before the
// first row is appended; exceptions after it are raised in Python's order.

import (
	"math"
	"math/big"
	"os"
)

// snapshot is mod_action_booking._snapshot(facade, event, sid).
func (c *dkModCtx) snapshot(ev jsonObj, sid string) jsonObj {
	tpv, has := jsonObjGet(ev, "transcript_path")
	if !has {
		dkModRaise("KeyError")
	}
	tp, isS := tpv.(string)
	if !isS {
		dkModRaise("TypeError") // Path(non-str)
	}
	p := dkModTranscriptPath(tp)
	sizeV, has := jsonObjGet(ev, "byte_size")
	if !has {
		dkModRaise("KeyError")
	}
	mtV, has := jsonObjGet(ev, "transcript_mtime")
	if !has {
		dkModRaise("KeyError")
	}
	mtime := dkModFloat(mtV)
	if p.name != sid+".jsonl" || isSymlink(p.str) {
		dkModRaise("ValueError")
	}
	size, isInt := dkModPyInt(sizeV)
	if !isInt || size <= 0 || !dkModFinite64(mtime) {
		dkModRaise("ValueError")
	}
	st, err := os.Stat(p.str)
	if err != nil {
		dkModRaiseOS(err, false)
	}
	if !st.Mode().IsRegular() || st.Size() != size || math.Abs(dkModMtime(st)-mtime) > 0.001 {
		dkModRaise("ValueError") // transcript changed
	}
	dev, ino := dkModFileID(p.str)
	usage, model, last, found := c.lastUsage(p.str)
	if !found || !ptQTruthy(model) || !c.isPriced(model) {
		dkModRaise("ValueError") // model unpriced
	}
	ttl := dkModTTL(usage)
	if ttl == "unknown" && ptQTruthy(ptQGet(ev, "auto", nil)) {
		if measured, lastModel := c.kwStatusBarState(p.str); measured != "" && dkModStrIs(model, lastModel) {
			ttl = measured
		}
	}
	var lastTurn any
	if ep := c.e.keepwarmEpoch(last); ep != nil {
		lastTurn = *ep
	}
	return jsonObj{{"path", p.str}, {"byte_size", sizeV}, {"mtime", mtime},
		{"device", jsonRaw(dev.String())}, {"inode", jsonRaw(ino.String())}, {"model", model},
		{"ttl", ttl}, {"prefix", dkModPrefix(usage)}, {"last_turn", lastTurn}}
}

// dkModStillUsable is mod_action_booking._snapshot_still_usable(snapshot).
func dkModStillUsable(snap jsonObj) bool {
	pv, has := jsonObjGet(snap, "path")
	if !has {
		return false
	}
	ps, isS := pv.(string)
	if !isS {
		return false
	}
	p := dkModTranscriptPath(ps)
	st, err := os.Stat(p.str)
	if err != nil {
		return false
	}
	if isSymlink(p.str) || !st.Mode().IsRegular() {
		return false
	}
	dev, ino := dkModFileID(p.str)
	dv, has1 := jsonObjGet(snap, "device")
	iv, has2 := jsonObjGet(snap, "inode")
	if !has1 || !has2 || !dkModEq(dev, dv) || !dkModEq(ino, iv) {
		return false
	}
	bv, has := jsonObjGet(snap, "byte_size")
	if !has {
		return false
	}
	bn, isN := dkModNumOf(bv)
	if !isN {
		return false // TypeError
	}
	cmp, ordered := dkModCmpN(dkModN{r: new(big.Rat).SetInt64(st.Size())}, bn)
	if !ordered || cmp < 0 {
		return false
	}
	if cmp > 0 {
		return true
	}
	mv, has := jsonObjGet(snap, "mtime")
	if !has {
		return false
	}
	mn, isN := dkModNumOf(mv)
	if !isN {
		return false
	}
	return math.Abs(dkModMtime(st)-dkModFloatN(mn)) <= 0.001
}

// warmPrepare is mod_action_booking._prepare.
func (c *dkModCtx) warmPrepare(ev jsonObj, sid, ident string, when float64) jsonObj {
	snap := c.snapshot(ev, sid)
	model, _ := ptQGet(snap, "model", nil).(string)
	prefix, _ := ptQGet(snap, "prefix", nil).(int64)
	estimate := c.pingCostEst(prefix, model)
	if !dkModFinite64(estimate) || estimate <= 0 {
		dkModRaise("ValueError")
	}
	c.connect().close()
	w := c.writerLock()
	defer w.close()
	if !w.ok {
		return dkModFail("ledger-locked")
	}
	rows, reason := c.readLedgerStrict()
	if reason != "" {
		return dkModFail(reason)
	}
	if existing := dkModByAction(rows, ident); len(existing) > 0 {
		if dkModCompatible(existing, sid) {
			return dkModFail("attempt-already-reserved")
		}
		return dkModFail("identity-conflict")
	}
	if dkModPendingAttempt(rows, sid, when) {
		return dkModFail("attempt-in-progress")
	}
	if ptQGet(ev, "auto", nil) == true {
		context := ptQGet(ev, "context_tokens", nil)
		ctx, isInt := dkModPyInt(context)
		lastTurn := ptQGet(snap, "last_turn", nil)
		if !isInt || !ptQTruthy(lastTurn) || !dkModStillUsable(snap) {
			return dkModFail("snapshot-unavailable")
		}
		now := ptNow()
		diff := dkModN{r: new(big.Rat).SetInt64(ctx - prefix)}
		if diff.r.Sign() < 0 {
			diff.r.Neg(diff.r)
		}
		if math.Abs(now-when) > 15 {
			return dkModFail("stale-decision")
		}
		if cmp, ok := dkModCmpN(diff, dkModN{f: float64(float64(ctx) * .1), isF: true}); ok && cmp > 0 {
			return dkModFail("stale-decision")
		}
		var lifetime int64
		if dkModStrIs(ptQGet(snap, "ttl", nil), "1h") {
			lifetime = dkKwLifetime
		}
		d := c.kwDecide(dkKwIn{sid: sid, ctx: min(ctx, prefix), idle: now - lastTurn.(float64), model: model,
			lifetime: lifetime, five: ptQGet(ev, "five_hour_pct", nil), week: ptQGet(ev, "week_pct", nil), now: now,
			rows: rows, haveRows: true})
		if !dkModStrIs(ptQGet(d, "action", nil), "ping") {
			return dkModFail(ptQGet(d, "reason", "").(string))
		}
		snap = append(snap, jsonKV{"proof_context", context})
		if ping := ptQGet(d, "ping_cost_usd", 0.0).(float64); ping > estimate {
			estimate = ping
		}
		when = now
	}
	row := jsonObj{{"status", "firing"}, {"source", dkModSource}, {"action", "warm"}, {"action_id", ident},
		{"attempt_key", ident}, {"session_id", sid}, {"ts", when}, {"est_cost_usd", estimate}, {"snapshot", snap}}
	dkModAppend(c.ledgerPath(), append(row, dkModFlags(ev)...))
	w.verifySpend()
	return jsonObj{{"ok", true}, {"duplicate", false}}
}

// warmCancel is mod_action_booking._cancel.
func (c *dkModCtx) warmCancel(ev jsonObj, sid, ident string, when float64) jsonObj {
	w := c.writerLock()
	defer w.close()
	if !w.ok {
		return dkModFail("ledger-locked")
	}
	rows := dkModByAction(c.loadLedgerRows(), ident)
	if len(rows) == 0 || !dkModCompatible(rows, sid) || dkModAnyStatus(rows, "ok") {
		return dkModFail("reservation-unavailable")
	}
	if !dkModAnyStatus(rows, "cancelled") {
		vals := []any{when}
		for _, r := range rows {
			if dkModStrIs(ptQGet(r, "status", nil), "firing") {
				tv, has := jsonObjGet(r, "ts")
				if !has {
					dkModRaise("KeyError")
				}
				vals = append(vals, tv)
			}
		}
		top := vals[0]
		for _, v := range vals[1:] {
			if dkModPyGT(v, top) {
				top = v
			}
		}
		row := jsonObj{{"status", "cancelled"}, {"source", dkModSource}, {"action", "warm"}, {"action_id", ident},
			{"session_id", sid}, {"ts", top}}
		dkModAppend(c.ledgerPath(), append(row, dkModFlags(ev)...))
	}
	return jsonObj{{"ok", true}}
}

// warmUnproved is mod_action_booking._unproved.
func (c *dkModCtx) warmUnproved(sid, ident string, when float64) jsonObj {
	w := c.writerLock()
	defer w.close()
	if !w.ok {
		return dkModFail("ledger-locked")
	}
	rows := dkModByAction(c.loadLedgerRows(), ident)
	fired := false
	for _, r := range rows {
		if dkModStrIs(ptQGet(r, "status", nil), "firing") && ptQGet(r, "auto", nil) == true {
			fired = true
			break
		}
	}
	if !dkModCompatible(rows, sid) || !fired {
		return dkModFail("reservation-unavailable")
	}
	if !dkModAnyProofFalse(rows) {
		dkModAppend(c.ledgerPath(), jsonObj{{"status", "unproved"}, {"source", dkModSource}, {"action", "warm"},
			{"session_id", sid}, {"action_id", ident}, {"ts", when}, {"auto", true}, {"proof", false}})
	}
	return jsonObj{{"ok", true}}
}

func dkModAnyProofFalse(rows []jsonObj) bool {
	for _, r := range rows {
		if ptQGet(r, "proof", nil) == false {
			return true
		}
	}
	return false
}

// dkModSet is dict(d, key=value): an existing key keeps its place.
func dkModSet(d jsonObj, k string, v any) jsonObj {
	for i := range d {
		if d[i].k == k {
			d[i].v = v
			return d
		}
	}
	return append(d, jsonKV{k, v})
}

// dkModSplat is [*v]: the items of a list, the characters of a str, the keys
// of a dict; anything else raises TypeError.
func dkModSplat(v any) []any {
	var out []any
	switch x := v.(type) {
	case []any:
		out = append(out, x...)
	case string:
		for _, r := range x {
			out = append(out, string(r))
		}
	case jsonObj:
		for _, kv := range x {
			out = append(out, kv.k)
		}
	default:
		dkModRaise("TypeError")
	}
	return out
}

// warmBook is the "warm" booking of mod_action_booking.record.
func (c *dkModCtx) warmBook(ev jsonObj, sid, ident string, when float64) jsonObj {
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
		return dkModFail("invalid-usage")
	}
	c.ensureReady() // _init_trends_db() below must find nothing to do
	if err := mkdirLeafMode(c.snap, 0o777); err != nil {
		dkModRaiseOS(err, false)
	}
	w := c.writerLock()
	defer w.close()
	state := c.stateLock()
	defer func() {
		if state != nil {
			_ = state.Close()
		}
	}()
	if !w.ok || state == nil {
		return dkModFail("ledger-locked")
	}
	existing := dkModByAction(c.loadLedgerRows(), ident)
	if len(existing) > 0 && !dkModCompatible(existing, sid) {
		return dkModFail("identity-conflict")
	}
	if dkModAnyStatus(existing, "cancelled") {
		return dkModFail("reservation-cancelled")
	}
	var reservation jsonObj
	for _, r := range existing {
		if dkModStrIs(ptQGet(r, "status", nil), "firing") {
			reservation = r
			break
		}
	}
	var snapV any
	if reservation != nil {
		snapV = ptQGet(reservation, "snapshot", nil)
	} else {
		snapV = c.snapshot(ev, sid)
	}
	snap, isD := snapV.(jsonObj)
	if !isD {
		return dkModFail("snapshot-unavailable")
	}
	flags := dkModFlags(ev)
	var whenV any = when
	resAuto := reservation != nil && ptQGet(reservation, "auto", nil) == true
	if ptQTruthy(ptQGet(flags, "auto", nil)) || resAuto {
		if !resAuto {
			return dkModFail("reservation-unavailable")
		}
		tv, has := jsonObjGet(reservation, "ts")
		if !has {
			dkModRaise("KeyError")
		}
		if dkModPyGT(tv, whenV) {
			whenV = tv
		}
		proof := ptQGet(flags, "proof", nil) == true && dkModProofOK(usage, ptQGet(snap, "proof_context", nil)) &&
			!dkModAnyProofFalse(existing)
		flags = jsonObj{{"auto", true}, {"proof", proof}}
	}
	model, has := jsonObjGet(snap, "model")
	if !has {
		dkModRaise("KeyError")
	}
	ttl, has := jsonObjGet(snap, "ttl")
	if !has {
		dkModRaise("KeyError")
	}
	creation := u[3]
	cost := c.cost(model, u[0], u[1], u[2], creation, creation, 0)
	if !dkModFinite64(cost) || cost <= 0 {
		return dkModFail("cost-unavailable")
	}
	c.connect().close()
	pauseKey := dkModPauseKey(sid, whenV)
	arms := c.loadArms()
	var same jsonObj
	for _, r := range arms {
		if !dkModStrIs(ptQGet(r, "session_id", nil), sid) {
			continue
		}
		bs, has := jsonObjGet(snap, "byte_size")
		if !has {
			dkModRaise("KeyError")
		}
		if !dkModEq(ptQGet(r, "byte_size", nil), bs) {
			continue
		}
		mt, has := jsonObjGet(snap, "mtime")
		if !has {
			dkModRaise("KeyError")
		}
		if dkModEq(ptQGet(r, "transcript_mtime", nil), mt) && ptQTruthy(ptQGet(r, "pings_fired", nil)) {
			same = r
			break
		}
	}
	if same != nil {
		pauseKey = dkModPauseKey(sid, ptQGet(same, "ts", nil))
	}
	basis := "reported-usage"
	if creation != 0 {
		basis = "conservative-1h-write"
	}
	row := jsonObj{{"status", "ok"}, {"source", dkModSource}, {"action", "warm"}, {"action_id", ident},
		{"attempt_key", ident}, {"session_id", sid}, {"pause_key", pauseKey}, {"ts", whenV}}
	row = append(row, flags...)
	row = append(row, jsonKV{"model", model}, jsonKV{"cost_usd", cost}, jsonKV{"cost_basis", basis}, jsonKV{"usage", usage})
	finished := dkModAnyStatus(existing, "ok")

	// What follows the ledger append, settled first: _snapshot_still_usable
	// and the sidecar record (or the exception building it raises).
	usable := dkModStillUsable(snap)
	var arm jsonObj
	armErr := ""
	answered := true
	if v, has := jsonObjGet(ev, "answered"); has {
		answered = v == true
	}
	if answered && usable && ptQGet(flags, "proof", nil) != false {
		manual := false
		for _, r := range arms {
			if dkModStrIs(ptQGet(r, "manual_action_id", nil), ident) {
				manual = true
				break
			}
		}
		if same == nil && !manual {
			arm, armErr = dkModNewArm(snap, sid, ident, model, ttl, pauseKey, whenV, flags)
		} else if same != nil && !finished && ptQTruthy(ptQGet(flags, "auto", nil)) {
			var latest jsonObj
			sameTS := ptQGet(same, "ts", nil)
			for _, r := range arms {
				if dkModStrIs(ptQGet(r, "session_id", nil), sid) && dkModEq(ptQGet(r, "ts", nil), sameTS) {
					latest = r
				}
			}
			arm, armErr = dkModRearm(latest, whenV)
		}
	}

	if !finished {
		dkModAppend(c.ledgerPath(), row)
	}
	if armErr != "" {
		dkModRaise(armErr)
	}
	if arm != nil {
		dkModAppend(c.sidecarPath(), arm)
	}
	return jsonObj{{"ok", true}, {"pause_key", pauseKey}, {"cost_usd", cost}, {"duplicate", finished}, {"resume_trackable", usable}}
}

// dkModNewArm is the new sidecar arm record, or the class of the exception
// building it raises.
func dkModNewArm(snap jsonObj, sid, ident string, model, ttl any, pauseKey string, when any, flags jsonObj) (arm jsonObj, exc string) {
	defer func() {
		if r := recover(); r != nil {
			x, ok := r.(dkModExc)
			if !ok {
				panic(r)
			}
			arm, exc = nil, x.class
		}
	}()
	get := func(k string) any {
		v, has := jsonObjGet(snap, k)
		if !has {
			dkModRaise("KeyError")
		}
		return v
	}
	path, mtime, size, prefix, last := get("path"), get("mtime"), get("byte_size"), get("prefix"), get("last_turn")
	auto, has := jsonObjGet(flags, "auto")
	if !has {
		auto = false
	}
	return jsonObj{{"session_id", sid}, {"transcript_path", path}, {"transcript_mtime", mtime}, {"byte_size", size},
		{"model", model}, {"prefix_proxy", prefix}, {"ttl_kind", ttl}, {"last_turn_ts", dkModOr(last, when)},
		{"ts", when}, {"state", "armed"}, {"owner", nil}, {"pings_fired", []any{when}}, {"pause_key", pauseKey},
		{"manual_action_id", ident}, {"auto_warm", auto}}, ""
}

// dkModRearm is dict(latest, auto_warm=True, pings_fired=[*latest['pings_fired'], when]).
func dkModRearm(latest jsonObj, when any) (arm jsonObj, exc string) {
	defer func() {
		if r := recover(); r != nil {
			x, ok := r.(dkModExc)
			if !ok {
				panic(r)
			}
			arm, exc = nil, x.class
		}
	}()
	pf, has := jsonObjGet(latest, "pings_fired")
	if !has {
		dkModRaise("KeyError")
	}
	fired := append(dkModSplat(pf), when)
	out := append(jsonObj(nil), latest...)
	out = dkModSet(out, "auto_warm", true)
	return dkModSet(out, "pings_fired", fired), ""
}
