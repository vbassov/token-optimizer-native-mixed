//go:build windows

package desktop

// dk_mod_warm_windows.go: the keep-warm actions of
// mod_action_booking.record: warm-prepare (_prepare), warm-cancel (_cancel),
// warm-unproved (_unproved) and warm (the booking), with _snapshot and
// _snapshot_still_usable. Everything that can hand off is settled before the
// first row is appended; exceptions after it are raised in Python's order.

import (
	"math"
	"math/big"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// warmPrepare is mod_action_booking._prepare.
func warmPrepare(c *keepwarm.DkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
	snap := c.Snapshot(ev, sid)
	model, _ := pyx.PtQGet(snap, "model", nil).(string)
	prefix, _ := pyx.PtQGet(snap, "prefix", nil).(int64)
	estimate := c.PingCostEst(prefix, model)
	if !keepwarm.DkModFinite64(estimate) || estimate <= 0 {
		keepwarm.DkModRaise("ValueError")
	}
	connect(c).Close()
	w := c.WriterLock()
	defer w.Close()
	if !w.Ok {
		return dkModFail("ledger-locked")
	}
	rows, reason := c.ReadLedgerStrict()
	if reason != "" {
		return dkModFail(reason)
	}
	if existing := keepwarm.DkModByAction(rows, ident); len(existing) > 0 {
		if keepwarm.DkModCompatible(existing, sid) {
			return dkModFail("attempt-already-reserved")
		}
		return dkModFail("identity-conflict")
	}
	if keepwarm.DkModPendingAttempt(rows, sid, when) {
		return dkModFail("attempt-in-progress")
	}
	if pyx.PtQGet(ev, "auto", nil) == true {
		context := pyx.PtQGet(ev, "context_tokens", nil)
		ctx, isInt := keepwarm.DkModPyInt(context)
		lastTurn := pyx.PtQGet(snap, "last_turn", nil)
		if !isInt || !pyx.PtQTruthy(lastTurn) || !keepwarm.DkModStillUsable(snap) {
			return dkModFail("snapshot-unavailable")
		}
		now := platform.PtNow()
		diff := keepwarm.DkModN{R: new(big.Rat).SetInt64(ctx - prefix)}
		if diff.R.Sign() < 0 {
			diff.R.Neg(diff.R)
		}
		if math.Abs(now-when) > 15 {
			return dkModFail("stale-decision")
		}
		if cmp, ok := keepwarm.DkModCmpN(diff, keepwarm.DkModN{F: float64(float64(ctx) * .1), IsF: true}); ok && cmp > 0 {
			return dkModFail("stale-decision")
		}
		var lifetime int64
		if keepwarm.DkModStrIs(pyx.PtQGet(snap, "ttl", nil), "1h") {
			lifetime = keepwarm.DkKwLifetime
		}
		d := c.KwDecide(keepwarm.DkKwIn{Sid: sid, Ctx: min(ctx, prefix), Idle: now - lastTurn.(float64), Model: model,
			Lifetime: lifetime, Five: pyx.PtQGet(ev, "five_hour_pct", nil), Week: pyx.PtQGet(ev, "week_pct", nil), Now: now,
			Rows: rows, HaveRows: true})
		if !keepwarm.DkModStrIs(pyx.PtQGet(d, "action", nil), "ping") {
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
	keepwarm.DkModAppend(c.LedgerPath(), append(row, dkModFlags(ev)...))
	w.VerifySpend()
	return pyx.JsonObj{{K: "ok", V: true}, {K: "duplicate", V: false}}
}

// warmCancel is mod_action_booking._cancel.
func warmCancel(c *keepwarm.DkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
	w := c.WriterLock()
	defer w.Close()
	if !w.Ok {
		return dkModFail("ledger-locked")
	}
	rows := keepwarm.DkModByAction(c.LoadLedgerRows(), ident)
	if len(rows) == 0 || !keepwarm.DkModCompatible(rows, sid) || keepwarm.DkModAnyStatus(rows, "ok") {
		return dkModFail("reservation-unavailable")
	}
	if !keepwarm.DkModAnyStatus(rows, "cancelled") {
		vals := []any{when}
		for _, r := range rows {
			if keepwarm.DkModStrIs(pyx.PtQGet(r, "status", nil), "firing") {
				tv, has := pyx.JsonObjGet(r, "ts")
				if !has {
					keepwarm.DkModRaise("KeyError")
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
		keepwarm.DkModAppend(c.LedgerPath(), append(row, dkModFlags(ev)...))
	}
	return pyx.JsonObj{{K: "ok", V: true}}
}

// warmUnproved is mod_action_booking._unproved.
func warmUnproved(c *keepwarm.DkModCtx, sid, ident string, when float64) pyx.JsonObj {
	w := c.WriterLock()
	defer w.Close()
	if !w.Ok {
		return dkModFail("ledger-locked")
	}
	rows := keepwarm.DkModByAction(c.LoadLedgerRows(), ident)
	fired := false
	for _, r := range rows {
		if keepwarm.DkModStrIs(pyx.PtQGet(r, "status", nil), "firing") && pyx.PtQGet(r, "auto", nil) == true {
			fired = true
			break
		}
	}
	if !keepwarm.DkModCompatible(rows, sid) || !fired {
		return dkModFail("reservation-unavailable")
	}
	if !dkModAnyProofFalse(rows) {
		keepwarm.DkModAppend(c.LedgerPath(), pyx.JsonObj{{K: "status", V: "unproved"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"},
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

// warmBook is the "warm" booking of mod_action_booking.record.
func warmBook(c *keepwarm.DkModCtx, ev pyx.JsonObj, sid, ident string, when float64) pyx.JsonObj {
	uv, has := pyx.JsonObjGet(ev, "usage")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	usage, isD := uv.(pyx.JsonObj)
	var u [4]int64
	valid := isD
	for i, k := range dkModUsageKeys {
		if !valid {
			break
		}
		n, isInt := keepwarm.DkModPyInt(pyx.PtQGet(usage, k, nil))
		if !isInt || n < 0 {
			valid = false
		}
		u[i] = n
	}
	if !valid {
		return dkModFail("invalid-usage")
	}
	ensureReady(c) // _init_trends_db() below must find nothing to do
	if err := store.MkdirLeafMode(c.Snap, 0o777); err != nil {
		keepwarm.DkModRaiseOS(err, false)
	}
	w := c.WriterLock()
	defer w.Close()
	state := c.StateLock()
	defer func() {
		if state != nil {
			_ = state.Close()
		}
	}()
	if !w.Ok || state == nil {
		return dkModFail("ledger-locked")
	}
	existing := keepwarm.DkModByAction(c.LoadLedgerRows(), ident)
	if len(existing) > 0 && !keepwarm.DkModCompatible(existing, sid) {
		return dkModFail("identity-conflict")
	}
	if keepwarm.DkModAnyStatus(existing, "cancelled") {
		return dkModFail("reservation-cancelled")
	}
	var reservation pyx.JsonObj
	for _, r := range existing {
		if keepwarm.DkModStrIs(pyx.PtQGet(r, "status", nil), "firing") {
			reservation = r
			break
		}
	}
	var snapV any
	if reservation != nil {
		snapV = pyx.PtQGet(reservation, "snapshot", nil)
	} else {
		snapV = c.Snapshot(ev, sid)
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
			keepwarm.DkModRaise("KeyError")
		}
		if dkModPyGT(tv, whenV) {
			whenV = tv
		}
		proof := pyx.PtQGet(flags, "proof", nil) == true && keepwarm.DkModProofOK(usage, pyx.PtQGet(snap, "proof_context", nil)) &&
			!dkModAnyProofFalse(existing)
		flags = pyx.JsonObj{{K: "auto", V: true}, {K: "proof", V: proof}}
	}
	model, has := pyx.JsonObjGet(snap, "model")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	ttl, has := pyx.JsonObjGet(snap, "ttl")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	creation := u[3]
	cost := c.Cost(model, u[0], u[1], u[2], creation, creation, 0)
	if !keepwarm.DkModFinite64(cost) || cost <= 0 {
		return dkModFail("cost-unavailable")
	}
	connect(c).Close()
	pauseKey := keepwarm.DkModPauseKey(sid, whenV)
	arms := c.LoadArms()
	var same pyx.JsonObj
	for _, r := range arms {
		if !keepwarm.DkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) {
			continue
		}
		bs, has := pyx.JsonObjGet(snap, "byte_size")
		if !has {
			keepwarm.DkModRaise("KeyError")
		}
		if !keepwarm.DkModEq(pyx.PtQGet(r, "byte_size", nil), bs) {
			continue
		}
		mt, has := pyx.JsonObjGet(snap, "mtime")
		if !has {
			keepwarm.DkModRaise("KeyError")
		}
		if keepwarm.DkModEq(pyx.PtQGet(r, "transcript_mtime", nil), mt) && pyx.PtQTruthy(pyx.PtQGet(r, "pings_fired", nil)) {
			same = r
			break
		}
	}
	if same != nil {
		pauseKey = keepwarm.DkModPauseKey(sid, pyx.PtQGet(same, "ts", nil))
	}
	basis := "reported-usage"
	if creation != 0 {
		basis = "conservative-1h-write"
	}
	row := pyx.JsonObj{{K: "status", V: "ok"}, {K: "source", V: dkModSource}, {K: "action", V: "warm"}, {K: "action_id", V: ident},
		{K: "attempt_key", V: ident}, {K: "session_id", V: sid}, {K: "pause_key", V: pauseKey}, {K: "ts", V: whenV}}
	row = append(row, flags...)
	row = append(row, pyx.JsonKV{K: "model", V: model}, pyx.JsonKV{K: "cost_usd", V: cost}, pyx.JsonKV{K: "cost_basis", V: basis}, pyx.JsonKV{K: "usage", V: usage})
	finished := keepwarm.DkModAnyStatus(existing, "ok")

	// What follows the ledger append, settled first: _snapshot_still_usable
	// and the sidecar record (or the exception building it raises).
	usable := keepwarm.DkModStillUsable(snap)
	var arm pyx.JsonObj
	armErr := ""
	answered := true
	if v, has := pyx.JsonObjGet(ev, "answered"); has {
		answered = v == true
	}
	if answered && usable && pyx.PtQGet(flags, "proof", nil) != false {
		manual := false
		for _, r := range arms {
			if keepwarm.DkModStrIs(pyx.PtQGet(r, "manual_action_id", nil), ident) {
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
				if keepwarm.DkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) && keepwarm.DkModEq(pyx.PtQGet(r, "ts", nil), sameTS) {
					latest = r
				}
			}
			arm, armErr = dkModRearm(latest, whenV)
		}
	}

	if !finished {
		keepwarm.DkModAppend(c.LedgerPath(), row)
	}
	if armErr != "" {
		keepwarm.DkModRaise(armErr)
	}
	if arm != nil {
		keepwarm.DkModAppend(c.SidecarPath(), arm)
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
		{K: "model", V: model}, {K: "prefix_proxy", V: prefix}, {K: "ttl_kind", V: ttl}, {K: "last_turn_ts", V: keepwarm.DkModOr(last, when)},
		{K: "ts", V: when}, {K: "state", V: "armed"}, {K: "owner", V: nil}, {K: "pings_fired", V: []any{when}}, {K: "pause_key", V: pauseKey},
		{K: "manual_action_id", V: ident}, {K: "auto_warm", V: auto}}, ""
}

// dkModRearm is dict(latest, auto_warm=True, pings_fired=[*latest['pings_fired'], when]).
func dkModRearm(latest pyx.JsonObj, when any) (pyx.JsonObj, string) {
	pf, has := pyx.JsonObjGet(latest, "pings_fired")
	if !has {
		return nil, "KeyError"
	}
	items, ok := keepwarm.DkModItems(pf)
	if !ok {
		return nil, "TypeError"
	}
	fired := append(items, when)
	out := append(pyx.JsonObj(nil), latest...)
	out = keepwarm.DkModSet(out, "auto_warm", true)
	return keepwarm.DkModSet(out, "pings_fired", fired), ""
}
