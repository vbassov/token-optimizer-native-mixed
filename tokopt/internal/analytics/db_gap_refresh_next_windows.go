//go:build windows

package analytics

// db_gap_refresh_next_windows.go: next_actions.on_savings_refresh, the status-bar nudge
// (next_action.json, read back by next_actions.status_action: dbSbarNextAction), its first-seen
// history (next_action_history.json) and the hour-long plan cache (next_apply_plan.json, read
// back by `tokopt next`: AvNextCachedPlan).
//
// Mirrors (skills/token-optimizer/scripts/_measure/), reusing the `tokopt next` / apply-safe ports:
//
//	next_actions.on_savings_refresh                          below
//	next_actions._read / _write / _cached_plan               AvNextRead / AvNextWrite / AvNextCachedPlan
//	next_actions._build -> _report / _result                 AvNextBuildReport / AvNextResult
//	apply_safe.build_plan (through _call)                    AvBuildPlan
//	cold_guard.pool -> resolve / _opportunity                DbSvEstColdResolve / DbSvCoreCacheDropSavings
//
// The plan AvBuildPlan builds carries generated_at from the wall clock, as the apply-safe port
// stamps it (Python's datetime.now()); every stamp this hook writes itself is the build clock's.
//
// Hand-offs: the reused ports' own (a plan stamp or JSON file they do not judge, what
// build_plan's port cannot reproduce), a first_seen spelling dbGapRfAware does not read, an age
// beyond 2**53 microseconds.

import (
	"io"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbGapRfAvCtx is the facade the reused `tokopt next` / apply-safe ports read, on this build's
// paths, environment and clock.
func DbGapRfAvCtx(c *dbcore.DbCtx) *AvCtx {
	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env, Stderr: io.Discard}
	e := dbDetectColEnv(c)
	return &AvCtx{C: sc, Db: c, Sc: &keepwarm.McScEnv{C: sc, E: e, Dk: &keepwarm.DkModCtx{E: e, Snap: c.SnapshotDir}}}
}

// dbGapRfNext mirrors next_actions.on_savings_refresh(facade, summary).
func dbGapRfNext(c *dbcore.DbCtx, summary pyx.JsonObj) {
	if !dbGapRfIs30(pyx.PtQGet(summary, "period_days", int64(30))) {
		return
	}
	x := DbGapRfAvCtx(c)
	now := c.Now().UTC().Truncate(time.Microsecond) // _now(): datetime.now(timezone.utc)
	stamp := DbGapRfISO(now)
	dir := c.SnapshotDir
	cachePath := filepath.Join(dir, AvNextPlanName)
	plan, cachedAt := AvNextCachedPlan(x, cachePath, now)
	if cachedAt == nil { // plan is None
		if AvCatch(func() { plan = AvBuildPlan(x) }) != "" || plan == nil {
			plan = pyx.JsonObj{} // _call returned None
		} else if AvNextWrite(cachePath, pyx.JsonObj{{K: "computed_at", V: stamp}, {K: "plan", V: plan}}) != nil {
			dbGapRfRaise("OSError")
		}
	}
	report := AvNextBuildReport(summary, stamp, plan, DbGapRfPool(c))
	result := AvNextResult(x, report, true)

	var ident any
	var amount float64
	found := false
	actions, _ := pyx.PtQGet(result, "actions", nil).([]any)
	for _, v := range actions {
		a := v.(pyx.JsonObj)
		if net, isNum := pyx.PtQGet(a, "net_usd_month", nil).(float64); isNum && pyx.PtQGet(a, "bound", nil) == "firm" {
			ident, amount, found = pyx.PtQGet(a, "id", nil), net, true
			break
		}
	}
	historyPath := filepath.Join(dir, "next_action_history.json")
	history := AvNextRead(historyPath)
	output := pyx.JsonObj{}
	if found && amount >= 5 {
		id := ident.(string) // the candidate ids _report builds
		fresh := pyx.JsonObj{{K: "first_seen", V: stamp}, {K: "net_usd_month", V: amount}}
		record, has := pyx.JsonObjGet(history, id)
		if !has {
			record = pyx.JsonObj{} // history.get(ident, {})
		}
		age, old, ok := dbGapRfRecordAge(c, record, now)
		if !ok {
			age, old, record = 0, amount, fresh
		}
		if amount >= 2*old || age >= 37 {
			record, age = fresh, 0
		}
		history = quality.JsonObjSet(history, id, record)
		if age < 7 {
			short := "+$" + AvCommaFixed(amount, 0) + "/mo ready: /token-optimizer:next"
			output = pyx.JsonObj{{K: "id", V: id}, {K: "short", V: pyx.RuneHead(short, 40)}, {K: "net_usd_month", V: amount},
				{K: "first_seen", V: pyx.PtQGet(record.(pyx.JsonObj), "first_seen", nil)}, {K: "computed_at", V: stamp}}
		}
	}
	if AvNextWrite(historyPath, history) != nil {
		dbGapRfRaise("OSError")
	}
	if AvNextWrite(filepath.Join(dir, "next_action.json"), output) != nil {
		dbGapRfRaise("OSError")
	}
}

// dbGapRfIs30 is `value == 30` (the opposite of `!= 30`) for a payload value.
func dbGapRfIs30(v any) bool {
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		return false
	}
	if n.IsF {
		return n.F == 30
	}
	return n.I == 30
}

// DbGapRfPool is _call('cold_guard', 'pool', facade): resolve(facade, now), then
// _opportunity(facade, 30); nil where it raised.
func DbGapRfPool(c *dbcore.DbCtx) (pool any) {
	if AvCatch(func() {
		DbSvEstColdResolve(c)
		drops := DbSvCoreCacheDropSavings(c, 30)
		dollars := 0.0
		if v := pyx.PtQGet(drops, "cost_saved_usd", nil); pyx.PtQTruthy(v) {
			dollars = AvFloatOf(v)
		}
		pool = pyx.JsonObj{{K: "days", V: int64(30)}, {K: "events", V: AvIntOr0(pyx.PtQGet(drops, "est_drops", nil))},
			{K: "cost_saved_usd", V: dollars}}
	}) != "" {
		return nil
	}
	return pool
}

// dbGapRfRecordAge is the try block of on_savings_refresh: the age in days of record's
// first_seen and float(record['net_usd_month']); ok=false where it raises KeyError,
// ValueError or TypeError.
func dbGapRfRecordAge(c *dbcore.DbCtx, record any, now time.Time) (float64, float64, bool) {
	rec, isDict := record.(pyx.JsonObj)
	if !isDict {
		return 0, 0, false // a list, str, number or None indexed by a str: TypeError
	}
	v, has := pyx.JsonObjGet(rec, "first_seen")
	if !has {
		return 0, 0, false
	}
	first, ok := dbGapRfAware(c, v)
	if !ok {
		return 0, 0, false
	}
	us := now.UnixMicro() - first.UnixMicro()
	if us >= 1<<53 || us <= -(1<<53) {
		pyx.PtQFail("db_gap_refresh_next_age_range")
	}
	age := float64(us) / 1e6 / 86400 // timedelta.total_seconds() / 86400
	amount, has := pyx.JsonObjGet(rec, "net_usd_month")
	if !has {
		return 0, 0, false
	}
	old, st := pyx.FloatAny(amount)
	if st != pyx.FloatOK {
		return 0, 0, false
	}
	return age, old, true // float('nan') stays NaN: the comparisons after it are False, as in Python
}
