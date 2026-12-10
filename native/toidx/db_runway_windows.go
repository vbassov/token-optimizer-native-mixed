//go:build windows

package main

// db_runway_windows.go: the subscription runway card (unit "runway", key "runway"), as
// generate_standalone_dashboard computes it: savings.runway_snapshot(days=30,
// token_headline=savings_data.get("token_headline")).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings.runway_snapshot (and its _window_overage_usd)  dbRunwaySnapshot / dbRunwayOverage
//	_measure/savings._runway_routing_lever / _routing_direction     dbRunwayRoutingLever / dbRunwayDirection
//	_measure/savings._weekly_full_savings / _positive_full_value    dbRunwayWeeklySignal
//	_measure/cache_policy._keepwarm_read_meters                      dbRunwayReadMeters
//	_measure/savings_story.last_known_windows                        dbRunwayLastKnown
//	_measure/headline.input_traffic, savings._runway_saved_tokens, runway_all_in.safe_extra_work /
//	  extra_work, limit_units.plan_limits_summary / limit_units / model_card_ratios /
//	  net_delta_reread_tokens                                        db_runway_ledger_windows.go
//	_measure/savings._counted_window_summary, counted_orphans.window_events
//	                                                                 db_runway_counted_windows.go
//
// Order: the runway is the last producer call. The savings units have run and savings-closes
// resolved the held cold-guard prompts (dbSvEstColdRefresh), so:
//   - safe_extra_work's _get_merged_savings(30) is the build memo's deep copy of the first
//     30-day merged view: the cold_guard_estimated from before the refresh (dbSvEstMerged's
//     memo);
//   - plan_limits_summary's cold_guard.estimate(days=30) and the weekly window's merged view
//     (skip_comparison: a new memo key) take the estimate afresh.
//
// runway_snapshot catches every exception (None): a raise these lines reproduce (dbRunwayExc,
// the since-install helpers' dbSvStoryExc) gives a nil card. A hand-off of the reused code stays
// a hand-off (ptQFail).
//
// Writes, as Python does: weekly_full_value.json (the 60-second weekly whole-workload cache,
// atomic replace, no lock) when the weekly work-unit pool is priced and the methods agree, and
// workload_anchor.json through the pool's first anchor capture (db_sv_route_wp_windows.go).
//
// Hand-offs beyond odd value types: a timestamp near the edges of the Windows time range and
// the reused units' hand-offs. _counted_refresh_native only warms the native cache and never
// raises; it is not ported.

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// dbRunwayDeps are the units whose work Python has done when it computes the runway;
// savings-closes first (it must run before anything resolves the cold-guard markers).
var dbRunwayDeps = []string{
	"savings-closes", "savings-core", "savings-structural", "savings-counted", "savings-effect",
	"savings-estimators", "savings-routing", "savings-story",
}

func init() {
	dbRegister(dbUnit{ID: "runway", Keys: []string{"runway"}, Deps: dbRunwayDeps, Build: dbRunwayBuild})
}

// dbRunwayDays is the days generate_standalone_dashboard passes.
const dbRunwayDays = 30

// dbRunwayMinOverageUSD is measure._MIN_OVERAGE_USD_SHOWN.
const dbRunwayMinOverageUSD = 10.0

// dbRunwayMeterStaleSeconds is measure._KEEPWARM_METER_STALE_SECONDS.
const dbRunwayMeterStaleSeconds = 1800

const dbRunwayProxy = "Your window usage is measured; the “without” " +
	"comparison and routing dollars are estimated (the provider " +
	"does not publish how it weights models inside a window, so " +
	"public per-class API rates stand in). Per-window dollars reuse " +
	"the metered savings ledger (context tokens never sent, priced " +
	"at input rates, plus a routing estimate) and are not derived " +
	"from the throughput multipliers."

func dbRunwayBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbRunwayGuard()
	var story any
	for _, dep := range dbRunwayDeps {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		if dep == "savings-story" {
			story = res
		}
	}
	headline, _ := dbGet(story, "savings.token_headline")
	th, isDict := headline.(jsonObj)
	if !isDict {
		ptQFail("db_runway_token_headline")
	}
	dbSvEstColdRefresh(c) // done by savings-closes: the markers are resolved by now
	var snap any
	if dbRunwayCatch(func() { snap = dbRunwaySnapshot(c, th) }) {
		snap = nil
	}
	return jsonObj{{"runway", snap}}, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

// dbRunwayExc is a Python exception on its way to runway_snapshot's (or an inner) except clause.
type dbRunwayExc struct{ what string }

func dbRunwayRaise(what string) { panic(dbRunwayExc{what}) }

// dbRunwayCatch runs fn as `try: ... except Exception:`; caught=true when it raised.
func dbRunwayCatch(fn func()) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case dbRunwayExc, dbSvStoryExc:
				caught = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// dbRunwayGuard turns a hand-off of the reused code into ptQFail.
func dbRunwayGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_runway_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_runway_db_error")
	case fallbackErr:
		ptQFail("db_runway_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_runway_uncaught_" + colReasonSlug(r.what))
	case dbCacheRaise:
		ptQFail("db_runway_uncaught_" + colReasonSlug(r.why))
	case dbSvRouteRaise:
		ptQFail("db_runway_uncaught_" + r.kind)
	case dbEffectRaise:
		ptQFail("db_runway_uncaught_" + colReasonSlug(r.class))
	case colCtdAbort:
		ptQFail("db_runway_uncaught_counted")
	case dbRunwayExc:
		ptQFail("db_runway_uncaught_" + r.what) // never escapes a dbRunwayCatch; kept as a guard
	case dbSvStoryExc:
		ptQFail("db_runway_uncaught_" + r.what)
	default:
		panic(r)
	}
}

// ---- value helpers -------------------------------------------------------------------------

// dbRunwayGet is d.get(k) (nil when absent).
func dbRunwayGet(d jsonObj, k string) any {
	v, _ := jsonObjGet(d, k)
	return v
}

// dbRunwayFloatOr0 is float(v or 0.0) with TypeError / ValueError raised.
func dbRunwayFloatOr0(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_runway_float_of_blob")
	}
	if !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		dbRunwayRaise("float")
	}
	return f
}

// dbRunwayIntOr0 is int(v or 0) with TypeError / ValueError raised.
func dbRunwayIntOr0(v any) int64 {
	n, ok := dbPricingIntOrSkip(v)
	if !ok {
		dbRunwayRaise("int")
	}
	return n
}

// dbRunwayRound is round(f, nd) of a float.
func dbRunwayRound(f float64, nd int) float64 { return pyRoundN(pyFl(f), nd).f }

// dbRunwayReadJSON is json.loads(Path(path).read_text(encoding="utf-8")); ok=false where that
// raises OSError or ValueError (a missing file, a directory, bad UTF-8, a BOM, bad JSON).
func dbRunwayReadJSON(path string) (any, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return nil, false
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, false // json.loads: "Unexpected UTF-8 BOM"
	}
	v, err := jsonLoads(dkModUniversal(string(raw)))
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return nil, false
		}
		ptQFail("db_runway_json_unsure")
	}
	return v, true
}

// ---- timestamps ----------------------------------------------------------------------------

const (
	dbRunwayStampOK = iota
	dbRunwayStampOSError
)

// dbRunwayStampRange classifies datetime.fromtimestamp(r[, timezone.utc]) on Windows: OK,
// OSError (gmtime_s / localtime_s refuse the time), or OverflowError (raised: no time_t). The
// band near the edges, where the local-time fold check and the zone offset decide, hands off.
func dbRunwayStampRange(r float64) int {
	switch {
	case r != r:
		ptQFail("db_runway_timestamp_nan")
	case math.IsInf(r, 0) || math.Abs(r) >= 9.3e18:
		dbRunwayRaise("overflow")
	case r >= 172800 && r <= 32503680000:
		return dbRunwayStampOK
	case (r < -1 && r > -9e18) || (r >= 32537000000 && r < 9e18):
		return dbRunwayStampOSError
	}
	ptQFail("db_runway_timestamp_range")
	return 0
}

// dbRunwayEpochUS is the microsecond a datetime.fromtimestamp(ep) holds (rounded half-even).
func dbRunwayEpochUS(ep float64) int64 {
	intpart, frac := math.Modf(ep)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		us -= 1e6
		intpart++
	} else if us < 0 {
		us += 1e6
		intpart--
	}
	return int64(intpart)*1_000_000 + int64(us)
}

// dbRunwayWeekSince is datetime.fromtimestamp(float(resets_at) - 7 * 24 * 3600).isoformat(),
// "" where it raises ValueError / OSError (or resets_at is None).
func dbRunwayWeekSince(c *dbCtx, resets any) string {
	if resets == nil {
		return ""
	}
	ws := float64(resets.(float64) - 604800)
	if dbRunwayStampRange(ws) != dbRunwayStampOK {
		return ""
	}
	return dbSvEstFromTimestampISO(ws, c.Loc)
}

// ---- _keepwarm_read_meters -----------------------------------------------------------------

// dbRunwayMeters is the dict _keepwarm_read_meters returns (float64 or nil fields).
type dbRunwayMeters struct {
	available, stale          bool
	fh, sd, sdResets, ts, age any
}

func dbRunwayReadMeters(c *dbCtx, now float64) dbRunwayMeters {
	out := dbRunwayMeters{stale: true}
	v, ok := dbRunwayReadJSON(filepath.Join(c.RuntimeDir, "token-optimizer", "rate-limits.json"))
	if !ok {
		return out
	}
	data, isDict := v.(jsonObj)
	if !isDict {
		return out
	}
	fiveHour, sevenDay := dbRunwayGet(data, "five_hour"), dbRunwayGet(data, "seven_day")
	fh := dbRunwayPct(fiveHour)
	sd := dbRunwayPct(sevenDay)
	sdResets := dbRunwayResetsAt(c, sevenDay)
	ts, isNum := ptQNumOf(dbRunwayGet(data, "timestamp"))
	if isNum && pyGT(ts, pyFl(1e12)) {
		ts = pyDivN(ts, pyFl(1000.0)) // ms epoch -> s
	}
	if isNum {
		age := pyMaxN(pyFl(0.0), pyFl(float64(now-ts.float()))).f
		out.age = age
		out.stale = age > dbRunwayMeterStaleSeconds
		out.ts = ts.float()
	}
	out.available = fh != nil || sd != nil
	out.fh, out.sd, out.sdResets = fh, sd, sdResets
	return out
}

// dbRunwayPct is _pct(win): max(0.0, min(100.0, float(used_percentage))) or None.
func dbRunwayPct(win any) any {
	w, isDict := win.(jsonObj)
	if !isDict {
		return nil
	}
	n, isNum := ptQNumOf(dbRunwayGet(w, "used_percentage"))
	if !isNum || (n.isF && n.f != n.f) {
		return nil
	}
	return pyMaxN(pyFl(0.0), pyMinN(pyFl(100.0), pyFl(n.float()))).f
}

// dbRunwayResetsAt is _resets_at(win): epoch seconds of a number or an ISO string, or None.
func dbRunwayResetsAt(c *dbCtx, win any) any {
	w, isDict := win.(jsonObj)
	if !isDict {
		return nil
	}
	ra := dbRunwayGet(w, "resets_at")
	if n, isNum := ptQNumOf(ra); isNum {
		if pyGT(n, pyI(0)) {
			return n.float() // NaN fails the > 0 test
		}
		return nil
	}
	s, isStr := ra.(string)
	if !isStr {
		return nil
	}
	ep, st := c.Env.isoEpoch(strings.ReplaceAll(s, "Z", "+00:00"), false)
	switch st {
	case ptQISOOK:
		return ep
	case ptQISOInvalid:
		return nil
	}
	ptQFail("db_runway_resets_at_iso")
	return nil
}

// ---- _weekly_full_savings ------------------------------------------------------------------

// dbRunwayWeeklySignal is bool(_weekly_full_savings(resets_at, now=None)).
func dbRunwayWeeklySignal(c *dbCtx, resets any, now float64) bool {
	if resets == nil {
		return false
	}
	r := resets.(float64)
	endUS := dbRunwayEpochUS(now)
	if dbRunwayStampRange(r) != dbRunwayStampOK {
		return false // OSError: caught
	}
	startUS := dbRunwayEpochUS(r) - 7*86400*1_000_000
	if startUS >= endUS || float64(endUS)/1e6 >= r {
		return false
	}
	var anchor any
	if st, err := os.Stat(filepath.Join(c.SnapshotDir, "workload_anchor.json")); err == nil {
		anchor = st.ModTime().UnixNano()
	}
	cachePath := filepath.Join(c.SnapshotDir, "weekly_full_value.json")
	if _, err := os.Stat(cachePath); err == nil {
		if hit, value := dbRunwayWeeklyCache(c, cachePath, endUS, dbCountedISOUTC(startUS), anchor); hit {
			return dbRunwayPositive(value)
		}
	}
	startISO, endISO := dbCountedISOUTC(startUS), dbCountedISOUTC(endUS)
	pool, keyErr := dbRunwayWeeklyPool(c, startISO, startUS, endUS)
	if keyErr || !pool.verdict() {
		// KeyError: caught; no pool; the two work-unit methods are not both covered or
		// disagree: the caller falls back to counted savings.
		return false
	}
	saving := pyMaxN(pyFl(0.0), pyMinN(pyFl(pool.transformation), pyFl(pool.actual))).f
	// The comparison covers only the days after the baseline; the subscription week
	// (start/end, reset) is reported apart from what was compared.
	compared := dbSvRouteActWin{startUS, endUS}
	if pool.comparedFrom != "" {
		if w, ok := dbSvRouteClipWindow(c, compared, pool.comparedFrom); ok {
			compared = w
		}
	}
	value := jsonObj{
		{"saved_usd", dbRunwayRound(saving, 2)}, {"start", startISO}, {"end", endISO},
		{"resets_at", r},
		{"compared_start", dbCountedISOUTC(compared.startUS)}, {"compared_end", dbCountedISOUTC(compared.endUS)},
		{"method", "full workload"},
		{"uncapped_usd", dbRunwayRound(pool.transformation, 2)},
		{"actual_usd", dbRunwayRound(pool.actual, 2)},
		{"counterfactual_usd", dbRunwayRound(pool.cf, 2)},
		{"units", pool.nUnits.value()}, {"work_unit", pool.unit},
	}
	if pool.unit == "api_call" {
		value = append(value, jsonKV{"api_calls", pool.nUnits.value()})
	}
	value = append(value, jsonKV{"anchor_month", pool.anchorMonth}, jsonKV{"coverage", pool.coverage},
		jsonKV{"other_units", pool.otherUnitsList()})
	var stamp any
	if st, err := os.Stat(filepath.Join(c.SnapshotDir, "workload_anchor.json")); err == nil {
		stamp = st.ModTime().UnixNano()
	}
	version, err := dbVersion(c)
	if err != nil {
		ptQFail("db_runway_version")
	}
	_ = colTailWriteBaselineState(cachePath, jsonObj{ // except OSError: pass
		{"computed_at", float64(endUS) / 1e6}, {"start", startISO}, {"anchor_stamp", stamp},
		{"activity_basis", int64(3)}, {"version", version}, {"value", value},
	})
	return dbRunwayPositive(value)
}

// dbRunwayWeeklyPool is the weekly _session_weight_pool_savings(start.isoformat(), days=7,
// activity_window=(start, end)); keyErr when a KeyError escaped it (caught by the caller). Any
// other raise escaping the pool goes on to runway_snapshot's except Exception.
func dbRunwayWeeklyPool(c *dbCtx, startISO string, startUS, endUS int64) (pool *dbSvRoutePool, keyErr bool) {
	defer func() {
		if r := recover(); r != nil {
			if e, isRaise := r.(dbSvRouteRaise); isRaise {
				if e.kind == "key" {
					pool, keyErr = nil, true
					return
				}
				dbRunwayRaise(e.kind)
			}
			panic(r)
		}
	}()
	return dbSvRouteWeightPool(c, startISO, 7, &dbSvRouteActWin{startUS, endUS}), false
}

// dbRunwayWeeklyCache is the 60-second weekly_full_value.json check; hit=false where Python
// passes on to the pool (a miss, or OSError / ValueError / TypeError / KeyError).
func dbRunwayWeeklyCache(c *dbCtx, path string, endUS int64, startISO string, anchor any) (bool, any) {
	v, ok := dbRunwayReadJSON(path)
	if !ok {
		return false, nil
	}
	cached, isDict := v.(jsonObj)
	if !isDict {
		return false, nil // cached["computed_at"] on a non-dict: TypeError
	}
	computed, has := jsonObjGet(cached, "computed_at")
	if !has {
		return false, nil
	}
	f, st := pyFloatAny(computed)
	if st != pyFloatOK {
		return false, nil
	}
	age := float64(float64(endUS)/1e6 - f)
	if !(age >= 0 && age < 60) {
		return false, nil
	}
	start, has := jsonObjGet(cached, "start")
	if !has || !colCtdJSONEqStr(start, startISO) {
		return false, nil
	}
	stamp, has := jsonObjGet(cached, "anchor_stamp")
	if !has {
		return false, nil
	}
	if anchor == nil {
		if stamp != nil {
			return false, nil
		}
	} else if !colCtdJSONEqInt(stamp, anchor.(int64)) {
		return false, nil
	}
	// 3: the agreement rule and the compared interval; older entries are recomputed.
	if !colCtdJSONEqInt(dbRunwayGet(cached, "activity_basis"), 3) {
		return false, nil
	}
	version, has := jsonObjGet(cached, "version")
	if !has {
		return false, nil
	}
	want, err := dbVersion(c)
	if err != nil {
		ptQFail("db_runway_version")
	}
	if !colCtdJSONEqStr(version, want) {
		return false, nil
	}
	value, has := jsonObjGet(cached, "value")
	if !has {
		return false, nil
	}
	return true, value
}

// dbRunwayPositive is bool(_positive_full_value(value)).
func dbRunwayPositive(value any) bool {
	if !ptQTruthy(value) {
		return false
	}
	d, isDict := value.(jsonObj)
	if !isDict {
		dbRunwayRaise("attribute") // (value or {}).get on a truthy non-dict escapes every except
	}
	saved := dbRunwayGet(d, "saved_usd")
	if !ptQTruthy(saved) {
		return false
	}
	f, st := pyFloatAny(saved)
	return st == pyFloatOK && f > 0
}

// ---- _runway_routing_lever -----------------------------------------------------------------

// dbRunwayRouting is the dict _runway_routing_lever returns.
type dbRunwayRouting struct {
	state                    string
	factor                   any // float64 or nil
	basis, baselineSource    any
	excluded                 jsonObj
	coverage                 any
	unsplit, pending         int64
	baselineCost, actualCost any
}

func dbRunwayRoutingLever(c *dbCtx) dbRunwayRouting {
	r := dbSvRouteRecipe(c, dbRunwayDays, "") // never raises: its guard hands off
	list := func(k string) []any {
		v := dbRunwayGet(r, k)
		if !ptQTruthy(v) {
			return []any{}
		}
		switch x := v.(type) {
		case []any:
			return append([]any{}, x...)
		case []string:
			out := make([]any, len(x))
			for i, s := range x {
				out[i] = s
			}
			return out
		}
		ptQFail("db_runway_routing_models_not_a_list")
		return nil
	}
	out := dbRunwayRouting{state: "unavailable"}
	out.basis = dbRunwayGet(r, "realized_basis")
	out.baselineSource = dbRunwayGet(r, "baseline_source")
	out.excluded = jsonObj{{"premium", list("premium_models")}, {"unpriced", list("unpriced_models")}, {"free", list("free_models")}}
	out.coverage = dbRunwayGet(r, "compared_share")
	out.unsplit = dbRunwayIntOr0(dbRunwayGet(r, "unsplit_tokens"))
	out.pending = dbRunwayIntOr0(dbRunwayGet(r, "pending_sessions"))
	out.baselineCost = dbRunwayGet(r, "standardized_baseline_cost_usd")
	out.actualCost = dbRunwayGet(r, "standardized_actual_cost_usd")
	evidence := dbRunwayGet(r, "evidence")
	if colCtdJSONEqStr(evidence, "pending") {
		out.state = "pending"
		return out
	}
	base := dbRunwayFloatOr0(out.baselineCost)
	actual := dbRunwayFloatOr0(out.actualCost)
	if colCtdJSONEqStr(evidence, "estimated") && base > 0 && actual > 0 {
		out.state = "estimated"
		out.factor = float64(base / actual)
	}
	return out
}

// dbRunwayDirection is _routing_direction(factor).
func dbRunwayDirection(factor any) any {
	if factor == nil {
		return nil
	}
	switch f := factor.(float64); {
	case f > 1:
		return "lighter"
	case f < 1:
		return "heavier"
	}
	return "unchanged"
}

// ---- _window_overage_usd -------------------------------------------------------------------

// dbRunwayWeek is one _overage_cache tuple (ctx, rt, repriced, counted_window, est_added).
type dbRunwayWeek struct {
	ctx, rt                     float64
	repriced, counted, estAdded bool
}

// dbRunwayOverage holds _overage_cache and _overage_pricing. Only the weekly span reaches the
// cache, so its key is the aligned since ("" is the rolling key 7).
type dbRunwayOverage struct {
	c       *dbCtx
	cache   map[string]*dbRunwayWeek
	pricing map[string]jsonObj
}

// usd is _window_overage_usd(span_h, resets_at): (round(total, 2), tier) or (None, None).
func (o *dbRunwayOverage) usd(spanH int64, resets any) (any, any) {
	if spanH < 24 {
		return nil, nil
	}
	since := dbRunwayWeekSince(o.c, resets)
	w, ok := o.cache[since]
	if !ok {
		w = o.compute(since)
		o.cache[since] = w
	}
	total := float64(w.ctx + w.rt)
	if total < dbRunwayMinOverageUSD {
		return nil, nil
	}
	tier := "measured"
	if w.rt > 0 || w.repriced || w.estAdded {
		tier = "estimated"
	}
	return dbRunwayRound(total, 2), tier
}

func (o *dbRunwayOverage) compute(since string) *dbRunwayWeek {
	c := o.c
	w := &dbRunwayWeek{}
	mergedCtx, estAdd := 0.0, 0.0
	dbRunwayCatch(func() {
		// _get_merged_savings(days=7, since=since_iso) under skip_comparison: a new memo key,
		// so its cold-guard estimate is taken after the markers were resolved.
		wm := dbSvStoryInstallFull(c, 7, since, true)
		mergedCtx = dbSvStoryFloatExc(ptQGet(wm, "total_cost_usd", 0.0))
		w.rt = dbSvStoryFloatExc(ptQGet(dbSvStoryOrDict(dbRunwayGet(wm, "model_routing")), "realized_cost_usd", 0.0))
		w.repriced = ptQTruthy(dbRunwayGet(wm, "repriced_to_session_mix"))
		lean := dbSvStoryFloatExc(dbRunwayGet(dbSvStoryOrDict(dbRunwayGet(wm, "resume_lean_verified")), "cost_saved_usd"))
		cold := dbSvStoryFloatExc(dbRunwayGet(dbSvStoryOrDict(dbRunwayGet(wm, "cold_guard_estimated")), "cost_saved_usd"))
		estAdd = float64(pyMaxN(pyFl(0.0), pyFl(lean)).f + cold)
	})
	counted := false
	dbRunwayCatch(func() {
		db := dbSvCoreDB(c)
		endUS := c.Now().UnixMicro()
		startUS, startOK := endUS-7*86400*1_000_000, true
		if since != "" {
			startUS, startOK = colCtdEventUTC(since)
		}
		cw := dbRunwayCountedWindow(c, db, startUS, startOK, endUS)
		o.pricing[since] = cw.pricing()
		if cw.available {
			w.ctx = float64(mergedCtx + cw.rereadUSD)
			counted = true
		}
	})
	if !counted {
		w.ctx = mergedCtx
	}
	w.ctx = float64(w.ctx + estAdd)
	w.estAdded = estAdd != 0.0
	w.counted = counted
	return w
}

// ---- runway_snapshot -----------------------------------------------------------------------

// dbRunwaySnapshot is runway_snapshot(days=30, token_headline=th); nil is None.
func dbRunwaySnapshot(c *dbCtx, th jsonObj) any {
	now := dbEpoch(c.Now())
	m := dbRunwayReadMeters(c, now)
	meterStale := m.stale || !m.available
	weekly := dbRunwayWeeklySignal(c, m.sdResets, now)

	traffic, saved, ok := dbRunwayLedger(c)
	if !ok || traffic.tokens <= 0 {
		return nil
	}
	consumed := traffic.tokens
	direct := dbRunwaySafeExtraWork(c)
	plan := dbRunwayPlanLimits(c)
	ctxSavedV, has := jsonObjGet(th, "total_tokens")
	if !has {
		dbRunwayRaise("key")
	}
	ctxSaved, isNum := ptQNumOf(ctxSavedV)
	if !isNum || ctxSaved.isF {
		ptQFail("db_runway_headline_total_type")
	}
	ctxMult := pyDivN(pyAddN(pyI(consumed), ctxSaved), pyI(consumed)).f

	routing := dbRunwayRoutingLever(c)
	factor := 1.0
	if routing.factor != nil {
		factor = routing.factor.(float64)
	}
	mult := float64(ctxMult * pyMaxN(pyFl(1.0), pyFl(factor)).f)
	dp := pyI(0) // direct_pct or 0
	if direct != nil && direct.(float64) != 0 {
		dp = pyFl(direct.(float64))
	}
	if pyLT(pyAddN(pyFl(mult), pyDivN(dp, pyI(100))), pyFl(1.02)) && !weekly {
		return nil
	}

	ov := &dbRunwayOverage{c: c, cache: map[string]*dbRunwayWeek{}, pricing: map[string]jsonObj{}}
	windows := []any{}
	for _, wd := range []struct {
		key, label string
		span       int64
		used       any
	}{{"five_hour", "5h", 5, m.fh}, {"seven_day", "7d", 168, m.sd}} {
		if wd.used == nil {
			continue
		}
		if m.age != nil && m.age.(float64) > float64(wd.span*3600) {
			continue
		}
		used := wd.used.(float64)
		cf := pyMinN(pyFl(100.0), pyFl(float64(used*mult))).f
		headNow := pyMaxN(pyFl(0.0), pyFl(float64(100.0-used))).f
		headCF := pyMaxN(pyFl(0.0), pyFl(float64(100.0-cf))).f
		var resets any
		if wd.key == "seven_day" {
			resets = m.sdResets
		}
		usd, tier := ov.usd(wd.span, resets)
		var multiple any
		if headCF > 0.5 {
			multiple = dbRunwayRound(float64(headNow/headCF), 1)
		}
		windows = append(windows, jsonObj{
			{"key", wd.key}, {"label", wd.label}, {"span_hours", wd.span},
			{"used_pct", dbRunwayRound(used, 1)},
			{"headroom_pct", dbRunwayRound(headNow, 1)},
			{"without_used_pct", dbRunwayRound(cf, 1)},
			{"without_headroom_pct", dbRunwayRound(headCF, 1)},
			{"headroom_multiple", multiple},
			{"would_be_capped", headCF <= 0.5},
			{"saved_usd", usd},
			{"saved_usd_tier", tier},
			{"full_value", nil},
		})
	}
	// The weekly spine: the aligned key, then _window_overage_usd(168) unconditionally (a cache
	// hit when the 7d window rendered above).
	wkSince := dbRunwayWeekSince(c, m.sdResets)
	ov.usd(168, m.sdResets)
	wk := dbRunwayWeek{}
	if w, ok := ov.cache[wkSince]; ok {
		wk = *w
	}
	if float64(wk.ctx+wk.rt) < dbRunwayMinOverageUSD {
		wk.ctx, wk.rt = 0.0, 0.0
	}
	var savedTier any
	if !(wk.ctx <= 0 && wk.rt <= 0) {
		savedTier = "measured"
		if wk.rt > 0 || wk.repriced || wk.estAdded {
			savedTier = "estimated"
		}
	}
	counted, ok := ov.pricing[wkSince]
	if !ok {
		counted = jsonObj{}
	}
	basis := "flat savings ledger fallback"
	if wk.counted {
		basis = "counted transcript window"
	}
	var routingMult any
	if routing.factor != nil {
		routingMult = dbRunwayRound(factor, 3)
	}
	return jsonObj{
		{"available", true},
		{"tier", "estimated"},
		{"multiplier", dbRunwayRound(mult, 2)},
		{"context_multiplier", dbRunwayRound(ctxMult, 4)},
		{"routing_multiplier", routingMult},
		{"routing_state", routing.state},
		{"routing_direction", dbRunwayDirection(routing.factor)},
		{"routing_window_days", int64(dbRunwayDays)},
		{"routing_pending_sessions", routing.pending},
		{"routing_basis", routing.basis},
		{"routing_baseline_source", routing.baselineSource},
		{"routing_excluded_models", routing.excluded},
		{"routing_coverage", routing.coverage},
		{"routing_unsplit_tokens", routing.unsplit},
		{"routing_standardized_baseline_cost_usd", routing.baselineCost},
		{"routing_standardized_actual_cost_usd", routing.actualCost},
		{"extra_work_pct", pyRoundN(pyAddN(pyFl(float64(float64(mult-1)*100)), dp), 1).f},
		{"estimated_work_pct", pyRoundN(dp, 1).value()},
		{"tokens_consumed", consumed},
		{"tokens_consumed_basis", dbRunwayTrafficBasis},
		{"tokens_consumed_basis_complete", traffic.complete},
		{"tokens_saved", saved},
		{"context_tokens_saved", ctxSaved.i},
		{"token_headline", th},
		{"windows", windows},
		{"last_known_windows", dbRunwayLastKnown(m, mult, windows)},
		{"saved_usd_context", dbRunwayRound(wk.ctx, 2)},
		{"saved_usd_routing", dbRunwayRound(wk.rt, 2)},
		{"saved_usd_tier", savedTier},
		{"counted_pricing", counted},
		{"weekly_full_value", nil},
		{"window_savings_basis", basis},
		{"period_days", int64(dbRunwayDays)},
		{"limit_units", plan},
		{"meter_age_s", m.age},
		{"meter_ts", m.ts},
		{"meter_stale", meterStale},
		{"meter_available", m.available},
		{"proxy", dbRunwayProxy},
	}
}

// dbRunwayLastKnown is savings_story.last_known_windows(meters, mult, live).
func dbRunwayLastKnown(m dbRunwayMeters, mult float64, live []any) []any {
	if len(live) > 0 {
		return []any{}
	}
	out := []any{}
	for _, w := range []struct {
		key, label string
		used       any
	}{{"five_hour", "5h", m.fh}, {"seven_day", "7d", m.sd}} {
		if w.used == nil {
			continue
		}
		used := w.used.(float64)
		without := pyMinN(pyFl(100.0), pyFl(float64(used*mult))).f
		out = append(out, jsonObj{
			{"key", w.key}, {"label", w.label}, {"used_pct", dbRunwayRound(used, 1)},
			{"without_used_pct", dbRunwayRound(without, 1)}, {"would_be_capped", without >= 99.5},
		})
	}
	return out
}
