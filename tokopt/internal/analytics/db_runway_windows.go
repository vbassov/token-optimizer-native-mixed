//go:build windows

package analytics

// db_runway_windows.go: the subscription runway card (unit "runway", key "runway"), as
// generate_standalone_dashboard computes it: savings.runway_snapshot(days=30,
// token_headline=savings_data.get("token_headline")).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings.runway_snapshot (and its _window_overage_usd)  dbRunwaySnapshot / dbRunwayOverage
//	_measure/savings._runway_routing_lever / _routing_direction     dbRunwayRoutingLever / dbRunwayDirection
//	_measure/savings._weekly_full_savings / _positive_full_value    dbRunwayWeeklySignal
//	_measure/cache_policy._keepwarm_read_meters                      DbRunwayReadMeters
//	_measure/savings_story.last_known_windows                        dbRunwayLastKnown
//	_measure/headline.input_traffic, savings._runway_saved_tokens, runway_all_in.safe_extra_work /
//	  extra_work, limit_units.plan_limits_summary / limit_units / model_card_ratios /
//	  net_delta_reread_tokens                                        db_runway_ledger_windows.go
//	_measure/savings._counted_window_summary, counted_orphans.window_events
//	                                                                 db_runway_counted_windows.go
//
// Order: the runway is the last producer call. The savings units have run and savings-closes
// resolved the held cold-guard prompts (DbSvEstColdRefresh), so:
//   - safe_extra_work's _get_merged_savings(30) is the build memo's deep copy of the first
//     30-day merged view: the cold_guard_estimated from before the refresh (DbSvEstMerged's
//     memo);
//   - plan_limits_summary's cold_guard.estimate(days=30) and the weekly window's merged view
//     (skip_comparison: a new memo key) take the estimate afresh.
//
// runway_snapshot catches every exception (None): a raise these lines reproduce (dbcore.RunwayExc,
// the since-install helpers' dbcore.SvStoryExc) gives a nil card. A hand-off of the reused code stays
// a hand-off (pyx.Fail).
//
// Writes, as Python does: weekly_full_value.json (the 60-second weekly whole-workload cache,
// atomic replace, no lock) when the weekly work-unit pool is priced and the methods agree, and
// workload_anchor.json through the pool's first anchor capture (db_sv_route_wp_windows.go).
//
// Hand-offs beyond odd value types: a timestamp near the edges of the Windows time range and
// the reused units' hand-offs. _counted_refresh_native only warms the native cache and never
// raises; it is not ported.

import (
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbRunwayDeps are the units whose work Python has done when it computes the runway;
// savings-closes first (it must run before anything resolves the cold-guard markers).
var dbRunwayDeps = []string{
	"savings-closes", "savings-core", "savings-structural", "savings-counted", "savings-effect",
	"savings-estimators", "savings-routing", "savings-story",
}

func init() {
	dbcore.Register(dbcore.Unit{ID: "runway", Keys: []string{"runway"}, Deps: dbRunwayDeps, Build: dbRunwayBuild})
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

func dbRunwayBuild(c *dbcore.Ctx) (out pyx.Dict, err error) {
	defer dbcore.Guard(dbcore.DbRunwayGuard)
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
	headline, _ := dbcore.DbGet(story, "savings.token_headline")
	th, isDict := headline.(pyx.Dict)
	if !isDict {
		pyx.Fail("db_runway_token_headline")
	}
	DbSvEstColdRefresh(c) // done by savings-closes: the markers are resolved by now
	var snap any
	if dbRunwayCatch(func() { snap = dbRunwaySnapshot(c, th) }) {
		snap = nil
	}
	return pyx.Dict{{K: "runway", V: snap}}, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

func dbRunwayRaise(what string) { panic(dbcore.RunwayExc{What: what}) }

// dbRunwayCatch runs fn as `try: ... except Exception:`; caught=true when it raised.
func dbRunwayCatch(fn func()) bool {
	_, caught := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbcore.RunwayExc, dbcore.SvStoryExc:
			return true
		}
		return false
	})
	return caught
}

// ---- value helpers -------------------------------------------------------------------------

// dbRunwayGet is d.get(k) (nil when absent).
func dbRunwayGet(d pyx.Dict, k string) any {
	v, _ := pyx.DictGet(d, k)
	return v
}

// dbRunwayFloatOr0 is float(v or 0.0) with TypeError / ValueError raised.
func dbRunwayFloatOr0(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.Fail("db_runway_float_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		dbRunwayRaise("float")
	}
	return f
}

// dbRunwayIntOr0 is int(v or 0) with TypeError / ValueError raised.
func dbRunwayIntOr0(v any) int64 {
	n, ok := dbcore.PricingIntOrSkip(v)
	if !ok {
		dbRunwayRaise("int")
	}
	return n
}

// dbRunwayRound is round(f, nd) of a float.
func dbRunwayRound(f float64, nd int) float64 { return pyx.RoundN(pyx.Fl(f), nd).F }

// dbRunwayReadJSON is json.loads(Path(path).read_text(encoding="utf-8")); ok=false where that
// raises OSError or ValueError (a missing file, a directory, bad UTF-8, a BOM, bad JSON).
func dbRunwayReadJSON(path string) (any, bool) {
	f := platform.ReadJSONFile(path, platform.JSONFileOpts{})
	if f.State == platform.JsonFileUnsure {
		pyx.Fail("db_runway_json_unsure")
	}
	return f.V, f.State == platform.JsonFileOK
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
		pyx.Fail("db_runway_timestamp_nan")
	case math.IsInf(r, 0) || math.Abs(r) >= 9.3e18:
		dbRunwayRaise("overflow")
	case r >= 172800 && r <= 32503680000:
		return dbRunwayStampOK
	case (r < -1 && r > -9e18) || (r >= 32537000000 && r < 9e18):
		return dbRunwayStampOSError
	}
	pyx.Fail("db_runway_timestamp_range")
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
func dbRunwayWeekSince(c *dbcore.Ctx, resets any) string {
	if resets == nil {
		return ""
	}
	ws := float64(resets.(float64) - 604800)
	if dbRunwayStampRange(ws) != dbRunwayStampOK {
		return ""
	}
	return DbSvEstFromTimestampISO(ws, c.Loc)
}

// ---- _keepwarm_read_meters -----------------------------------------------------------------

// dbRunwayMeters is the dict _keepwarm_read_meters returns (float64 or nil fields).
type dbRunwayMeters struct {
	Available, Stale          bool
	Fh, Sd, sdResets, ts, Age any
}

func DbRunwayReadMeters(c *dbcore.Ctx, now float64) dbRunwayMeters {
	out := dbRunwayMeters{Stale: true}
	v, ok := dbRunwayReadJSON(filepath.Join(c.RuntimeDir, "token-optimizer", "rate-limits.json"))
	if !ok {
		return out
	}
	data, isDict := v.(pyx.Dict)
	if !isDict {
		return out
	}
	fiveHour, sevenDay := dbRunwayGet(data, "five_hour"), dbRunwayGet(data, "seven_day")
	fh := dbRunwayPct(fiveHour)
	sd := dbRunwayPct(sevenDay)
	sdResets := dbRunwayResetsAt(c, sevenDay)
	ts, isNum := pyx.NumOf(dbRunwayGet(data, "timestamp"))
	if isNum && pyx.GT(ts, pyx.Fl(1e12)) {
		ts = pyx.DivN(ts, pyx.Fl(1000.0)) // ms epoch -> s
	}
	if isNum {
		age := pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(now-ts.Float()))).F
		out.Age = age
		out.Stale = age > dbRunwayMeterStaleSeconds
		out.ts = ts.Float()
	}
	out.Available = fh != nil || sd != nil
	out.Fh, out.Sd, out.sdResets = fh, sd, sdResets
	return out
}

// dbRunwayPct is _pct(win): max(0.0, min(100.0, float(used_percentage))) or None.
func dbRunwayPct(win any) any {
	w, isDict := win.(pyx.Dict)
	if !isDict {
		return nil
	}
	n, isNum := pyx.NumOf(dbRunwayGet(w, "used_percentage"))
	if !isNum || (n.IsF && n.F != n.F) {
		return nil
	}
	return pyx.MaxN(pyx.Fl(0.0), pyx.MinN(pyx.Fl(100.0), pyx.Fl(n.Float()))).F
}

// dbRunwayResetsAt is _resets_at(win): epoch seconds of a number or an ISO string, or None.
func dbRunwayResetsAt(c *dbcore.Ctx, win any) any {
	w, isDict := win.(pyx.Dict)
	if !isDict {
		return nil
	}
	ra := dbRunwayGet(w, "resets_at")
	if n, isNum := pyx.NumOf(ra); isNum {
		if pyx.GT(n, pyx.I(0)) {
			return n.Float() // NaN fails the > 0 test
		}
		return nil
	}
	s, isStr := ra.(string)
	if !isStr {
		return nil
	}
	ep, st := quality.IsoEpoch(c.Env, strings.ReplaceAll(s, "Z", "+00:00"), false)
	switch st {
	case quality.PtQISOOK:
		return ep
	case quality.PtQISOInvalid:
		return nil
	}
	pyx.Fail("db_runway_resets_at_iso")
	return nil
}

// ---- _weekly_full_savings ------------------------------------------------------------------

// dbRunwayWeeklySignal is bool(_weekly_full_savings(resets_at, now=None)).
func dbRunwayWeeklySignal(c *dbcore.Ctx, resets any, now float64) bool {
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
	saving := pyx.MaxN(pyx.Fl(0.0), pyx.MinN(pyx.Fl(pool.Transformation), pyx.Fl(pool.actual))).F
	// The comparison covers only the days after the baseline; the subscription week
	// (start/end, reset) is reported apart from what was compared.
	compared := dbSvRouteActWin{startUS, endUS}
	if pool.comparedFrom != "" {
		if w, ok := dbSvRouteClipWindow(c, compared, pool.comparedFrom); ok {
			compared = w
		}
	}
	value := pyx.Dict{
		{K: "saved_usd", V: dbRunwayRound(saving, 2)}, {K: "start", V: startISO}, {K: "end", V: endISO},
		{K: "resets_at", V: r},
		{K: "compared_start", V: dbCountedISOUTC(compared.startUS)}, {K: "compared_end", V: dbCountedISOUTC(compared.endUS)},
		{K: "method", V: "full workload"},
		{K: "uncapped_usd", V: dbRunwayRound(pool.Transformation, 2)},
		{K: "actual_usd", V: dbRunwayRound(pool.actual, 2)},
		{K: "counterfactual_usd", V: dbRunwayRound(pool.cf, 2)},
		{K: "units", V: pool.nUnits.Value()}, {K: "work_unit", V: pool.Unit},
	}
	if pool.Unit == "api_call" {
		value = append(value, pyx.DictItem{K: "api_calls", V: pool.nUnits.Value()})
	}
	value = append(value, pyx.DictItem{K: "anchor_month", V: pool.anchorMonth}, pyx.DictItem{K: "coverage", V: pool.coverage},
		pyx.DictItem{K: "other_units", V: pool.otherUnitsList()})
	var stamp any
	if st, err := os.Stat(filepath.Join(c.SnapshotDir, "workload_anchor.json")); err == nil {
		stamp = st.ModTime().UnixNano()
	}
	version, err := dbcore.Version(c)
	if err != nil {
		pyx.Fail("db_runway_version")
	}
	_ = collect.TailWriteBaselineState(cachePath, pyx.Dict{ // except OSError: pass
		{K: "computed_at", V: float64(endUS) / 1e6}, {K: "start", V: startISO}, {K: "anchor_stamp", V: stamp},
		{K: "activity_basis", V: int64(3)}, {K: "version", V: version}, {K: "value", V: value},
	})
	return dbRunwayPositive(value)
}

// dbRunwayWeeklyPool is the weekly _session_weight_pool_savings(start.isoformat(), days=7,
// activity_window=(start, end)); keyErr when a KeyError escaped it (caught by the caller). Any
// other raise escaping the pool goes on to runway_snapshot's except Exception.
func dbRunwayWeeklyPool(c *dbcore.Ctx, startISO string, startUS, endUS int64) (pool *DbSvRoutePool, keyErr bool) {
	e, raised := platform.CatchAs[dbcore.SvRouteRaise](func() {
		pool = dbSvRouteWeightPool(c, startISO, 7, &dbSvRouteActWin{startUS, endUS})
	})
	switch {
	case !raised:
		return pool, false
	case e.Kind == "key":
		return nil, true
	}
	dbRunwayRaise(e.Kind)
	return nil, false
}

// dbRunwayWeeklyCache is the 60-second weekly_full_value.json check; hit=false where Python
// passes on to the pool (a miss, or OSError / ValueError / TypeError / KeyError).
func dbRunwayWeeklyCache(c *dbcore.Ctx, path string, endUS int64, startISO string, anchor any) (bool, any) {
	v, ok := dbRunwayReadJSON(path)
	if !ok {
		return false, nil
	}
	cached, isDict := v.(pyx.Dict)
	if !isDict {
		return false, nil // cached["computed_at"] on a non-dict: TypeError
	}
	computed, has := pyx.DictGet(cached, "computed_at")
	if !has {
		return false, nil
	}
	f, st := pyx.FloatAny(computed)
	if st != pyx.FloatOK {
		return false, nil
	}
	age := float64(float64(endUS)/1e6 - f)
	if !(age >= 0 && age < 60) {
		return false, nil
	}
	start, has := pyx.DictGet(cached, "start")
	if !has || !ledger.ColCtdJSONEqStr(start, startISO) {
		return false, nil
	}
	stamp, has := pyx.DictGet(cached, "anchor_stamp")
	if !has {
		return false, nil
	}
	if anchor == nil {
		if stamp != nil {
			return false, nil
		}
	} else if !ledger.ColCtdJSONEqInt(stamp, anchor.(int64)) {
		return false, nil
	}
	// 3: the agreement rule and the compared interval; older entries are recomputed.
	if !ledger.ColCtdJSONEqInt(dbRunwayGet(cached, "activity_basis"), 3) {
		return false, nil
	}
	version, has := pyx.DictGet(cached, "version")
	if !has {
		return false, nil
	}
	want, err := dbcore.Version(c)
	if err != nil {
		pyx.Fail("db_runway_version")
	}
	if !ledger.ColCtdJSONEqStr(version, want) {
		return false, nil
	}
	value, has := pyx.DictGet(cached, "value")
	if !has {
		return false, nil
	}
	return true, value
}

// dbRunwayPositive is bool(_positive_full_value(value)).
func dbRunwayPositive(value any) bool {
	if !pyx.PtQTruthy(value) {
		return false
	}
	d, isDict := value.(pyx.Dict)
	if !isDict {
		dbRunwayRaise("attribute") // (value or {}).get on a truthy non-dict escapes every except
	}
	saved := dbRunwayGet(d, "saved_usd")
	if !pyx.PtQTruthy(saved) {
		return false
	}
	f, st := pyx.FloatAny(saved)
	return st == pyx.FloatOK && f > 0
}

// ---- _runway_routing_lever -----------------------------------------------------------------

// dbRunwayRouting is the dict _runway_routing_lever returns.
type dbRunwayRouting struct {
	state                    string
	factor                   any // float64 or nil
	basis, baselineSource    any
	excluded                 pyx.Dict
	coverage                 any
	unsplit, pending         int64
	baselineCost, actualCost any
}

func dbRunwayRoutingLever(c *dbcore.Ctx) dbRunwayRouting {
	r := dbSvRouteRecipe(c, dbRunwayDays, "") // never raises: its guard hands off
	list := func(k string) []any {
		v := dbRunwayGet(r, k)
		if !pyx.PtQTruthy(v) {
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
		pyx.Fail("db_runway_routing_models_not_a_list")
		return nil
	}
	out := dbRunwayRouting{state: "unavailable"}
	out.basis = dbRunwayGet(r, "realized_basis")
	out.baselineSource = dbRunwayGet(r, "baseline_source")
	out.excluded = pyx.Dict{{K: "premium", V: list("premium_models")}, {K: "unpriced", V: list("unpriced_models")}, {K: "free", V: list("free_models")}}
	out.coverage = dbRunwayGet(r, "compared_share")
	out.unsplit = dbRunwayIntOr0(dbRunwayGet(r, "unsplit_tokens"))
	out.pending = dbRunwayIntOr0(dbRunwayGet(r, "pending_sessions"))
	out.baselineCost = dbRunwayGet(r, "standardized_baseline_cost_usd")
	out.actualCost = dbRunwayGet(r, "standardized_actual_cost_usd")
	evidence := dbRunwayGet(r, "evidence")
	if ledger.ColCtdJSONEqStr(evidence, "pending") {
		out.state = "pending"
		return out
	}
	base := dbRunwayFloatOr0(out.baselineCost)
	actual := dbRunwayFloatOr0(out.actualCost)
	if ledger.ColCtdJSONEqStr(evidence, "estimated") && base > 0 && actual > 0 {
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
	c       *dbcore.Ctx
	cache   map[string]*dbRunwayWeek
	pricing map[string]pyx.Dict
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
		mergedCtx = dbSvStoryFloatExc(pyx.DictGetOr(wm, "total_cost_usd", 0.0))
		w.rt = dbSvStoryFloatExc(pyx.DictGetOr(dbSvStoryOrDict(dbRunwayGet(wm, "model_routing")), "realized_cost_usd", 0.0))
		w.repriced = pyx.PtQTruthy(dbRunwayGet(wm, "repriced_to_session_mix"))
		lean := dbSvStoryFloatExc(dbRunwayGet(dbSvStoryOrDict(dbRunwayGet(wm, "resume_lean_verified")), "cost_saved_usd"))
		cold := dbSvStoryFloatExc(dbRunwayGet(dbSvStoryOrDict(dbRunwayGet(wm, "cold_guard_estimated")), "cost_saved_usd"))
		estAdd = float64(pyx.MaxN(pyx.Fl(0.0), pyx.Fl(lean)).F + cold)
	})
	// What the plugin's own notes cost that week comes off.
	platform.CatchAs[dbcore.EffectRaise](func() {
		overhead := dbSvStoryDict(DbSvStoryGet(dbEffectSummary(c, 7, since), "overhead"))
		mergedCtx = float64(mergedCtx - max(0, dbSvStoryFloat(DbSvStoryGet(overhead, "usd"))))
	})
	counted := false
	dbRunwayCatch(func() {
		db := dbSvCoreDB(c)
		endUS := c.Now().UnixMicro()
		startUS, startOK := endUS-7*86400*1_000_000, true
		if since != "" {
			startUS, startOK = ledger.ColCtdEventUTC(since)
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
func dbRunwaySnapshot(c *dbcore.Ctx, th pyx.Dict) any {
	now := dbcore.Epoch(c.Now())
	m := DbRunwayReadMeters(c, now)
	meterStale := m.Stale || !m.Available
	weekly := dbRunwayWeeklySignal(c, m.sdResets, now)

	traffic, saved, ok := dbRunwayLedger(c)
	if !ok || traffic.tokens <= 0 {
		return nil
	}
	consumed := traffic.tokens
	direct := dbRunwaySafeExtraWork(c)
	plan := dbRunwayPlanLimits(c)
	ctxSavedV, has := pyx.DictGet(th, "total_tokens")
	if !has {
		dbRunwayRaise("key")
	}
	ctxSaved, isNum := pyx.NumOf(ctxSavedV)
	if !isNum || ctxSaved.IsF {
		pyx.Fail("db_runway_headline_total_type")
	}
	ctxMult := pyx.DivN(pyx.AddN(pyx.I(consumed), ctxSaved), pyx.I(consumed)).F

	routing := dbRunwayRoutingLever(c)
	factor := 1.0
	if routing.factor != nil {
		factor = routing.factor.(float64)
	}
	mult := float64(ctxMult * pyx.MaxN(pyx.Fl(1.0), pyx.Fl(factor)).F)
	dp := pyx.I(0) // direct_pct or 0
	if direct != nil && direct.(float64) != 0 {
		dp = pyx.Fl(direct.(float64))
	}
	if pyx.LT(pyx.AddN(pyx.Fl(mult), pyx.DivN(dp, pyx.I(100))), pyx.Fl(1.02)) && !weekly {
		return nil
	}

	ov := &dbRunwayOverage{c: c, cache: map[string]*dbRunwayWeek{}, pricing: map[string]pyx.Dict{}}
	windows := []any{}
	for _, wd := range []struct {
		key, label string
		span       int64
		used       any
	}{{"five_hour", "5h", 5, m.Fh}, {"seven_day", "7d", 168, m.Sd}} {
		if wd.used == nil {
			continue
		}
		if m.Age != nil && m.Age.(float64) > float64(wd.span*3600) {
			continue
		}
		used := wd.used.(float64)
		cf := pyx.MinN(pyx.Fl(100.0), pyx.Fl(float64(used*mult))).F
		headNow := pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(100.0-used))).F
		headCF := pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(100.0-cf))).F
		var resets any
		if wd.key == "seven_day" {
			resets = m.sdResets
		}
		usd, tier := ov.usd(wd.span, resets)
		var multiple any
		if headCF > 0.5 {
			multiple = dbRunwayRound(float64(headNow/headCF), 1)
		}
		windows = append(windows, pyx.Dict{
			{K: "key", V: wd.key}, {K: "label", V: wd.label}, {K: "span_hours", V: wd.span},
			{K: "used_pct", V: dbRunwayRound(used, 1)},
			{K: "headroom_pct", V: dbRunwayRound(headNow, 1)},
			{K: "without_used_pct", V: dbRunwayRound(cf, 1)},
			{K: "without_headroom_pct", V: dbRunwayRound(headCF, 1)},
			{K: "headroom_multiple", V: multiple},
			{K: "would_be_capped", V: headCF <= 0.5},
			{K: "saved_usd", V: usd},
			{K: "saved_usd_tier", V: tier},
			{K: "full_value", V: nil},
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
		counted = pyx.Dict{}
	}
	basis := "flat savings ledger fallback"
	if wk.counted {
		basis = "counted transcript window"
	}
	var routingMult any
	if routing.factor != nil {
		routingMult = dbRunwayRound(factor, 3)
	}
	return pyx.Dict{
		{K: "available", V: true},
		{K: "tier", V: "estimated"},
		{K: "multiplier", V: dbRunwayRound(mult, 2)},
		{K: "context_multiplier", V: dbRunwayRound(ctxMult, 4)},
		{K: "routing_multiplier", V: routingMult},
		{K: "routing_state", V: routing.state},
		{K: "routing_direction", V: dbRunwayDirection(routing.factor)},
		{K: "routing_window_days", V: int64(dbRunwayDays)},
		{K: "routing_pending_sessions", V: routing.pending},
		{K: "routing_basis", V: routing.basis},
		{K: "routing_baseline_source", V: routing.baselineSource},
		{K: "routing_excluded_models", V: routing.excluded},
		{K: "routing_coverage", V: routing.coverage},
		{K: "routing_unsplit_tokens", V: routing.unsplit},
		{K: "routing_standardized_baseline_cost_usd", V: routing.baselineCost},
		{K: "routing_standardized_actual_cost_usd", V: routing.actualCost},
		{K: "extra_work_pct", V: pyx.RoundN(pyx.AddN(pyx.Fl(float64(float64(mult-1)*100)), dp), 1).F},
		{K: "estimated_work_pct", V: pyx.RoundN(dp, 1).Value()},
		{K: "tokens_consumed", V: consumed},
		{K: "tokens_consumed_basis", V: dbRunwayTrafficBasis},
		{K: "tokens_consumed_basis_complete", V: traffic.complete},
		{K: "tokens_saved", V: saved},
		{K: "context_tokens_saved", V: ctxSaved.I},
		{K: "token_headline", V: th},
		{K: "windows", V: windows},
		{K: "last_known_windows", V: dbRunwayLastKnown(m, mult, windows)},
		{K: "saved_usd_context", V: dbRunwayRound(wk.ctx, 2)},
		{K: "saved_usd_routing", V: dbRunwayRound(wk.rt, 2)},
		{K: "saved_usd_tier", V: savedTier},
		{K: "counted_pricing", V: counted},
		{K: "weekly_full_value", V: nil},
		{K: "window_savings_basis", V: basis},
		{K: "period_days", V: int64(dbRunwayDays)},
		{K: "limit_units", V: plan},
		{K: "meter_age_s", V: m.Age},
		{K: "meter_ts", V: m.ts},
		{K: "meter_stale", V: meterStale},
		{K: "meter_available", V: m.Available},
		{K: "proxy", V: dbRunwayProxy},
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
	}{{"five_hour", "5h", m.Fh}, {"seven_day", "7d", m.Sd}} {
		if w.used == nil {
			continue
		}
		used := w.used.(float64)
		without := pyx.MinN(pyx.Fl(100.0), pyx.Fl(float64(used*mult))).F
		out = append(out, pyx.Dict{
			{K: "key", V: w.key}, {K: "label", V: w.label}, {K: "used_pct", V: dbRunwayRound(used, 1)},
			{K: "without_used_pct", V: dbRunwayRound(without, 1)}, {K: "would_be_capped", V: without >= 99.5},
		})
	}
	return out
}
