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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// snapshot is mod_action_booking._snapshot(facade, event, sid).
func (c *dkModCtx) snapshot(ev pyx.JsonObj, sid string) pyx.JsonObj {
	tpv, has := pyx.JsonObjGet(ev, "transcript_path")
	if !has {
		dkModRaise("KeyError")
	}
	tp, isS := tpv.(string)
	if !isS {
		dkModRaise("TypeError") // Path(non-str)
	}
	p := dkModTranscriptPath(tp)
	sizeV, has := pyx.JsonObjGet(ev, "byte_size")
	if !has {
		dkModRaise("KeyError")
	}
	mtV, has := pyx.JsonObjGet(ev, "transcript_mtime")
	if !has {
		dkModRaise("KeyError")
	}
	mtime := dkModFloat(mtV)
	if p.name != sid+".jsonl" || platform.IsSymlink(p.str) {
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
	if !found || !pyx.PtQTruthy(model) || !c.isPriced(model) {
		dkModRaise("ValueError") // model unpriced
	}
	ttl := dkModTTL(usage)
	if ttl == "unknown" && pyx.PtQTruthy(pyx.PtQGet(ev, "auto", nil)) {
		if measured, lastModel := c.kwStatusBarState(p.str); measured != "" && dkModStrIs(model, lastModel) {
			ttl = measured
		}
	}
	var lastTurn any
	if ep := quality.KeepwarmEpoch(c.e.Env, last); ep != nil {
		lastTurn = *ep
	}
	return pyx.JsonObj{{K: "path", V: p.str}, {K: "byte_size", V: sizeV}, {K: "mtime", V: mtime},
		{K: "device", V: pyx.JsonRaw(dev.String())}, {K: "inode", V: pyx.JsonRaw(ino.String())}, {K: "model", V: model},
		{K: "ttl", V: ttl}, {K: "prefix", V: dkModPrefix(usage)}, {K: "last_turn", V: lastTurn}}
}

// dkModStillUsable is mod_action_booking._snapshot_still_usable(snapshot).
func dkModStillUsable(snap pyx.JsonObj) bool {
	pv, has := pyx.JsonObjGet(snap, "path")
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
	if platform.IsSymlink(p.str) || !st.Mode().IsRegular() {
		return false
	}
	dev, ino := dkModFileID(p.str)
	dv, has1 := pyx.JsonObjGet(snap, "device")
	iv, has2 := pyx.JsonObjGet(snap, "inode")
	if !has1 || !has2 || !dkModEq(dev, dv) || !dkModEq(ino, iv) {
		return false
	}
	bv, has := pyx.JsonObjGet(snap, "byte_size")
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
	mv, has := pyx.JsonObjGet(snap, "mtime")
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
func warmPrepare(c *dkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
	snap := c.snapshot(ev, sid)
	model, _ := pyx.PtQGet(snap, "model", nil).(string)
	prefix, _ := pyx.PtQGet(snap, "prefix", nil).(int64)
	estimate := c.pingCostEst(prefix, model)
	if !dkModFinite64(estimate) || estimate <= 0 {
		dkModRaise("ValueError")
	}
	connect(c).Close()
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
	if pyx.PtQGet(ev, "auto", nil) == true {
		context := pyx.PtQGet(ev, "context_tokens", nil)
		ctx, isInt := dkModPyInt(context)
		lastTurn := pyx.PtQGet(snap, "last_turn", nil)
		if !isInt || !pyx.PtQTruthy(lastTurn) || !dkModStillUsable(snap) {
			return dkModFail("snapshot-unavailable")
		}
		now := platform.PtNow()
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
		if dkModStrIs(pyx.PtQGet(snap, "ttl", nil), "1h") {
			lifetime = dkKwLifetime
		}
		d := c.kwDecide(dkKwIn{sid: sid, ctx: min(ctx, prefix), idle: now - lastTurn.(float64), model: model,
			lifetime: lifetime, five: pyx.PtQGet(ev, "five_hour_pct", nil), week: pyx.PtQGet(ev, "week_pct", nil), now: now,
			rows: rows, haveRows: true})
		if !dkModStrIs(pyx.PtQGet(d, "action", nil), "ping") {
			return dkModFail(pyx.PtQGet(d, "reason", "").(string))
		}
		snap = append(snap, pyx.JsonKV{K: "proof_context", V: context})
		if ping := pyx.PtQGet(d, "ping_cost_usd", 0.0).(float64); ping > estimate {
			estimate = ping
		}
		when = now
	}
	row := pyx.JsonObj{{K: "status", V: "firing"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"}, {K: "action_id", V: ident},
		{K: "attempt_key", V: ident}, {K: "session_id", V: sid}, {K: "ts", V: when}, {K: "est_cost_usd", V: estimate}, {K: "snapshot", V: snap}}
	dkModAppend(c.ledgerPath(), append(row, dkModFlags(ev)...))
	w.verifySpend()
	return pyx.JsonObj{{K: "ok", V: true}, {K: "duplicate", V: false}}
}

// warmCancel is mod_action_booking._cancel.
func warmCancel(c *dkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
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
			if dkModStrIs(pyx.PtQGet(r, "status", nil), "firing") {
				tv, has := pyx.JsonObjGet(r, "ts")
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
		row := pyx.JsonObj{{K: "status", V: "cancelled"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"}, {K: "action_id", V: ident},
			{K: "session_id", V: sid}, {K: "ts", V: top}}
		dkModAppend(c.ledgerPath(), append(row, dkModFlags(ev)...))
	}
	return pyx.JsonObj{{K: "ok", V: true}}
}

// warmUnproved is mod_action_booking._unproved.
func warmUnproved(c *dkModCtx, sid, ident string, when float64) pyx.JsonObj {
	w := c.writerLock()
	defer w.close()
	if !w.ok {
		return dkModFail("ledger-locked")
	}
	rows := dkModByAction(c.loadLedgerRows(), ident)
	fired := false
	for _, r := range rows {
		if dkModStrIs(pyx.PtQGet(r, "status", nil), "firing") && pyx.PtQGet(r, "auto", nil) == true {
			fired = true
			break
		}
	}
	if !dkModCompatible(rows, sid) || !fired {
		return dkModFail("reservation-unavailable")
	}
	if !dkModAnyProofFalse(rows) {
		dkModAppend(c.ledgerPath(), pyx.JsonObj{{K: "status", V: "unproved"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"},
			{K: "session_id", V: sid}, {K: "action_id", V: ident}, {K: "ts", V: when}, {K: "auto", V: true}, {K: "proof", V: false}})
	}
	return pyx.JsonObj{{K: "ok", V: true}}
}

func dkModAnyProofFalse(rows []pyx.JsonObj) bool {
	for _, r := range rows {
		if pyx.PtQGet(r, "proof", nil) == false {
			return true
		}
	}
	return false
}

// dkModSet is dict(d, key=value): an existing key keeps its place.
func dkModSet(d pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range d {
		if d[i].K == k {
			d[i].V = v
			return d
		}
	}
	return append(d, pyx.JsonKV{K: k, V: v})
}

// dkModSplat is [*v]: the items of a list, the characters of a str, the keys
// of a dict; anything else raises TypeError.
func dkModSplat(v any) []any {
	out, ok := dkModItems(v)
	if !ok {
		dkModRaise("TypeError")
	}
	return out
}

// dkModItems is [*v], ok=false where it raises TypeError.
func dkModItems(v any) ([]any, bool) {
	var out []any
	switch x := v.(type) {
	case []any:
		out = append(out, x...)
	case string:
		for _, r := range x {
			out = append(out, string(r))
		}
	case pyx.JsonObj:
		for _, kv := range x {
			out = append(out, kv.K)
		}
	default:
		return nil, false
	}
	return out, true
}

// warmBook is the "warm" booking of mod_action_booking.record.
func warmBook(c *dkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
	uv, has := pyx.JsonObjGet(ev, "usage")
	if !has {
		dkModRaise("KeyError")
	}
	usage, isD := uv.(pyx.JsonObj)
	var u [4]int64
	valid := isD
	for i, k := range dkModUsageKeys {
		if !valid {
			break
		}
		n, isInt := dkModPyInt(pyx.PtQGet(usage, k, nil))
		if !isInt || n < 0 {
			valid = false
		}
		u[i] = n
	}
	if !valid {
		return dkModFail("invalid-usage")
	}
	ensureReady(c) // _init_trends_db() below must find nothing to do
	if err := store.MkdirLeafMode(c.snap, 0o777); err != nil {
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
	var reservation pyx.JsonObj
	for _, r := range existing {
		if dkModStrIs(pyx.PtQGet(r, "status", nil), "firing") {
			reservation = r
			break
		}
	}
	var snapV any
	if reservation != nil {
		snapV = pyx.PtQGet(reservation, "snapshot", nil)
	} else {
		snapV = c.snapshot(ev, sid)
	}
	snap, isD := snapV.(pyx.JsonObj)
	if !isD {
		return dkModFail("snapshot-unavailable")
	}
	flags := dkModFlags(ev)
	var whenV any = when
	resAuto := reservation != nil && pyx.PtQGet(reservation, "auto", nil) == true
	if pyx.PtQTruthy(pyx.PtQGet(flags, "auto", nil)) || resAuto {
		if !resAuto {
			return dkModFail("reservation-unavailable")
		}
		tv, has := pyx.JsonObjGet(reservation, "ts")
		if !has {
			dkModRaise("KeyError")
		}
		if dkModPyGT(tv, whenV) {
			whenV = tv
		}
		proof := pyx.PtQGet(flags, "proof", nil) == true && dkModProofOK(usage, pyx.PtQGet(snap, "proof_context", nil)) &&
			!dkModAnyProofFalse(existing)
		flags = pyx.JsonObj{{K: "auto", V: true}, {K: "proof", V: proof}}
	}
	model, has := pyx.JsonObjGet(snap, "model")
	if !has {
		dkModRaise("KeyError")
	}
	ttl, has := pyx.JsonObjGet(snap, "ttl")
	if !has {
		dkModRaise("KeyError")
	}
	creation := u[3]
	cost := c.cost(model, u[0], u[1], u[2], creation, creation, 0)
	if !dkModFinite64(cost) || cost <= 0 {
		return dkModFail("cost-unavailable")
	}
	connect(c).Close()
	pauseKey := dkModPauseKey(sid, whenV)
	arms := c.loadArms()
	var same pyx.JsonObj
	for _, r := range arms {
		if !dkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) {
			continue
		}
		bs, has := pyx.JsonObjGet(snap, "byte_size")
		if !has {
			dkModRaise("KeyError")
		}
		if !dkModEq(pyx.PtQGet(r, "byte_size", nil), bs) {
			continue
		}
		mt, has := pyx.JsonObjGet(snap, "mtime")
		if !has {
			dkModRaise("KeyError")
		}
		if dkModEq(pyx.PtQGet(r, "transcript_mtime", nil), mt) && pyx.PtQTruthy(pyx.PtQGet(r, "pings_fired", nil)) {
			same = r
			break
		}
	}
	if same != nil {
		pauseKey = dkModPauseKey(sid, pyx.PtQGet(same, "ts", nil))
	}
	basis := "reported-usage"
	if creation != 0 {
		basis = "conservative-1h-write"
	}
	row := pyx.JsonObj{{K: "status", V: "ok"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"}, {K: "action_id", V: ident},
		{K: "attempt_key", V: ident}, {K: "session_id", V: sid}, {K: "pause_key", V: pauseKey}, {K: "ts", V: whenV}}
	row = append(row, flags...)
	row = append(row, pyx.JsonKV{K: "model", V: model}, pyx.JsonKV{K: "cost_usd", V: cost}, pyx.JsonKV{K: "cost_basis", V: basis}, pyx.JsonKV{K: "usage", V: usage})
	finished := dkModAnyStatus(existing, "ok")

	// What follows the ledger append, settled first: _snapshot_still_usable
	// and the sidecar record (or the exception building it raises).
	usable := dkModStillUsable(snap)
	var arm pyx.JsonObj
	armErr := ""
	answered := true
	if v, has := pyx.JsonObjGet(ev, "answered"); has {
		answered = v == true
	}
	if answered && usable && pyx.PtQGet(flags, "proof", nil) != false {
		manual := false
		for _, r := range arms {
			if dkModStrIs(pyx.PtQGet(r, "manual_action_id", nil), ident) {
				manual = true
				break
			}
		}
		if same == nil && !manual {
			arm, armErr = dkModNewArm(snap, sid, ident, model, ttl, pauseKey, whenV, flags)
		} else if same != nil && !finished && pyx.PtQTruthy(pyx.PtQGet(flags, "auto", nil)) {
			var latest pyx.JsonObj
			sameTS := pyx.PtQGet(same, "ts", nil)
			for _, r := range arms {
				if dkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) && dkModEq(pyx.PtQGet(r, "ts", nil), sameTS) {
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
	return pyx.JsonObj{{K: "ok", V: true}, {K: "pause_key", V: pauseKey}, {K: "cost_usd", V: cost}, {K: "duplicate", V: finished}, {K: "resume_trackable", V: usable}}
}

// dkModNewArm is the new sidecar arm record, or the class of the exception
// building it raises.
func dkModNewArm(snap pyx.JsonObj, sid, ident string, model, ttl any, pauseKey string, when any, flags pyx.JsonObj) (pyx.JsonObj, string) {
	var vals [5]any
	for i, k := range [5]string{"path", "mtime", "byte_size", "prefix", "last_turn"} {
		v, has := pyx.JsonObjGet(snap, k)
		if !has {
			return nil, "KeyError"
		}
		vals[i] = v
	}
	path, mtime, size, prefix, last := vals[0], vals[1], vals[2], vals[3], vals[4]
	auto, has := pyx.JsonObjGet(flags, "auto")
	if !has {
		auto = false
	}
	return pyx.JsonObj{{K: "session_id", V: sid}, {K: "transcript_path", V: path}, {K: "transcript_mtime", V: mtime}, {K: "byte_size", V: size},
		{K: "model", V: model}, {K: "prefix_proxy", V: prefix}, {K: "ttl_kind", V: ttl}, {K: "last_turn_ts", V: dkModOr(last, when)},
		{K: "ts", V: when}, {K: "state", V: "armed"}, {K: "owner", V: nil}, {K: "pings_fired", V: []any{when}}, {K: "pause_key", V: pauseKey},
		{K: "manual_action_id", V: ident}, {K: "auto_warm", V: auto}}, ""
}

// dkModRearm is dict(latest, auto_warm=True, pings_fired=[*latest['pings_fired'], when]).
func dkModRearm(latest pyx.JsonObj, when any) (pyx.JsonObj, string) {
	pf, has := pyx.JsonObjGet(latest, "pings_fired")
	if !has {
		return nil, "KeyError"
	}
	items, ok := dkModItems(pf)
	if !ok {
		return nil, "TypeError"
	}
	fired := append(items, when)
	out := append(pyx.JsonObj(nil), latest...)
	out = dkModSet(out, "auto_warm", true)
	return dkModSet(out, "pings_fired", fired), ""
}
