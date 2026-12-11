//go:build windows

package main

// db_sv_story_capacity_windows.go: savings.capacity_gain (unit "savings-story-capacity"),
// which generate_standalone_dashboard attaches to the finished savings payload
// (capacity_gain.attach(savings_data)).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	capacity_gain.attach / compute / _window_days                          dbSvCapBuild
//	pilot_report._capacity / _capacity_alt / _window_split / _split_amounts /
//	  _exact_cents / _floor_saved / _action_estimated_usd / _action_measured_usd /
//	  _measured_components_usd / _routing_evidence_blocks_credit / _num     below
//
// attach catches every exception (the key stays unset); so does this unit, for the raises
// these lines reproduce.

import (
	"math"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "savings-story-capacity",
		Keys:  []string{"savings.capacity_gain"},
		Deps:  []string{"savings-core", "savings-routing", "savings-story", "savings-closes"},
		Build: dbSvCapBuild,
	})
}

func dbSvCapBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbSvStoryGuard)
	s := pyx.JsonObj{}
	for _, dep := range []string{"savings-core", "savings-routing", "savings-story", "savings-closes"} {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(pyx.JsonObj)
		for _, kv := range o {
			s = append(s, pyx.JsonKV{K: kv.K[len("savings."):], V: kv.V})
		}
	}
	var gain any
	if dbSvStoryCatch(func() { gain = dbSvCapCompute(s) }) {
		gain = nil
	}
	if gain == nil {
		return pyx.JsonObj{}, nil
	}
	return pyx.JsonObj{{K: "savings.capacity_gain", V: gain}}, nil
}

// dbSvCapNum is pilot_report._num(value): float(value), 0.0 where that raises.
func dbSvCapNum(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_story_float_of_blob")
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		return 0.0
	}
	return f
}

// dbSvCapWindowDays is capacity_gain._window_days(savings).
func dbSvCapWindowDays(s pyx.JsonObj) int64 {
	si := dbSvStoryOrDict(dbSvStoryGet(s, "since_install"))
	tracked, ok := dbcore.DbPricingIntOrSkip(dbSvStoryGet(si, "days"))
	if !ok {
		tracked = 0
	}
	period := int64(30)
	if v := dbSvStoryGet(s, "period_days"); pyx.PtQTruthy(v) {
		if n, ok := dbcore.DbPricingIntStrict(v); ok {
			period = n
		}
	}
	if tracked > 0 {
		return max(1, min(period, tracked))
	}
	return max(1, period)
}

// dbSvCapCompute mirrors capacity_gain.compute(savings): nil is None. A before/after figure
// (only when the two units of work agree, transformation_state "ok") names its unit, the
// other units that differ, and the itemized share as a floor under it; otherwise the
// same-budget figure from what Token Optimizer itemized.
func dbSvCapCompute(s pyx.JsonObj) any {
	days := dbSvCapWindowDays(s)
	alt := dbSvCapAlt(s, days)
	ba := dbSvStoryGet(s, "before_after")
	if pct, basis, ok := dbSvCapCapacity(ba); ok && pct > 0 {
		var floor any
		if alt != nil {
			if f := dbSvStoryGet(alt, "capacity_pct").(int64); f > 0 && f < pct {
				floor = f
			}
		}
		out := pyx.JsonObj{{K: "pct", V: pct}, {K: "basis", V: basis}, {K: "window_days", V: days}, {K: "kind", V: "before_after"},
			{K: "itemized_pct", V: floor}}
		return append(out, dbSvCapUnitDisclosure(ba)...)
	}
	if alt != nil {
		if pct := dbSvStoryGet(alt, "capacity_pct").(int64); pct > 0 {
			return pyx.JsonObj{{K: "pct", V: pct}, {K: "basis", V: dbSvStoryGet(alt, "basis")}, {K: "window_days", V: days},
				{K: "kind", V: "same_budget"}}
		}
	}
	return nil
}

// dbSvCapUnitDisclosure mirrors pilot_report.unit_disclosure(before_after): what the headline
// is measured per, and every other unit that differs from it by more than 10% or in
// direction. The API-call row (or the message row, when API calls lead) is listed even when
// it agrees. Empty when there is nothing to add.
func dbSvCapUnitDisclosure(v any) pyx.JsonObj {
	ba, _ := v.(pyx.JsonObj)
	wp := dbSvStoryOrDict(dbSvStoryGet(ba, "session_weight_pool"))
	pct, _, hasPct := dbSvCapCapacity(ba)
	out := pyx.JsonObj{}
	if u, ok := dbSvStoryGet(wp, "work_unit").(string); ok && u != "" {
		out = append(out, pyx.JsonKV{K: "unit", V: u})
	}
	var differing []any
	others, _ := dbSvStoryGet(wp, "other_units").([]any)
	for _, x := range others {
		other := dbSvStoryOrDict(x)
		unit := dbSvStoryGet(other, "unit")
		if pyx.PtQTruthy(dbSvStoryGet(other, "missing")) {
			if hasPct {
				differing = append(differing, pyx.JsonObj{{K: "unit", V: unit}, {K: "capacity_pct", V: nil}, {K: "missing", V: true}})
			}
			continue
		}
		value := dbSvCapNum(dbSvStoryGet(other, "capacity_pct"))
		p := float64(pct)
		base := math.Max(math.Abs(value), math.Abs(p))
		always := unit == "api_call" || unit == "message"
		if hasPct && (always || base > 0 && ((value > 0) != (p > 0) || math.Abs(value-p)/base > 0.10)) {
			row := pyx.JsonObj{{K: "unit", V: unit}, {K: "capacity_pct", V: pyx.Round0(pyx.Fl(value))}}
			if pyx.PtQTruthy(dbSvStoryGet(other, "partial")) {
				row = append(row, pyx.JsonKV{K: "partial", V: true})
			}
			differing = append(differing, row)
		}
	}
	if len(differing) > 0 {
		out = append(out, pyx.JsonKV{K: "other_units", V: differing})
	}
	return out
}

// dbSvCapCapacity mirrors pilot_report._capacity(before_after); ok=false is (None, None).
func dbSvCapCapacity(v any) (int64, string, bool) {
	ba, _ := v.(pyx.JsonObj)
	actual := dbSvCapNum(dbSvStoryGet(ba, "actual_monthly_usd"))
	before := dbSvCapNum(dbSvStoryGet(ba, "counterfactual_monthly_usd"))
	if dbSvStoryGet(ba, "transformation_state") != "ok" || !(actual > 0 && before > actual) {
		return 0, "", false
	}
	pct := pyx.Round0(pyx.Fl(float64(float64(before/actual-1.0) * 100)))
	prov := dbSvStoryOrDict(dbSvStoryGet(ba, "baseline_provenance"))
	if dbSvStoryGet(prov, "coverage") == "pre_install" {
		return pct, "your 30 days before install", true
	}
	return pct, "your earliest tracked month (fallback window)", true
}

// dbSvCapAlt mirrors pilot_report._capacity_alt(data, days): nil is None. The window's
// itemized saving over that same window's pooled spend, both as recorded: never scaled up to
// 30 days. When the baseline ran into the window the spend covers only the compared days and
// nothing says on which days the saving fell, so there is no share to show.
func dbSvCapAlt(s pyx.JsonObj, days int64) pyx.JsonObj {
	ba := dbSvStoryOrDict(dbSvStoryGet(s, "before_after"))
	actual := dbSvCapNum(dbSvStoryGet(ba, "actual_monthly_usd"))
	saved, has := dbSvCapWindowSaved(s)
	if actual <= 0 || !has || saved <= 0 || days == 0 {
		return nil
	}
	if dbSvCapClipped(ba, days, time.Now()) {
		return nil
	}
	denominator := float64(actual + saved)
	if denominator <= 0 {
		return nil
	}
	share := saved / denominator
	if !(0 < share && share < 1) {
		return nil
	}
	pct := pyx.Round0(pyx.Fl(float64(float64(1/(1-share)-1) * 100)))
	return pyx.JsonObj{{K: "capacity_pct", V: pct}, {K: "basis", V: "same budget, 1/(1-s) the work"}, {K: "window_days", V: days}}
}

// dbSvCapClipped: the before/after pool compared fewer days than the window (its
// compared_from is later than the window's first day), or names a start that is not a date.
func dbSvCapClipped(ba pyx.JsonObj, days int64, now time.Time) bool {
	start, _ := dbSvStoryGet(dbSvStoryOrDict(dbSvStoryGet(ba, "session_weight_pool")), "compared_from").(string)
	if start == "" {
		return false
	}
	t, err := time.ParseInLocation("2006-01-02", pyx.RuneHead(start, 10), time.Local)
	if err != nil {
		return true
	}
	compared := int64(now.Sub(t)/(24*time.Hour)) + 1
	return compared < days
}

// dbSvCapWindowSaved is _window_split(data)["saved_usd"]; has=false is None.
func dbSvCapWindowSaved(s pyx.JsonObj) (float64, bool) {
	action := dbSvStoryOrDict(dbSvStoryGet(s, "action_savings"))
	if len(action) == 0 {
		return 0, false
	}
	estimated := dbSvCapActionEstimated(action)
	measured, has := dbSvCapActionMeasured(action, estimated)
	if !has {
		return 0, false
	}
	routingData := dbSvStoryOrDict(dbSvStoryGet(s, "model_routing"))
	routing := 0.0
	if ev := dbSvStoryGet(routingData, "evidence"); ev != "pending" && ev != "unavailable" {
		routing = dbSvCapNum(dbSvStoryGet(routingData, "realized_cost_usd"))
	}
	_, target := dbSvStoryAllocateCents([]float64{measured, estimated, routing})
	saved := float64(target) / 100
	if saved < 0.0 {
		saved = 0.0
	}
	return saved, true
}

// dbSvCapActionEstimated mirrors pilot_report._action_estimated_usd(action).
func dbSvCapActionEstimated(action pyx.JsonObj) float64 {
	display := dbSvStoryOrDict(dbSvStoryGet(action, "display"))
	if est, isDict := dbSvStoryGet(display, "estimates_usd").(pyx.JsonObj); isDict {
		vals := make([]pyx.Num, len(est))
		for i, kv := range est {
			vals[i] = pyx.Fl(dbSvCapNum(kv.V))
		}
		return pyx.SumN(vals...).Float()
	}
	if v := dbSvStoryGet(action, "estimated_usd"); v != nil {
		return dbSvCapNum(v)
	}
	pyx.PtQFail("db_sv_story_capacity_estimates") // the payload's action_savings always has a display
	return 0
}

// dbSvCapActionMeasured mirrors pilot_report._action_measured_usd(action, estimated).
func dbSvCapActionMeasured(action pyx.JsonObj, estimated float64) (float64, bool) {
	display := dbSvStoryOrDict(dbSvStoryGet(action, "display"))
	if comps, isDict := dbSvStoryGet(display, "components_usd").(pyx.JsonObj); isDict {
		found := false
		for _, k := range []string{"logged", "class_premium", "reread"} {
			if _, has := pyx.JsonObjGet(comps, k); has {
				found = true
			}
		}
		if found {
			var vals []pyx.Num
			for _, k := range []string{"logged", "class_premium", "reread"} {
				vals = append(vals, pyx.Fl(dbSvCapNum(dbSvStoryGet(comps, k))))
			}
			return pyx.SumN(vals...).Float(), true
		}
	}
	pyx.PtQFail("db_sv_story_capacity_components") // the payload's action_savings always has them
	return 0, false
}
