//go:build windows

package main

// db_gap_refresh_next_windows.go: next_actions.on_savings_refresh, the status-bar nudge
// (next_action.json, read back by next_actions.status_action: dbSbarNextAction), its first-seen
// history (next_action_history.json) and the hour-long plan cache (next_apply_plan.json, read
// back by `tokopt next`: avNextCachedPlan).
//
// Mirrors (skills/token-optimizer/scripts/_measure/), reusing the `tokopt next` / apply-safe ports:
//
//	next_actions.on_savings_refresh                          below
//	next_actions._read / _write / _cached_plan               avNextRead / avNextWrite / avNextCachedPlan
//	next_actions._build -> _report / _result                 avNextBuildReport / avNextResult
//	apply_safe.build_plan (through _call)                    avBuildPlan
//	cold_guard.pool -> resolve / _opportunity                dbSvEstColdResolve / dbSvCoreCacheDropSavings
//
// The plan avBuildPlan builds carries generated_at from the wall clock, as the apply-safe port
// stamps it (Python's datetime.now()); every stamp this hook writes itself is the build clock's.
//
// Hand-offs: the reused ports' own (a plan stamp or JSON file they do not judge, what
// build_plan's port cannot reproduce), a first_seen spelling dbGapRfAware does not read, an age
// beyond 2**53 microseconds.

import (
	"io"
	"path/filepath"
	"time"
)

// dbGapRfAvCtx is the facade the reused `tokopt next` / apply-safe ports read, on this build's
// paths, environment and clock.
func dbGapRfAvCtx(c *dbCtx) *avCtx {
	sc := &ssCtx{in: map[string]any{}, now: c.Now(), plan: hookPlan{root: c.PluginRoot},
		home: c.ClaudeDir, snap: c.SnapshotDir, env: c.Env, stderr: io.Discard}
	e := dbDetectColEnv(c)
	return &avCtx{c: sc, db: c, sc: &mcScEnv{c: sc, e: e, dk: &dkModCtx{e: e, snap: c.SnapshotDir}}}
}

// dbGapRfNext mirrors next_actions.on_savings_refresh(facade, summary).
func dbGapRfNext(c *dbCtx, summary jsonObj) {
	if !dbGapRfIs30(ptQGet(summary, "period_days", int64(30))) {
		return
	}
	x := dbGapRfAvCtx(c)
	now := c.Now().UTC().Truncate(time.Microsecond) // _now(): datetime.now(timezone.utc)
	stamp := dbGapRfISO(now)
	dir := c.SnapshotDir
	cachePath := filepath.Join(dir, avNextPlanName)
	plan, cachedAt := avNextCachedPlan(x, cachePath, now)
	if cachedAt == nil { // plan is None
		if avCatch(func() { plan = avBuildPlan(x) }) != "" || plan == nil {
			plan = jsonObj{} // _call returned None
		} else if avNextWrite(cachePath, jsonObj{{"computed_at", stamp}, {"plan", plan}}) != nil {
			dbGapRfRaise("OSError")
		}
	}
	report := avNextBuildReport(summary, stamp, plan, dbGapRfPool(c))
	result := avNextResult(x, report, true)

	var ident any
	var amount float64
	found := false
	actions, _ := ptQGet(result, "actions", nil).([]any)
	for _, v := range actions {
		a := v.(jsonObj)
		if net, isNum := ptQGet(a, "net_usd_month", nil).(float64); isNum && ptQGet(a, "bound", nil) == "firm" {
			ident, amount, found = ptQGet(a, "id", nil), net, true
			break
		}
	}
	historyPath := filepath.Join(dir, "next_action_history.json")
	history := avNextRead(historyPath)
	output := jsonObj{}
	if found && amount >= 5 {
		id := ident.(string) // the candidate ids _report builds
		fresh := jsonObj{{"first_seen", stamp}, {"net_usd_month", amount}}
		record, has := jsonObjGet(history, id)
		if !has {
			record = jsonObj{} // history.get(ident, {})
		}
		age, old, ok := dbGapRfRecordAge(c, record, now)
		if !ok {
			age, old, record = 0, amount, fresh
		}
		if amount >= 2*old || age >= 37 {
			record, age = fresh, 0
		}
		history = jsonObjSet(history, id, record)
		if age < 7 {
			short := "+$" + avCommaFixed(amount, 0) + "/mo ready: /token-optimizer:next"
			output = jsonObj{{"id", id}, {"short", runeHead(short, 40)}, {"net_usd_month", amount},
				{"first_seen", ptQGet(record.(jsonObj), "first_seen", nil)}, {"computed_at", stamp}}
		}
	}
	if avNextWrite(historyPath, history) != nil {
		dbGapRfRaise("OSError")
	}
	if avNextWrite(filepath.Join(dir, "next_action.json"), output) != nil {
		dbGapRfRaise("OSError")
	}
}

// dbGapRfIs30 is `value == 30` (the opposite of `!= 30`) for a payload value.
func dbGapRfIs30(v any) bool {
	n, ok := ptQNumOf(v)
	if !ok {
		return false
	}
	if n.isF {
		return n.f == 30
	}
	return n.i == 30
}

// dbGapRfPool is _call('cold_guard', 'pool', facade): resolve(facade, now), then
// _opportunity(facade, 30); nil where it raised.
func dbGapRfPool(c *dbCtx) (pool any) {
	if avCatch(func() {
		dbSvEstColdResolve(c)
		drops := dbSvCoreCacheDropSavings(c, 30)
		dollars := 0.0
		if v := ptQGet(drops, "cost_saved_usd", nil); ptQTruthy(v) {
			dollars = avFloatOf(v)
		}
		pool = jsonObj{{"days", int64(30)}, {"events", avIntOr0(ptQGet(drops, "est_drops", nil))},
			{"cost_saved_usd", dollars}}
	}) != "" {
		return nil
	}
	return pool
}

// dbGapRfRecordAge is the try block of on_savings_refresh: the age in days of record's
// first_seen and float(record['net_usd_month']); ok=false where it raises KeyError,
// ValueError or TypeError.
func dbGapRfRecordAge(c *dbCtx, record any, now time.Time) (float64, float64, bool) {
	rec, isDict := record.(jsonObj)
	if !isDict {
		return 0, 0, false // a list, str, number or None indexed by a str: TypeError
	}
	v, has := jsonObjGet(rec, "first_seen")
	if !has {
		return 0, 0, false
	}
	first, ok := dbGapRfAware(c, v)
	if !ok {
		return 0, 0, false
	}
	us := now.UnixMicro() - first.UnixMicro()
	if us >= 1<<53 || us <= -(1<<53) {
		ptQFail("db_gap_refresh_next_age_range")
	}
	age := float64(us) / 1e6 / 86400 // timedelta.total_seconds() / 86400
	amount, has := jsonObjGet(rec, "net_usd_month")
	if !has {
		return 0, 0, false
	}
	old, st := pyFloatAny(amount)
	if st != pyFloatOK {
		return 0, 0, false
	}
	return age, old, true // float('nan') stays NaN: the comparisons after it are False, as in Python
}
