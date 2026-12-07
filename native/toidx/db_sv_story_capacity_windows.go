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

func init() {
	dbRegister(dbUnit{
		ID:    "savings-story-capacity",
		Keys:  []string{"savings.capacity_gain"},
		Deps:  []string{"savings-core", "savings-routing", "savings-story", "savings-closes"},
		Build: dbSvCapBuild,
	})
}

func dbSvCapBuild(c *dbCtx) (out pyObj, err error) {
	defer dbSvStoryGuard()
	s := pyObj{}
	for _, dep := range []string{"savings-core", "savings-routing", "savings-story", "savings-closes"} {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(pyObj)
		for _, kv := range o {
			s = append(s, pyKV{kv.k[len("savings."):], kv.v})
		}
	}
	var gain any
	if dbSvStoryCatch(func() { gain = dbSvCapCompute(s) }) {
		gain = nil
	}
	if gain == nil {
		return pyObj{}, nil
	}
	return pyObj{{"savings.capacity_gain", gain}}, nil
}

// dbSvCapNum is pilot_report._num(value): float(value), 0.0 where that raises.
func dbSvCapNum(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_story_float_of_blob")
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return 0.0
	}
	return f
}

// dbSvCapWindowDays is capacity_gain._window_days(savings).
func dbSvCapWindowDays(s pyObj) int64 {
	si := dbSvStoryOrDict(dbSvStoryGet(s, "since_install"))
	tracked, ok := dbPricingIntOrSkip(dbSvStoryGet(si, "days"))
	if !ok {
		tracked = 0
	}
	period := int64(30)
	if v := dbSvStoryGet(s, "period_days"); ptQTruthy(v) {
		if n, ok := dbPricingIntStrict(v); ok {
			period = n
		}
	}
	if tracked > 0 {
		return max(1, min(period, tracked))
	}
	return max(1, period)
}

// dbSvCapCompute mirrors capacity_gain.compute(savings): nil is None.
func dbSvCapCompute(s pyObj) any {
	days := dbSvCapWindowDays(s)
	if pct, basis, ok := dbSvCapCapacity(dbSvStoryGet(s, "before_after")); ok && pct > 0 {
		return pyObj{{"pct", pct}, {"basis", basis}, {"window_days", days}, {"kind", "before_after"}}
	}
	if alt := dbSvCapAlt(s, days); alt != nil {
		if pct := dbSvStoryGet(alt, "capacity_pct").(int64); pct > 0 {
			return pyObj{{"pct", pct}, {"basis", dbSvStoryGet(alt, "basis")}, {"window_days", days},
				{"kind", "same_budget"}}
		}
	}
	return nil
}

// dbSvCapCapacity mirrors pilot_report._capacity(before_after); ok=false is (None, None).
func dbSvCapCapacity(v any) (int64, string, bool) {
	ba, _ := v.(pyObj)
	actual := dbSvCapNum(dbSvStoryGet(ba, "actual_monthly_usd"))
	before := dbSvCapNum(dbSvStoryGet(ba, "counterfactual_monthly_usd"))
	if dbSvStoryGet(ba, "transformation_state") != "ok" || !(actual > 0 && before > actual) {
		return 0, "", false
	}
	pct := pyRound0(pyFl(float64(float64(before/actual-1.0) * 100)))
	prov := dbSvStoryOrDict(dbSvStoryGet(ba, "baseline_provenance"))
	if dbSvStoryGet(prov, "coverage") == "pre_install" {
		return pct, "your 30 days before install", true
	}
	return pct, "your earliest tracked month (fallback window)", true
}

// dbSvCapAlt mirrors pilot_report._capacity_alt(data, days): nil is None.
func dbSvCapAlt(s pyObj, days int64) pyObj {
	ba := dbSvStoryOrDict(dbSvStoryGet(s, "before_after"))
	actual := dbSvCapNum(dbSvStoryGet(ba, "actual_monthly_usd"))
	saved, has := dbSvCapWindowSaved(s)
	if actual <= 0 || !has || saved <= 0 || days == 0 {
		return nil
	}
	saved = float64(saved*30.0) / pyI(days).float()
	denominator := float64(actual + saved)
	if denominator <= 0 {
		return nil
	}
	share := saved / denominator
	if !(0 < share && share < 1) {
		return nil
	}
	pct := pyRound0(pyFl(float64(float64(1/(1-share)-1) * 100)))
	return pyObj{{"capacity_pct", pct}, {"basis", "same budget, 1/(1-s) the work"}, {"window_days", days}}
}

// dbSvCapWindowSaved is _window_split(data)["saved_usd"]; has=false is None.
func dbSvCapWindowSaved(s pyObj) (float64, bool) {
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
func dbSvCapActionEstimated(action pyObj) float64 {
	display := dbSvStoryOrDict(dbSvStoryGet(action, "display"))
	if est, isDict := dbSvStoryGet(display, "estimates_usd").(pyObj); isDict {
		vals := make([]pyNum, len(est))
		for i, kv := range est {
			vals[i] = pyFl(dbSvCapNum(kv.v))
		}
		return pySumN(vals...).float()
	}
	if v := dbSvStoryGet(action, "estimated_usd"); v != nil {
		return dbSvCapNum(v)
	}
	ptQFail("db_sv_story_capacity_estimates") // the payload's action_savings always has a display
	return 0
}

// dbSvCapActionMeasured mirrors pilot_report._action_measured_usd(action, estimated).
func dbSvCapActionMeasured(action pyObj, estimated float64) (float64, bool) {
	display := dbSvStoryOrDict(dbSvStoryGet(action, "display"))
	if comps, isDict := dbSvStoryGet(display, "components_usd").(pyObj); isDict {
		found := false
		for _, k := range []string{"logged", "class_premium", "reread"} {
			if _, has := pyObjGet(comps, k); has {
				found = true
			}
		}
		if found {
			var vals []pyNum
			for _, k := range []string{"logged", "class_premium", "reread"} {
				vals = append(vals, pyFl(dbSvCapNum(dbSvStoryGet(comps, k))))
			}
			return pySumN(vals...).float(), true
		}
	}
	ptQFail("db_sv_story_capacity_components") // the payload's action_savings always has them
	return 0, false
}
