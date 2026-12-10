//go:build windows

package main

// db_sv_route_windows.go: the routing lines of the savings payload (unit "savings-routing"):
// model_routing (with its baseline_provenance) and before_after, as
// savings._dashboard_savings_data(days=30) builds them through _get_merged_savings.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._routing_recipe, _measure/pricing._compute_model_routing_savings,
//	  _measure/routing_credit.compute / baseline, _measure/routing_savings.unrestricted   below
//	_measure/baseline_provenance: _day, _iso, _read_json, _first_event_day,
//	  _earliest_session_day, install_evidence, window_coverage, _span,
//	  _transformation_copy, transformation, _routing_window, routing          below
//	_measure/install_baseline.get / compute, _measure/savings._get_baseline_state /
//	  _winsorized_mean_session / _install_date / _baseline_shrink_is_material /
//	  _baseline_priced_cost / _adopt_orphaned_baseline / _baseline_adoption_candidates /
//	  _baseline_is_well_formed / _migrate_baseline, plugin_env.find_sibling_plugin_data_dirs  below
//	_measure/savings._estimate_before_after_savings, _subagent_pool_savings (+ its memo,
//	  sidecar read and _write_subagent_pool_sidecar), _short_session_pool_savings,
//	  _baseline_progress,
//	  _mix_from_session_rows, _cost_per_session, _subagent_model_cost, _opus_baseline_shares,
//	  _opus_floor_consented, _routing_mix_reprice_ratio, _routing_reprice_basis,
//	  _subagent_pool_ttl / _subagent_pool_key_str                       db_sv_route_ba_windows.go
//	_measure/savings._session_weight_pool_savings and its readers, install_baseline.
//	  workload_anchor / _stable_workload_anchor, own_price_card, like_for_like,
//	  baseline_provenance.weight_pool_caveat                             db_sv_route_wp_windows.go
//	_measure/weekly_activity.price (the runway's activity-window "now" arm)
//	                                                                    db_sv_route_wact_windows.go
//	measure._ROUTING_CLASSES, _ROUTABLE_OPUS_FRACTION, _BASELINE_*, _AFTER_MIN_SESSIONS,
//	  _SESSION_QUALITY_FILTER(_NEGATED), _SUBAGENT_POOL_*                    both files
//
// Writes, as Python does: baseline_state.json when the baseline freezes (install_baseline.get,
// after a one-time shutil.copy2 of an older version to baseline_state.v<version>.json),
// baseline_state.candidate.json when the shrink guard rejects a recapture, and
// subagent_pool.json (the subagent-pool sidecar), and workload_anchor.json when the work-unit
// pool first captures (or lends model classes to) its anchor month. An adopted orphaned
// baseline (_adopt_orphaned_baseline) is returned, not written.
//
// Hand-offs (ptQFail) beyond odd value types: any raise that escapes the merged view (Python
// would fall back to the bare savings summary).
//
// Entry points for the later savings units (story, runway): dbSvRouteRecipe(c, days, since)
// (the memoized _routing_recipe) and dbSvRouteMerged(c, days, since) (model_routing with its
// provenance, then before_after), both memoized per build.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func init() {
	dbRegister(dbUnit{
		ID:    "savings-routing",
		Keys:  []string{"savings.model_routing", "savings.before_after"},
		Deps:  []string{"savings-core", "savings-estimators"},
		Build: dbSvRouteBuild,
	})
}

func dbSvRouteBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbSvRouteGuard()
	// The merged view fails as a whole: without its other parts there is nothing to add to.
	for _, dep := range []string{"savings-core", "savings-estimators"} {
		if _, err := c.Result(dep); err != nil {
			return nil, err
		}
	}
	for _, kv := range dbSvRouteMerged(c, c.savDays(), "") {
		out = append(out, jsonKV{"savings." + kv.k, kv.v})
	}
	return out, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

// dbSvRouteRaise is a Python exception on its way to an except clause; kind is its class
// ("sqlite", "os", "value", "type", "key", "attribute", "zerodiv", "overflow").
type dbSvRouteRaise struct{ kind string }

func dbSvRouteThrow(kind string) { panic(dbSvRouteRaise{kind}) }

// dbSvRouteCatch runs fn; caught=true when it raised one of kinds ("*" is except Exception).
// The sqlite errors of the reused core / collect helpers count as "sqlite".
func dbSvRouteCatch(fn func(), kinds ...string) (caught bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		kind := ""
		switch x := r.(type) {
		case dbSvRouteRaise:
			kind = x.kind
		case dbSvCoreRaise, colDBError:
			kind = "sqlite"
		default:
			panic(r)
		}
		for _, k := range kinds {
			if k == "*" || k == kind {
				caught = true
				return
			}
		}
		panic(r)
	}()
	fn()
	return false
}

// dbSvRouteGuard turns a hand-off of the reused code, or a raise no except clause takes,
// into ptQFail.
func dbSvRouteGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_sv_route_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_sv_route_db_error")
	case fallbackErr:
		ptQFail("db_sv_route_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_sv_route_uncaught_" + colReasonSlug(r.what))
	case dbCacheRaise:
		ptQFail("db_sv_route_uncaught_" + colReasonSlug(r.why))
	case dbSvRouteRaise:
		// _merged_savings_uncached raised: _dashboard_savings_data falls back to the bare
		// savings summary.
		ptQFail("db_sv_route_uncaught_" + r.kind)
	default:
		panic(r)
	}
}

// ---- value helpers -------------------------------------------------------------------------

// dbSvRouteNum is a number Python does arithmetic on (TypeError for anything else).
func dbSvRouteNum(v any) pyNum {
	if _, isStr := v.(string); isStr {
		dbSvRouteThrow("type")
	}
	n, ok := ptQNumOf(v)
	if !ok {
		dbSvRouteThrow("type")
	}
	return n
}

// dbSvRouteFloat is float(v or 0) (ValueError / TypeError raised).
func dbSvRouteFloat(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_route_float_of_blob")
	}
	if !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	switch st {
	case pyFloatTypeError:
		dbSvRouteThrow("type")
	case pyFloatValueError:
		dbSvRouteThrow("value")
	}
	return f
}

// dbSvRouteInt is int(v or 0) (ValueError / TypeError raised as "value").
func dbSvRouteInt(v any) int64 {
	n, ok := dbPricingIntOrSkip(v)
	if !ok {
		dbSvRouteThrow("value")
	}
	return n
}

// dbSvRouteDict is `v or {}` for a value Python then calls .get on (AttributeError otherwise).
func dbSvRouteDict(v any) jsonObj {
	if !ptQTruthy(v) {
		return jsonObj{}
	}
	d, ok := v.(jsonObj)
	if !ok {
		dbSvRouteThrow("attribute")
	}
	return d
}

// dbSvRouteShare is one (model, share) pair of a share dict that passes `s and s > 0`.
type dbSvRouteShare struct {
	m string
	s pyNum
}

// dbSvRouteShares is [(m, s) for m, s in shares.items() if s and s > 0].
func dbSvRouteShares(shares jsonObj) []dbSvRouteShare {
	var out []dbSvRouteShare
	for _, kv := range shares {
		if !ptQTruthy(kv.v) {
			continue
		}
		n := dbSvRouteNum(kv.v)
		if pyGT(n, pyI(0)) {
			out = append(out, dbSvRouteShare{kv.k, n})
		}
	}
	return out
}

// dbSvRouteIntEnv / dbSvRouteFloatEnv are measure's _int_env / _float_env constants (read once).
func dbSvRouteIntEnv(c *dbCtx, key string, def int64) int64 {
	return c.Memo("db_sv_route.env:"+key, func() any { return dbTurnsIntEnv(c, key, def) }).(int64)
}

func dbSvRouteFloatEnv(c *dbCtx, key string, def float64, repr string) float64 {
	return c.Memo("db_sv_route.env:"+key, func() any { return dbSvCoreFloatEnv(c, key, def, repr) }).(float64)
}

// dbSvRouteRoutingClasses is measure._ROUTING_CLASSES.
var dbSvRouteRoutingClasses = []string{"fresh_input", "cache_create_5m", "cache_create_1h", "cache_read", "output", "unsplit"}

// ---- the merged view's routing keys -------------------------------------------------------

// dbSvRouteMerged is model_routing and before_after of _get_merged_savings(days, since),
// memoized per build.
func dbSvRouteMerged(c *dbCtx, days int64, since string) jsonObj {
	defer dbSvRouteGuard()
	key := "db_sv_route.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvRouteMergedCompute(c, days, since) }).(jsonObj)
}

func dbSvRouteMergedCompute(c *dbCtx, days int64, since string) jsonObj {
	est := dbSvEstMerged(c, days, since)
	part := func(k string) any { v, _ := jsonObjGet(est, k); return v }
	or := func(v any) any {
		if ptQTruthy(v) {
			return v
		}
		return jsonObj{}
	}
	routing := dbSvRouteRecipe(c, days, since)
	routing = append(routing, jsonKV{"baseline_provenance", dbSvRouteProvenance(c, routing)})
	pools := jsonObj{
		{"uncaptured_runtime", part("uncaptured_runtime")},
		{"behavioral_loops", part("behavioral_estimate")},
		{"hint_followed", or(part("hint_followed"))},
		{"handover_rerun", part("handover_rerun")},
		{"retrieval_serve", part("retrieval_serve")},
		{"resume_lean", or(part("resume_lean_estimated"))},
		{"checkpoint_restore", or(part("checkpoint_restore_estimated"))},
	}
	ba := dbSvRouteBeforeAfter(c, days, since, pools, routing)
	return jsonObj{{"model_routing", routing}, {"before_after", ba}}
}

// ---- routing_savings.unrestricted ----------------------------------------------------------

// dbSvRouteRecipe is _routing_recipe(days, since) (memoized; "" since is None).
func dbSvRouteRecipe(c *dbCtx, days int64, since string) jsonObj {
	defer dbSvRouteGuard()
	key := "db_sv_route.recipe:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvRouteUnrestricted(c, days, since) }).(jsonObj)
}

func dbSvRouteRoutingZero() jsonObj {
	return jsonObj{
		{"realized_cost_usd", 0.0}, {"potential_cost_usd", 0.0},
		{"potential_tokens", int64(0)}, {"potential_tokens_monthly", int64(0)},
		{"potential_billable_tokens", int64(0)}, {"potential_by_class", jsonObj{}}, {"unsplit_tokens", int64(0)},
		{"potential_unsplit_excluded_tokens", int64(0)},
		{"premium_models", []any{}}, {"premium_share", 0.0}, {"premium_cost_usd", 0.0},
		{"unpriced_models", []any{}}, {"unpriced_tokens", int64(0)}, {"unpriced_share", 0.0},
		{"free_models", []any{}}, {"free_tokens", int64(0)},
		{"compared_share", 0.0},
		{"baseline_rate_basis", jsonObj{}}, {"baseline_reference_priced", []any{}},
		{"standardized_baseline_cost_usd", 0.0}, {"standardized_actual_cost_usd", 0.0},
		{"actual_cost_usd", 0.0}, {"generation_price_delta_usd", 0.0},
		{"baseline_opus_share", 0.0}, {"current_opus_share", 0.0},
		{"measured_baseline_opus_share", nil},
		{"measured_baseline_realized_cost_usd", nil},
		{"measured_baseline_source", nil},
		{"measured_baseline_first_date", nil},
		{"baseline_source", nil}, {"evidence", "unavailable"},
	}
}

// dbSvRouteUnrestricted is routing_savings.unrestricted(days, since): every raise inside its
// try returns `zero` as far as it was built.
func dbSvRouteUnrestricted(c *dbCtx, days int64, since string) jsonObj {
	zero := dbSvRouteRoutingZero()
	var res jsonObj
	if dbSvRouteCatch(func() { res = dbSvRouteUnrestrictedTry(c, days, since, &zero) }, "*") {
		return zero
	}
	return res
}

// dbSvRouteClassMap is one model's {class: tokens} (ints, or floats in the model-mix fallback).
type dbSvRouteClassMap struct {
	keys []string
	vals map[string]pyNum
}

func (m *dbSvRouteClassMap) get(k string) pyNum {
	if v, ok := m.vals[k]; ok {
		return v
	}
	return pyI(0)
}

type dbSvRouteOrdered struct {
	keys []string
	vals map[string]pyNum
}

func (o *dbSvRouteOrdered) add(k string, n pyNum) {
	if o.vals == nil {
		o.vals = map[string]pyNum{}
	}
	cur, ok := o.vals[k]
	if !ok {
		o.keys = append(o.keys, k)
		cur = pyI(0)
	}
	o.vals[k] = pyAddN(cur, n)
}

// report is [mid for mid, _t in sorted(d.items(), key=lambda kv: -kv[1])].
func (o *dbSvRouteOrdered) report() []any {
	keys := append([]string(nil), o.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return pyGT(o.vals[keys[i]], o.vals[keys[j]]) })
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

func (o *dbSvRouteOrdered) sum() pyNum {
	items := make([]pyNum, len(o.keys))
	for i, k := range o.keys {
		items[i] = o.vals[k]
	}
	return pySumN(items...)
}

func dbSvRouteUnrestrictedTry(c *dbCtx, days int64, since string, zero *jsonObj) jsonObj {
	current := dbPricingModelMixShares(c, int(days), since, "")
	*zero = append(*zero, jsonKV{"activity_coverage",
		ptQGet(current, "activity_coverage", jsonObj{{"complete", true}, {"undated_sessions", int64(0)}})})
	curShares, _ := ptQGet(current, "shares", jsonObj{}).(jsonObj)
	curTotal := dbPricingPyInt(ptQGet(current, "total_tokens", int64(0)))
	if len(curShares) == 0 || curTotal <= 0 {
		return *zero
	}
	baseAny, baseSource, baseStated := dbSvRouteCreditBaseline(c)
	if !ptQTruthy(baseAny) {
		return *zero
	}
	baseShares, isDict := baseAny.(jsonObj)
	if !isDict {
		dbSvRouteThrow("attribute") // .items() / .get on a non-dict
	}
	withZero := func() jsonObj { return dbCopy(*zero).(jsonObj) }

	pending := dbPricingRoutingPendingSessions(c, int(days), since, "")
	if pending != 0 {
		out := jsonObjSet(withZero(), "evidence", "pending")
		out = jsonObjSet(out, "pending_sessions", pending)
		return jsonObjSet(out, "baseline_source", baseSource)
	}

	usage := dbPricingRoutingUsageByModel(c, int(days), since, "")
	fromRows := len(usage) > 0
	var models []string
	classesOf := map[string]*dbSvRouteClassMap{}
	if fromRows {
		for _, kv := range usage {
			cm := &dbSvRouteClassMap{vals: map[string]pyNum{}}
			for _, p := range kv.v.(jsonObj) {
				cm.keys = append(cm.keys, p.k)
				cm.vals[p.k] = ptQMustNum(p.v)
			}
			models = append(models, kv.k)
			classesOf[kv.k] = cm
		}
	} else {
		for _, kv := range curShares {
			share := ptQMustNum(kv.v)
			models = append(models, kv.k)
			classesOf[kv.k] = &dbSvRouteClassMap{keys: []string{"unsplit"},
				vals: map[string]pyNum{"unsplit": pyMulN(share, pyI(curTotal))}}
		}
	}
	famOf := map[string]string{}
	for _, m := range models {
		if fromRows {
			f, ok := colNormalizeModelName(m)
			if !ok {
				f = ""
			}
			famOf[m] = f
		} else {
			famOf[m] = m
		}
	}
	type ratesEntry struct{ r map[string]float64 }
	ratesCache := map[string]ratesEntry{}
	rates := func(model string) map[string]float64 {
		if e, ok := ratesCache[model]; ok {
			return e.r
		}
		r := dbPricingClassRates(c, model)
		ratesCache[model] = ratesEntry{r}
		return r
	}

	var pricedModels []string
	priced := map[string]*dbSvRouteClassMap{}
	var unpricedBy, freeBy dbSvRouteOrdered
	unsplit, potExcluded := pyFl(0.0), pyFl(0.0)
	for _, m := range models {
		classes := classesOf[m]
		if famOf[m] == "" {
			continue
		}
		if rates(m) != nil {
			unsplit = pyAddN(unsplit, classes.get("unsplit"))
			if famOf[m] == "opus" {
				potExcluded = pyAddN(potExcluded, classes.get("unsplit"))
			}
			split := &dbSvRouteClassMap{vals: map[string]pyNum{}}
			var vals []pyNum
			for _, k := range classes.keys {
				if k == "unsplit" {
					continue
				}
				split.keys = append(split.keys, k)
				split.vals[k] = classes.vals[k]
				vals = append(vals, classes.vals[k])
			}
			if pyGT(pySumN(vals...), pyI(0)) {
				pricedModels = append(pricedModels, m)
				priced[m] = split
			}
			continue
		}
		var toks []pyNum
		for _, k := range dbSvRouteRoutingClasses {
			toks = append(toks, classes.get(k))
		}
		if dbPricingModelStatus(c, m) == "free" {
			freeBy.add(m, pySumN(toks...))
		} else {
			unpricedBy.add(m, pySumN(toks...))
		}
	}

	var famOrder []string
	famModels := map[string][]string{}
	for _, m := range pricedModels {
		f := famOf[m]
		if _, ok := famModels[f]; !ok {
			famOrder = append(famOrder, f)
		}
		famModels[f] = append(famModels[f], m)
	}
	classTotals := map[string]float64{}
	for _, k := range dbSvRouteRoutingClasses {
		classTotals[k] = 0.0
	}
	famClasses := map[string]bool{}
	for _, f := range famOrder {
		famClasses[f] = true
		for _, m := range famModels[f] {
			for _, k := range dbSvRouteRoutingClasses {
				classTotals[k] = pyAddN(pyFl(classTotals[k]), priced[m].get(k)).f
			}
		}
	}
	totalsList := make([]pyNum, len(dbSvRouteRoutingClasses))
	for i, k := range dbSvRouteRoutingClasses {
		totalsList[i] = pyFl(classTotals[k])
	}
	pooled := pySumN(totalsList...)

	unpricedTokens := dbSvRouteTrunc(unpricedBy.sum())
	freeTokens := dbSvRouteTrunc(freeBy.sum())
	coverageFields := func() jsonObj {
		total := pyAddN(pyAddN(pyAddN(pyI(unpricedTokens), pyI(freeTokens)), pooled), unsplit)
		share := any(0.0)
		if pyGT(total, pyI(0)) {
			share = pyRoundN(pyDivN(pyI(unpricedTokens), total), 4).value()
		}
		return jsonObj{
			{"unpriced_models", unpricedBy.report()}, {"unpriced_tokens", unpricedTokens},
			{"unpriced_share", share},
			{"free_models", freeBy.report()}, {"free_tokens", freeTokens},
			{"unsplit_tokens", pyRound0(unsplit)},
			{"potential_unsplit_excluded_tokens", pyRound0(potExcluded)},
			{"baseline_source", baseSource},
		}
	}
	if !pyGT(pooled, pyI(0)) {
		out := withZero()
		for _, kv := range coverageFields() {
			out = jsonObjSet(out, kv.k, kv.v)
		}
		return out
	}

	type famRates struct{ r map[string]float64 }
	famRateCache := map[string]famRates{}
	famRateBasis := map[string]string{}
	fixed := func(fam string) map[string]float64 {
		if e, ok := famRateCache[fam]; ok {
			return e.r
		}
		ref := dbPricingRoutingReferenceModel(c, fam)
		out := rates(ref)
		if out == nil && len(famModels[fam]) > 0 {
			ms := append([]string(nil), famModels[fam]...)
			sort.Strings(ms)
			ref = ms[0]
			out = rates(ref)
		}
		if out != nil {
			famRateBasis[fam] = "reference:" + ref
		}
		famRateCache[fam] = famRates{out}
		return out
	}
	mustFixed := func(fam string) map[string]float64 {
		r := fixed(fam)
		if r == nil {
			dbSvRouteThrow("type") // None[k]
		}
		return r
	}
	renormalized := func(shares jsonObj) []dbSvRouteShare {
		var kept []dbSvRouteShare
		for _, kv := range shares {
			if !ptQTruthy(kv.v) {
				continue
			}
			s := dbSvRouteNum(kv.v)
			if !pyGT(s, pyI(0)) || fixed(kv.k) == nil {
				continue
			}
			kept = append(kept, dbSvRouteShare{kv.k, s})
		}
		vals := make([]pyNum, len(kept))
		for i, e := range kept {
			vals[i] = e.s
		}
		total := pySumN(vals...)
		if !pyGT(total, pyI(0)) {
			return nil
		}
		out := make([]dbSvRouteShare, len(kept))
		for i, e := range kept {
			out[i] = dbSvRouteShare{e.m, pyDivN(e.s, total)}
		}
		return out
	}
	basePriced := renormalized(baseShares)

	familyPrice := func(f string) pyNum {
		r := mustFixed(f)
		terms := make([]pyNum, len(dbSvRouteRoutingClasses))
		for i, k := range dbSvRouteRoutingClasses {
			terms[i] = pyFl(float64(classTotals[k] * r[k]))
		}
		return pyDivN(pySumN(terms...), pooled)
	}

	ceilingFam, hasCeiling := "", false
	var ceilingKey pyNum
	for _, e := range basePriced {
		k := familyPrice(e.m)
		if !hasCeiling || pyGT(k, ceilingKey) {
			ceilingFam, ceilingKey, hasCeiling = e.m, k, true
		}
	}
	baselineCeiling, ceilingOutput := pyFl(0.0), 0.0
	if hasCeiling && ceilingFam != "" {
		baselineCeiling = familyPrice(ceilingFam)
		ceilingOutput = mustFixed(ceilingFam)["output"]
	}
	var premium []string
	premiumSet := map[string]bool{}
	for _, f := range famOrder {
		if pyGT(familyPrice(f), baselineCeiling) && pyGT(baselineCeiling, pyI(0)) && mustFixed(f)["output"] > ceilingOutput {
			premium = append(premium, f)
		}
	}
	sort.Strings(premium)
	for _, f := range premium {
		premiumSet[f] = true
	}
	var shareTerms []pyNum
	for _, f := range premium {
		v, ok := jsonObjGet(curShares, f)
		if !ok {
			v = 0.0
		}
		shareTerms = append(shareTerms, ptQMustNum(v))
	}
	premiumShare := pySumN(shareTerms...)
	var costTerms []pyNum
	for _, m := range pricedModels {
		if !premiumSet[famOf[m]] {
			continue
		}
		r := rates(m)
		for _, k := range dbSvRouteRoutingClasses {
			costTerms = append(costTerms, pyMulN(priced[m].get(k), pyFl(r[k])))
		}
	}
	premiumCost := pyDivN(pySumN(costTerms...), pyI(1_000_000))

	var kept []string
	for _, m := range pricedModels {
		if !premiumSet[famOf[m]] {
			kept = append(kept, m)
		}
	}
	keptTotals := map[string]pyNum{}
	for _, k := range dbSvRouteRoutingClasses {
		var t []pyNum
		for _, m := range kept {
			t = append(t, priced[m].get(k))
		}
		keptTotals[k] = pySumN(t...)
	}
	var stdActualTerms, actualTerms []pyNum
	for _, m := range kept {
		fr := mustFixed(famOf[m])
		for _, k := range dbSvRouteRoutingClasses {
			stdActualTerms = append(stdActualTerms, pyMulN(priced[m].get(k), pyFl(fr[k])))
		}
	}
	stdActual := pyDivN(pySumN(stdActualTerms...), pyI(1_000_000))
	stdBaseline := pyFl(0.0)
	if len(basePriced) > 0 {
		var outer []pyNum
		for _, k := range dbSvRouteRoutingClasses {
			var inner []pyNum
			for _, e := range basePriced {
				inner = append(inner, pyMulN(e.s, pyFl(mustFixed(e.m)[k])))
			}
			outer = append(outer, pyMulN(keptTotals[k], pySumN(inner...)))
		}
		stdBaseline = pyDivN(pySumN(outer...), pyI(1_000_000))
	}
	for _, m := range kept {
		r := rates(m)
		for _, k := range dbSvRouteRoutingClasses {
			actualTerms = append(actualTerms, pyMulN(priced[m].get(k), pyFl(r[k])))
		}
	}
	actualCost := pyDivN(pySumN(actualTerms...), pyI(1_000_000))
	realized := pyFl(0.0)
	if len(basePriced) > 0 && len(kept) > 0 {
		realized = pyMaxN(pyFl(0.0), pySubN(stdBaseline, stdActual))
	}

	keptList := make([]pyNum, len(dbSvRouteRoutingClasses))
	for i, k := range dbSvRouteRoutingClasses {
		keptList[i] = keptTotals[k]
	}
	compared := pySumN(keptList...)
	windowTokens := pyAddN(pyAddN(pyAddN(pyI(unpricedTokens), pyI(freeTokens)), pooled), unsplit)

	// POTENTIAL
	fraction := dbSvRouteFloatEnv(c, "TOKEN_OPTIMIZER_ROUTABLE_OPUS_FRACTION", 0.2, "0.2")
	target := dbPricingRoutingTargetModel(c)
	targetRates := rates(target)
	byTok := map[string]pyNum{}
	byUSD := map[string]pyNum{}
	for _, k := range dbSvRouteRoutingClasses {
		byTok[k], byUSD[k] = pyI(0), pyFl(0.0)
	}
	for _, m := range pricedModels {
		if famOf[m] != "opus" || targetRates == nil {
			continue
		}
		mRates := rates(m)
		for _, k := range []string{"fresh_input", "output"} {
			tok := priced[m].get(k)
			if !tok.truthy() {
				continue
			}
			scaled := pyMulN(tok, pyFl(fraction))
			byTok[k] = pyAddN(byTok[k], scaled)
			byUSD[k] = pyAddN(byUSD[k], pyDivN(pyMulN(scaled, pyFl(float64(mRates[k]-targetRates[k]))), pyI(1_000_000)))
		}
	}
	collect := func(m map[string]pyNum, keys []string) pyNum {
		items := make([]pyNum, len(keys))
		for i, k := range keys {
			items[i] = m[k]
		}
		return pySumN(items...)
	}
	potentialCost := pyMaxN(pyFl(0.0), collect(byUSD, dbSvRouteRoutingClasses))
	potentialTokens := pyRound0(collect(byTok, dbSvRouteRoutingClasses))
	monthly := pyRound0(pyMulN(pyDivN(pyI(potentialTokens), pyI(max(days, 1))), pyI(30)))
	billable := pyRound0(collect(byTok, dbPricingBillableClasses))
	opusShare := ptQMustNum(ptQGet(curShares, "opus", 0.0))

	tokenClasses := []any{}
	byClass := jsonObj{}
	for _, k := range dbSvRouteRoutingClasses {
		if byTok[k].truthy() {
			tokenClasses = append(tokenClasses, k)
		}
		if byTok[k].truthy() || byUSD[k].truthy() {
			byClass = append(byClass, jsonKV{k, jsonObj{{"tokens", pyRound0(byTok[k])}, {"usd", pyRoundN(byUSD[k], 4).value()}}})
		}
	}
	basisFams := map[string]bool{}
	for _, e := range basePriced {
		basisFams[e.m] = true
	}
	for f := range famClasses {
		basisFams[f] = true
	}
	fams := make([]string, 0, len(basisFams))
	for f := range basisFams {
		fams = append(fams, f)
	}
	sort.Strings(fams)
	rateBasis := jsonObj{}
	for _, f := range fams {
		if b, ok := famRateBasis[f]; ok {
			rateBasis = append(rateBasis, jsonKV{f, b})
		}
	}
	refPriced := make([]string, 0, len(basePriced))
	for _, e := range basePriced {
		refPriced = append(refPriced, e.m)
	}
	sort.Strings(refPriced)
	refList := make([]any, len(refPriced))
	for i, f := range refPriced {
		refList[i] = f
	}
	premiumList := make([]any, len(premium))
	for i, f := range premium {
		premiumList[i] = f
	}
	baseOpus, has := jsonObjGet(baseShares, "opus")
	if !has {
		baseOpus = 0.0
	}
	baseOpusN := dbSvRouteNum(baseOpus)
	comparedShare := any(0.0)
	if pyGT(windowTokens, pyI(0)) {
		comparedShare = pyRoundN(pyDivN(compared, windowTokens), 4).value()
	}
	evidence := "unavailable"
	if pyGT(compared, pyI(0)) && len(basePriced) > 0 {
		evidence = "estimated"
	}
	actZero, _ := jsonObjGet(*zero, "activity_coverage")
	out := jsonObj{
		{"activity_coverage", dbCopy(actZero)},
		{"realized_cost_usd", pyRoundN(realized, 4).value()},
		{"potential_cost_usd", pyRoundN(potentialCost, 4).value()},
		{"potential_tokens", potentialTokens},
		{"potential_tokens_monthly", monthly},
		{"potential_billable_tokens", billable},
		{"potential_token_classes", tokenClasses},
		{"potential_by_class", byClass},
		{"potential_basis", "api_rate_equivalent"},
		{"target_model", target},
		{"pricing_basis", "per_token_class_generation_card"},
		{"premium_models", premiumList},
		{"premium_share", pyRoundN(premiumShare, 4).value()},
		{"premium_cost_usd", pyRoundN(premiumCost, 4).value()},
	}
	out = append(out, coverageFields()...)
	out = append(out,
		jsonKV{"baseline_opus_share", pyRoundN(baseOpusN, 4).value()},
		jsonKV{"current_opus_share", pyRoundN(opusShare, 4).value()},
		jsonKV{"measured_baseline_opus_share", nil},
		jsonKV{"measured_baseline_realized_cost_usd", nil},
		jsonKV{"measured_baseline_source", nil},
		jsonKV{"measured_baseline_first_date", nil},
		jsonKV{"baseline_stated", baseStated},
		jsonKV{"routable_fraction", fraction},
		jsonKV{"realized_basis", "standardized_reference_card"},
		jsonKV{"baseline_rate_basis", rateBasis},
		jsonKV{"baseline_reference_priced", refList},
		jsonKV{"standardized_baseline_cost_usd", pyRoundN(stdBaseline, 4).value()},
		jsonKV{"standardized_actual_cost_usd", pyRoundN(stdActual, 4).value()},
		jsonKV{"actual_cost_usd", pyRoundN(actualCost, 4).value()},
		jsonKV{"generation_price_delta_usd", pyRoundN(pySubN(actualCost, stdActual), 4).value()},
		jsonKV{"compared_share", comparedShare},
		jsonKV{"evidence", evidence},
	)
	return out
}

// dbSvRouteTrunc is int(x) of a sum (int stays, a float truncates).
func dbSvRouteTrunc(n pyNum) int64 {
	if !n.isF {
		return n.i
	}
	if n.f != n.f || n.f-n.f != 0 {
		dbSvRouteThrow("value")
	}
	return pyTruncInt(n.f)
}

// ---- routing_credit.baseline ---------------------------------------------------------------

// dbSvRouteCreditBaseline is routing_credit.baseline(f) -> (shares, source, stated, early_mix)
// without early_mix (unused here); shares nil and source "" are None.
func dbSvRouteCreditBaseline(c *dbCtx) (any, any, bool) {
	frozen := jsonObj{}
	if st := dbSvRouteBaselineState(c); st != nil {
		frozen = st
	}
	shares := ptQGet(frozen, "model_shares", nil)
	if !ptQTruthy(shares) {
		shares = jsonObj{}
	}
	statedFrozen := colCtdJSONEqStr(ptQGet(frozen, "opus_share_source", nil), "pretool_baseline")
	window := dbSvRouteDict(ptQGet(frozen, "window", nil))
	coverage := ptQGet(window, "coverage", nil)
	if !ptQTruthy(coverage) && ptQTruthy(ptQGet(window, "start", nil)) && ptQTruthy(ptQGet(window, "end", nil)) {
		date, source := dbSvRouteInstallEvidence(c)
		cov := dbSvRouteWindowCoverage(ptQGet(window, "start", nil), ptQGet(window, "end", nil), date, source)
		coverage, _ = jsonObjGet(cov, "coverage")
	}
	if ptQTruthy(shares) && !statedFrozen && colCtdJSONEqStr(coverage, "pre_install") {
		return shares, "frozen_baseline", false
	}
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	mix := dbSvRouteDict(ptQGet(snap, "model_mix", nil))
	if colCtdJSONEqInt(ptQGet(mix, "activity_basis", nil), 1) && ptQTruthy(ptQGet(mix, "shares", nil)) {
		return ptQGet(mix, "shares", nil), "snapshot", false
	}
	early, hasEarly := dbPricingEarliestModelMix(c, 14)
	first := ""
	if hasEarly {
		first, _ = ptQGet(early, "first_date", "").(string)
	}
	boundary, _ := dbSvRouteInstallEvidence(c)
	if boundary == "" {
		if ts := ptQGet(snap, "timestamp", nil); ptQTruthy(ts) {
			boundary = runeHead(ptQStr(ts), 10)
		}
	}
	if boundary == "" {
		boundary = dbDate(c.Now(), c.Loc).Format("2006-01-02")
	}
	if hasEarly && ptQTruthy(ptQGet(early, "shares", nil)) && (first == "" || first < boundary) {
		return ptQGet(early, "shares", nil), "history", false
	}
	if stated, ok := dbPricingPretoolBaselineMix(c); ok {
		return stated, "pretool_baseline", true
	}
	if ptQTruthy(shares) && statedFrozen {
		return shares, "frozen_baseline", true
	}
	if ptQTruthy(shares) && ptQTruthy(ptQGet(window, "end", nil)) {
		return shares, "frozen_baseline", false
	}
	return nil, nil, false
}

// ---- baseline_provenance -------------------------------------------------------------------

// dbSvRouteReadJSON is baseline_provenance._read_json(path) or {}.
func dbSvRouteReadJSON(path string) jsonObj {
	v, ok := colTailReadJSON(path, "db_sv_route_read_json")
	if !ok {
		return jsonObj{}
	}
	d, isDict := v.(jsonObj)
	if !isDict {
		return jsonObj{}
	}
	return d
}

// dbSvRouteDay is baseline_provenance._day(value): ok=false is None.
func dbSvRouteDay(v any) (time.Time, bool) {
	if s, isStr := v.(string); isStr {
		return colBfDay(s)
	}
	return time.Time{}, false // str(<non-str>)[:10] never parses as a date
}

func dbSvRouteISO(t time.Time) string { return t.Format("2006-01-02") }

// dbSvRouteDaysBetween is (b - a).days for two midnight datetimes (any year range).
func dbSvRouteDaysBetween(a, b time.Time) int64 {
	d := b.Unix() - a.Unix()
	q := d / 86400
	if d%86400 != 0 && d < 0 {
		q--
	}
	return q
}

// dbSvRouteInstallEvidence is install_evidence(facade) -> (date, source) ("" = None).
func dbSvRouteInstallEvidence(c *dbCtx) (string, string) {
	var best time.Time
	source := ""
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	if d, ok := dbSvRouteDay(ptQGet(snap, "timestamp", nil)); ok {
		best, source = d, "snapshot"
	}
	if ssStructExists(c.TrendsDB) {
		if d, ok := colBfFirstEventDay(&colEnv{TrendsPath: c.TrendsDB}); ok && (source == "" || d.Before(best)) {
			best, source = d, "first_event"
		}
	}
	if source != "" {
		return dbSvRouteISO(best), source
	}
	if d, ok := dbSvRouteEarliestSessionDay(c); ok {
		return dbSvRouteISO(d), "earliest_session"
	}
	return "", ""
}

// dbSvRouteEarliestSessionDay is baseline_provenance._earliest_session_day(facade).
func dbSvRouteEarliestSessionDay(c *dbCtx) (d time.Time, ok bool) {
	if !ssStructExists(c.TrendsDB) {
		return time.Time{}, false
	}
	dbSvRouteCatch(func() {
		db := dbSvCoreDB(c)
		if colEnsureActivityView(db) != nil {
			return
		}
		row, err := db.queryRow("SELECT MIN(date) FROM session_activity WHERE date >= '2000'")
		if err != nil || row == nil || !dbPricingSQLTruthy(row[0]) {
			return
		}
		d, ok = dbSvRouteDay(row[0])
	}, "*")
	return d, ok
}

// dbSvRouteWindowCoverage is window_coverage(start, end, {"date": date, "source": source}).
func dbSvRouteWindowCoverage(start, end any, date, source string) jsonObj {
	s, okS := dbSvRouteDay(start)
	e, okE := dbSvRouteDay(end)
	isoOr := func(t time.Time, ok bool) any {
		if !ok {
			return nil
		}
		return dbSvRouteISO(t)
	}
	out := jsonObj{{"start", isoOr(s, okS)}, {"end", isoOr(e, okE)}, {"coverage", "unknown"},
		{"install_date", dbPricingNullable(date)}, {"install_source", dbPricingNullable(source)},
		{"window_days", nil}, {"post_install_days", nil}}
	if !okS || !okE || e.Before(s) {
		return out
	}
	days := dbSvRouteDaysBetween(s, e) + 1
	out = jsonObjSet(out, "window_days", days)
	d, okD := colBfDay(date)
	if !okD || (source != "snapshot" && source != "first_event") {
		return out
	}
	post := int64(0)
	if !d.After(e) {
		from := s
		if d.After(s) {
			from = d
		}
		post = dbSvRouteDaysBetween(from, e) + 1
	}
	out = jsonObjSet(out, "post_install_days", post)
	switch {
	case post <= max(1, pyTruncInt(float64(days)*0.10)):
		out = jsonObjSet(out, "coverage", "pre_install")
	case !d.After(s):
		out = jsonObjSet(out, "coverage", "post_install")
	default:
		out = jsonObjSet(out, "coverage", "partial")
	}
	return out
}

// dbSvRouteSpan is _span(cov).
func dbSvRouteSpan(cov jsonObj) string {
	s, e := ptQGet(cov, "start", nil), ptQGet(cov, "end", nil)
	if ptQTruthy(s) && ptQTruthy(e) {
		return ptQStr(s) + " to " + ptQStr(e)
	}
	return ""
}

// dbSvRouteTransformationCopy is _transformation_copy(cov) -> (lead, note).
func dbSvRouteTransformationCopy(cov jsonObj) (string, string) {
	span := dbSvRouteSpan(cov)
	where := ""
	if span != "" {
		where = " (" + span + ")"
	}
	state, _ := ptQGet(cov, "coverage", nil).(string)
	if state == "pre_install" {
		return "compared with your own baseline from before you installed" + where + ".", ""
	}
	lead := "compared with your earliest tracked month" + where + "."
	var note string
	switch state {
	case "post_install":
		note = "Token Optimizer was already running in that month (installed " + dbSvRoutePct(ptQGet(cov, "install_date", nil)) +
			"), so this is the change since then. Your usage from before install is not on record, so no " +
			"before-and-after-install gap can be measured."
	case "partial":
		note = "Token Optimizer was installed on " + dbSvRoutePct(ptQGet(cov, "install_date", nil)) +
			", inside that month (" + strconv.FormatInt(ptQGet(cov, "post_install_days", int64(0)).(int64), 10) +
			" of its " + strconv.FormatInt(ptQGet(cov, "window_days", int64(0)).(int64), 10) +
			" days came after install), so part of the baseline is not from before install."
	default:
		note = "The install date is not on record, so it is not known whether Token Optimizer " +
			"was already running in that month."
	}
	if colCtdJSONEqStr(ptQGet(cov, "pending_anchor", nil), "building") {
		note += " A closer baseline is still being built from your older transcripts; " +
			"this figure will update when it is ready."
	}
	return lead, note
}

// dbSvRoutePct is "%s" % v for a str-or-None value.
func dbSvRoutePct(v any) string {
	s, _ := pyStrScalar(v)
	return s
}

// dbSvRouteTransformation is baseline_provenance.transformation(facade, baseline, weight_pool)
// (nil for None; wp nil for no pool).
func dbSvRouteTransformation(c *dbCtx, baseline jsonObj, wp *dbSvRoutePool) (res any) {
	if dbSvRouteCatch(func() { res = dbSvRouteTransformationTry(c, baseline, wp) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteTransformationTry(c *dbCtx, baseline jsonObj, wp *dbSvRoutePool) any {
	window := dbSvRouteDict(ptQGet(baseline, "window", nil))
	anchor, start, end := "frozen_session", ptQGet(window, "start", nil), ptQGet(window, "end", nil)
	var pending any
	if wp != nil {
		var ok bool
		if anchor, start, end, pending, ok = dbSvRoutePoolAnchor(c, wp, start, end); !ok {
			return nil // datetime() of a bad month raised: except Exception
		}
	}
	unit := "session"
	if wp != nil {
		unit = dbSvRouteUnitWord(wp.unit, "request")
	}
	date, source := dbSvRouteInstallEvidence(c)
	cov := dbSvRouteWindowCoverage(start, end, date, source)
	if colCtdJSONEqStr(ptQGet(window, "coverage", nil), "post_install") {
		cov = jsonObjSet(cov, "coverage", "post_install")
	}
	stated := colCtdJSONEqStr(ptQGet(baseline, "opus_share_source", nil), "pretool_baseline")
	share := 0.0
	if dbSvRouteCatch(func() { share = dbSvRouteFloat(ptQGet(baseline, "opus_share", nil)) }, "type", "value") {
		stated, share = false, 0.0
	}
	mixSource := "current_mix"
	switch {
	case stated:
		mixSource = "stated"
	case ptQTruthy(ptQGet(baseline, "model_shares", nil)) || share > 0:
		mixSource = "measured"
	}
	cov = append(cov, jsonKV{"anchor", anchor}, jsonKV{"pending_anchor", pending}, jsonKV{"mix_source", mixSource})
	lead, note := dbSvRouteTransformationCopy(cov)
	cov = append(cov, jsonKV{"lead", lead}, jsonKV{"note", note})
	if st, _ := ptQGet(cov, "coverage", nil).(string); st == "post_install" || st == "partial" {
		span := dbSvRouteSpan(cov)
		where := ""
		if span != "" {
			where = " (" + span + ")"
		}
		cov = append(cov,
			jsonKV{"versus", "at your earliest month's cost per " + unit},
			jsonKV{"versus_label", "At your earliest month's cost per " + unit},
			jsonKV{"claim", "At the cost per " + unit + " of your earliest tracked month" + where +
				", this period would cost you this much more."})
	}
	notes := map[string]string{
		"stated":      "stated by you (set-baseline)",
		"measured":    "measured in your earliest tracked month",
		"current_mix": "not measured, so your current mix is used on both sides",
	}
	return append(cov, jsonKV{"mix_note", notes[mixSource]})
}

// dbSvRouteRoutingWindow is _routing_window(facade, source) (nil = None).
func dbSvRouteRoutingWindow(c *dbCtx, source string) (any, any) {
	switch source {
	case "snapshot":
		snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
		if end, ok := dbSvRouteDay(ptQGet(snap, "timestamp", nil)); ok {
			return dbSvRouteISO(end.AddDate(0, 0, -14)), dbSvRouteISO(end)
		}
	case "frozen_baseline":
		state := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"))
		window := dbSvRouteDict(ptQGet(state, "window", nil))
		return ptQGet(window, "start", nil), ptQGet(window, "end", nil)
	case "history":
		early, _ := dbPricingEarliestModelMix(c, 14)
		if first, ok := dbSvRouteDay(ptQGet(early, "first_date", nil)); ok {
			return dbSvRouteISO(first), dbSvRouteISO(first.AddDate(0, 0, 14))
		}
	}
	return nil, nil
}

// dbSvRouteProvenance is baseline_provenance.routing(facade, result) (nil for None).
func dbSvRouteProvenance(c *dbCtx, result jsonObj) (res any) {
	if dbSvRouteCatch(func() { res = dbSvRouteProvenanceTry(c, result) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteProvenanceTry(c *dbCtx, result jsonObj) any {
	src := ptQGet(result, "baseline_source", nil)
	if !ptQTruthy(src) {
		return nil
	}
	source, isStr := src.(string)
	if !isStr {
		ptQFail("db_sv_route_baseline_source_type")
	}
	pct := ""
	share := dbSvRouteCatch(func() {
		f := dbSvRouteFloat(ptQGet(result, "baseline_opus_share", nil))
		x := float64(f * 100)
		switch {
		case x != x:
			dbSvRouteThrow("value") // round(nan): ValueError
		case x-x != 0:
			dbSvRouteThrow("overflow") // round(inf): OverflowError, out of the inner except
		}
		pct = strconv.FormatInt(pyRound0(pyFl(x)), 10) + "%"
	}, "type", "value")
	_ = share
	if source == "pretool_baseline" || ptQTruthy(ptQGet(result, "baseline_stated", nil)) {
		return jsonObj{{"source", source}, {"kind", "stated"}, {"coverage", "stated"},
			{"lead", "At your stated " + pct + " Opus baseline."},
			{"short", "assuming " + pct + " Opus before Token Optimizer"},
			{"ledger", "Estimated routing, at your stated " + pct + " Opus baseline"}}
	}
	date, isrc := dbSvRouteInstallEvidence(c)
	var cov jsonObj
	if source == "snapshot" && isrc == "snapshot" {
		start, end := dbSvRouteRoutingWindow(c, source)
		cov = dbSvRouteWindowCoverage(start, end, "", "")
		cov = jsonObjSet(cov, "coverage", "pre_install")
		cov = jsonObjSet(cov, "install_date", date)
		cov = jsonObjSet(cov, "install_source", "snapshot")
	} else {
		start, end := dbSvRouteRoutingWindow(c, source)
		cov = dbSvRouteWindowCoverage(start, end, date, isrc)
	}
	span := dbSvRouteSpan(cov)
	when := ""
	if span != "" {
		when = " from " + span
	}
	var lead, short string
	switch st, _ := ptQGet(cov, "coverage", nil).(string); st {
	case "pre_install":
		lead = "Compared with your measured model mix before install (" + pct + " Opus" + when + ")."
		short = "against your measured " + pct + " Opus mix before install"
	case "post_install", "partial":
		lead = "Compared with your earliest measured model mix (" + pct + " Opus" + when + "). Token Optimizer was " +
			"already running then (installed " + dbSvRoutePct(ptQGet(cov, "install_date", nil)) + "), so this is the shift since that period and " +
			"understates the shift since install."
		short = "against your earliest measured mix, " + pct + " Opus" + when + ", with Token Optimizer already " +
			"running"
	default:
		lead = "Compared with your earliest measured model mix (" + pct + " Opus" + when + "). The install date is " +
			"not on record, so it is not known whether Token Optimizer was already running " +
			"then."
		short = "against your earliest measured mix, " + pct + " Opus" + when
	}
	return append(cov, jsonKV{"source", source}, jsonKV{"kind", "measured"}, jsonKV{"lead", lead},
		jsonKV{"short", short}, jsonKV{"ledger", "Estimated routing, " + short})
}

// ---- install_baseline ----------------------------------------------------------------------

const dbSvRouteBaselineVersion = 5 // measure._BASELINE_VERSION

// dbSvRouteBaselineState is _get_baseline_state() = install_baseline.get(True) (nil = None).
func dbSvRouteBaselineState(c *dbCtx) jsonObj {
	path := filepath.Join(c.SnapshotDir, "baseline_state.json")
	oldV, read := colTailReadJSON(path, "db_sv_route_baseline_json")
	old, isDict := oldV.(jsonObj)
	if read && isDict && colCtdJSONEqInt(ptQGet(old, "version", nil), dbSvRouteBaselineVersion) &&
		colCtdJSONEqInt(ptQGet(old, "activity_basis", nil), 1) {
		return old
	}
	if read && isDict {
		v := ptQGet(old, "version", nil)
		if !colCtdJSONEqInt(v, 3) && !colCtdJSONEqInt(v, 4) && !colCtdJSONEqInt(v, 5) {
			return nil
		}
	}
	usableOld := read && isDict && colCtdJSONEqInt(ptQGet(old, "activity_basis", nil), 1) &&
		ptQTruthy(ptQGet(old, "typical_session", nil))
	if usableOld {
		if _, src := dbSvRouteInstallEvidence(c); src != "snapshot" && src != "first_event" {
			return old
		}
	}
	state := dbSvRouteComputeBaseline(c)
	elapsed := false
	if state != nil {
		w, _ := ptQGet(state, "window", nil).(jsonObj)
		elapsed = ptQTruthy(ptQGet(w, "elapsed", nil))
	}
	if state == nil || !elapsed {
		if usableOld {
			return old
		}
		if oldV == nil {
			if adopted := dbSvRouteAdopt(c); adopted != nil && colCtdJSONEqInt(ptQGet(adopted, "activity_basis", nil), 1) {
				return adopted
			}
		}
		return state
	}
	// A shrinking baseline means the history thinned: the incumbent stays, the candidate is
	// parked beside it (OSError: pass).
	if usableOld && dbSvRouteShrinkMaterial(c, old, state) {
		cand := append(append(jsonObj{}, state...),
			jsonKV{"rejected_reason", "materially smaller than the existing baseline"},
			jsonKV{"rejected_at", dbSmallISO(dbSmallNaive(c))},
			jsonKV{"incumbent_cost_usd", pyRoundN(pyFl(dbSvRouteBaselineCost(c, old)), 4).f},
			jsonKV{"candidate_cost_usd", pyRoundN(pyFl(dbSvRouteBaselineCost(c, state)), 4).f})
		_ = colTailWriteBaselineState(filepath.Join(c.SnapshotDir, "baseline_state.candidate.json"), cand)
		return old
	}
	if isDict {
		// The older version is kept once as baseline_state.v<version>.json (shutil.copy2); an
		// OSError there skips the freeze and returns the state unstamped.
		ver, _ := ptQNumOf(ptQGet(old, "version", nil)) // a known version: a number
		backup := filepath.Join(c.SnapshotDir, "baseline_state.v"+ver.str()+".json")
		if _, err := os.Stat(backup); err != nil {
			if !os.IsNotExist(err) || mtCopy2(path, backup) != nil {
				return state
			}
		}
	}
	state = append(state, jsonKV{"captured_at", dbSmallISO(dbSmallNaive(c))}, jsonKV{"source", "frozen_from_history"})
	_ = colTailWriteBaselineState(path, state) // OSError: pass
	return state
}

// dbSvRouteShrinkMaterial is _baseline_shrink_is_material(incumbent, candidate).
func dbSvRouteShrinkMaterial(c *dbCtx, incumbent, candidate jsonObj) (material bool) {
	costPct, readPct := 0.15, 0.25 // _BASELINE_SHRINK_COST_PCT, _BASELINE_SHRINK_CACHE_READ_PCT
	incCost, candCost := dbSvRouteBaselineCost(c, incumbent), dbSvRouteBaselineCost(c, candidate)
	if incCost > 0 && candCost < float64(incCost*(1-costPct)) {
		return true
	}
	if dbSvRouteCatch(func() {
		incCR := dbSvRouteFloat(ptQGet(dbSvRouteDict(ptQGet(incumbent, "typical_session", nil)), "cache_read", nil))
		candCR := dbSvRouteFloat(ptQGet(dbSvRouteDict(ptQGet(candidate, "typical_session", nil)), "cache_read", nil))
		material = incCR > 0 && candCR < float64(incCR*(1-readPct))
	}, "type", "value") {
		return false
	}
	return material
}

// dbSvRouteBaselineCost is _baseline_priced_cost(data): one typical_session at the
// baseline's own model shares (0.0 on a KeyError / TypeError / ValueError).
func dbSvRouteBaselineCost(c *dbCtx, data jsonObj) float64 {
	tsV, has := dbGet(data, "typical_session")
	if !has {
		return 0
	}
	models := map[string]colCard{}
	if td := dbPricingTierData(c, ""); td != nil {
		models = td.models
	}
	sharesV := ptQGet(data, "model_shares", nil)
	if !ptQTruthy(sharesV) {
		return 0
	}
	shares, isDict := sharesV.(jsonObj)
	if !isDict {
		ptQFail("db_sv_route_baseline_shares_type") // .items() of a non-dict: AttributeError
	}
	total := 0.0
	for _, kv := range shares {
		if !ptQTruthy(kv.v) {
			continue
		}
		share, st := pyFloatAny(kv.v)
		if st != pyFloatOK {
			return 0
		}
		norm, ok := colNormalizeModelName(kv.k)
		if !ok || norm == "" {
			norm = "sonnet"
		}
		r := models[norm]
		if len(r) == 0 {
			r = models["sonnet"]
		}
		rate := func(k string, def float64) float64 {
			if v, has := r[k]; has {
				return v
			}
			return def
		}
		ts, isDict := tsV.(jsonObj)
		if !isDict {
			return 0 // ts["..."] of a non-dict: TypeError
		}
		var parts [4]float64
		for i, k := range []string{"fresh_input", "output", "cache_read", "cache_write"} {
			v, has := dbGet(ts, k)
			if !has {
				return 0
			}
			n, isNum := ptQNumOf(v)
			if !isNum {
				return 0
			}
			parts[i] = n.float()
		}
		sum := float64(parts[0] * rate("input", 3.0))
		sum = float64(sum + float64(parts[1]*rate("output", 15.0)))
		sum = float64(sum + float64(parts[2]*rate("cache_read", 0.3)))
		sum = float64(sum + float64(parts[3]*rate("cache_write", 3.75)))
		total = float64(total + float64(share*sum)/1_000_000)
	}
	return total
}

// dbSvRouteCand is one (path, data) of _baseline_adoption_candidates().
type dbSvRouteCand struct {
	path     string
	data     jsonObj
	ts, cost float64
}

// dbSvRouteAdopt is _adopt_orphaned_baseline(): the candidate with the oldest captured_at
// (ties: the larger priced cost), migrated and stamped; nil is None. Nothing is written.
func dbSvRouteAdopt(c *dbCtx) jsonObj {
	cands := dbSvRouteAdoptionCandidates(c)
	if len(cands) == 0 {
		return nil
	}
	for i := range cands {
		ts, has := colLREpoch(ptQGet(cands[i].data, "captured_at", nil))
		if !has {
			ts = math.Inf(1) // unknown capture time sorts last
		}
		cands[i].ts, cands[i].cost = ts, -dbSvRouteBaselineCost(c, cands[i].data)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.ts != b.ts {
			return a.ts < b.ts
		}
		return a.cost < b.cost
	})
	best := cands[0]
	d := append(jsonObj{}, best.data...)
	// _migrate_baseline: a well-formed candidate is version 3, 4 or 5.
	if v := ptQGet(d, "version", nil); !colCtdJSONEqInt(v, dbSvRouteBaselineVersion) {
		if _, has := dbGet(d, "structural_overhead_tokens"); !has {
			d = append(d, jsonKV{"structural_overhead_tokens", int64(0)})
		}
		d = jsonObjSet(d, "version", int64(dbSvRouteBaselineVersion))
		d = jsonObjSet(d, "migrated_from_version", v)
	}
	d = jsonObjSet(d, "adopted_from", best.path)
	d = jsonObjSet(d, "adopted_at", dbSmallISO(dbSmallNaive(c)))
	return jsonObjSet(d, "adoption_rule", "oldest_captured_at")
}

// dbSvRouteAdoptionCandidates is _baseline_adoption_candidates(): the well-formed baselines of
// the sibling plugin identities (data and data.* dirs), then the legacy backup dir's.
func dbSvRouteAdoptionCandidates(c *dbCtx) []dbSvRouteCand {
	if stripSpace(c.Getenv("TOKEN_OPTIMIZER_BASELINE_ADOPT")) == "0" {
		return nil
	}
	var out []dbSvRouteCand
	consider := func(path, base string) {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() || isSymlink(path) || st.Size() > 256*1024 { // _BASELINE_MAX_BYTES
			return
		}
		if !isSafeSubdir(filepath.Dir(path), base) {
			return
		}
		resolved, err := resolveStrict(path)
		if err != nil || !isRelativeTo(resolved, resolveLoose(base)) {
			return
		}
		v, ok := colTailReadJSON(path, "db_sv_route_adopt_json")
		if !ok {
			return
		}
		if d, ok := dbSvRouteWellFormed(v); ok {
			out = append(out, dbSvRouteCand{path: path, data: d})
		}
	}
	base := filepath.Join(c.ClaudeDir, "plugins", "data") // plugin_env._PLUGIN_DATA_BASE
	for _, sib := range dbSvRouteSiblings(c, base) {
		consider(filepath.Join(sib, "data", "baseline_state.json"), base)
		for _, variant := range dbSvRouteGlobPrefix(sib, "data.") {
			if isSymlink(variant) || !isDirFollow(variant) {
				continue
			}
			consider(filepath.Join(variant, "baseline_state.json"), base)
		}
	}
	legacy := filepath.Join(c.RuntimeDir, "_backups")
	consider(filepath.Join(legacy, "token-optimizer", "baseline_state.json"), legacy)
	return out
}

// dbSvRouteSiblings is sorted(plugin_env.find_sibling_plugin_data_dirs(active=_RESOLVED_PLUGIN_DATA)):
// the safe token-optimizer-* identities other than the active one, in Windows path order.
func dbSvRouteSiblings(c *dbCtx, base string) []string {
	var all []string
	if isDirFollow(base) {
		for _, p := range dbSvRouteGlobPrefix(base, "token-optimizer-") {
			if isSafeSubdir(p, base) {
				all = append(all, p)
			}
		}
	}
	active := ""
	if c.PluginData != "" {
		active = resolveLoose(c.PluginData)
	}
	var out []string
	for _, p := range all {
		if active != "" && samePath(resolveLoose(p), active) {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

// dbSvRouteGlobPrefix is dir.glob(prefix + "*") (case-insensitive on Windows), by name.
func dbSvRouteGlobPrefix(dir, prefix string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(strings.ToLower(e.Name()), prefix) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// dbSvRouteWellFormed is _baseline_is_well_formed(data).
func dbSvRouteWellFormed(v any) (jsonObj, bool) {
	d, isDict := v.(jsonObj)
	if !isDict {
		return nil, false
	}
	ver := ptQGet(d, "version", nil)
	if !colCtdJSONEqInt(ver, 3) && !colCtdJSONEqInt(ver, 4) && !colCtdJSONEqInt(ver, 5) {
		return nil, false
	}
	ts, isDict := ptQGet(d, "typical_session", nil).(jsonObj)
	if !isDict {
		return nil, false
	}
	for _, k := range []string{"fresh_input", "cache_write", "cache_read", "output"} {
		n, isNum := ptQNumOf(ptQGet(ts, k, nil))
		if !isNum || pyLT(n, pyI(0)) {
			return nil, false
		}
	}
	shares, isDict := ptQGet(d, "model_shares", nil).(jsonObj)
	return d, isDict && len(shares) > 0
}

var dbSvRouteISODayRe = lazyRe(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// dbSvRouteFromISO is datetime.fromisoformat(str(v)[:10]) (ValueError raised as "value").
func dbSvRouteFromISO(v any) time.Time {
	if v == nil {
		dbSvRouteThrow("value") // "None"
	}
	s := runeHead(dbPricingSQLStr(v), 10)
	if !dbSvRouteISODayRe().MatchString(s) {
		ptQFail("db_sv_route_iso_day_shape") // fromisoformat's other shapes are not reproduced
	}
	if !colActivityDay(s) {
		dbSvRouteThrow("value")
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		dbSvRouteThrow("value")
	}
	return t
}

// dbSvRouteKey is a hashable key for a SQL cell (set / dict membership).
func dbSvRouteKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "n:"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case float64:
		if x == float64(int64(x)) {
			return "i:" + strconv.FormatInt(int64(x), 10) // 1 == 1.0 in a set
		}
		return "f:" + pyFloatStr(x)
	case string:
		return "s:" + x
	case []byte:
		return "b:" + string(x)
	}
	ptQFail("db_sv_route_key_type")
	return ""
}

// dbSvRouteComputeBaseline is install_baseline.compute() (nil = None).
func dbSvRouteComputeBaseline(c *dbCtx) (state jsonObj) {
	if dbSvRouteCatch(func() { state = dbSvRouteComputeBaselineTry(c) }, "sqlite", "os", "value", "type", "overflow") {
		return nil
	}
	return state
}

func dbSvRouteComputeBaselineTry(c *dbCtx) jsonObj {
	db := dbSvCoreDB(c)
	if colEnsureActivityView(db) != nil {
		dbSvRouteThrow("sqlite")
	}
	rows, err := db.query("SELECT date,id,input_tokens,output_tokens,cache_create_5m_tokens," +
		"cache_create_1h_tokens,cache_hit_rate FROM session_activity " +
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain,0)=0 ORDER BY date,id")
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	if len(rows) == 0 {
		return nil
	}
	date, source := dbSvRouteInstallEvidence(c)
	var start, end time.Time
	hasEnd := false
	if date != "" && (source == "snapshot" || source == "first_event") {
		end, hasEnd = dbSvRouteFromISO(date), true
		start = end.AddDate(0, 0, -30)
	}
	var selected [][]any
	if hasEnd {
		for _, r := range rows {
			if d := dbSvRouteFromISO(r[0]); !d.Before(start) && d.Before(end) {
				selected = append(selected, r)
			}
		}
	}
	coverage := "pre_install"
	ids := map[string]bool{}
	for _, r := range selected {
		ids[dbSvRouteKey(r[1])] = true
	}
	if len(ids) < 30 {
		start = dbSvRouteFromISO(rows[0][0]).AddDate(0, 0, int(dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_ONBOARDING_DAYS", 1)))
		end = start.AddDate(0, 0, int(dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_WINDOW_DAYS", 30)))
		selected = nil
		for _, r := range rows {
			if d := dbSvRouteFromISO(r[0]); !d.Before(start) && d.Before(end) {
				selected = append(selected, r)
			}
		}
		coverage = "post_install"
	}
	type acc struct{ v [5]pyNum }
	var order []string
	vectors := map[string]*acc{}
	num := func(v any) pyNum {
		if !dbPricingSQLTruthy(v) {
			return pyI(0)
		}
		return dbSvRouteNum(v)
	}
	for _, r := range selected {
		k := dbSvRouteKey(r[1])
		a, ok := vectors[k]
		if !ok {
			a = &acc{[5]pyNum{pyFl(0), pyFl(0), pyFl(0), pyFl(0), pyFl(0)}}
			vectors[k] = a
			order = append(order, k)
		}
		for i := 0; i < 4; i++ {
			a.v[i] = pyAddN(a.v[i], num(r[i+2]))
		}
		a.v[4] = pyAddN(a.v[4], pyMulN(num(r[2]), num(r[6])))
	}
	windowRows := make([][]any, 0, len(order))
	for _, k := range order {
		a := vectors[k]
		hit := 0.0
		if a.v[0].truthy() {
			hit = pyDivN(a.v[4], a.v[0]).f
		}
		windowRows = append(windowRows, []any{a.v[0].f, a.v[1].f, a.v[2].f, a.v[3].f, hit})
	}
	minStable := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_MIN_SESSIONS", 30)
	if int64(len(windowRows)) < max(30, minStable) {
		return nil
	}
	winsor := dbSvRouteFloatEnv(c, "TOKEN_OPTIMIZER_BASELINE_WINSOR_PCT", 0.99, "0.99")
	vec, used := dbSvRouteWinsorized(windowRows, winsor)
	for _, x := range vec {
		if x != x || x-x != 0 {
			return nil
		}
	}
	var modelRows [][2]any
	startS, endS := start.Format("2006-01-02"), end.Format("2006-01-02")
	if mr, err := db.query("SELECT model, SUM(total_tokens) FROM model_daily WHERE date >= ? AND date < ? GROUP BY model",
		startS, endS); err == nil {
		for _, r := range mr {
			modelRows = append(modelRows, [2]any{r[0], r[1]})
		}
	}
	if len(modelRows) == 0 {
		if raw, err := db.query("SELECT model_usage_json, all_model_usage_json FROM session_activity "+
			"WHERE date >= ? AND date < ? AND COALESCE(is_sidechain,0)=0", startS, endS); err == nil {
			for _, r := range raw {
				usage := dbPricingSafeJSONDict(r[0])
				if len(usage) == 0 {
					usage = dbPricingSafeJSONDict(r[1])
				}
				for _, kv := range usage {
					modelRows = append(modelRows, [2]any{kv.k, kv.v})
				}
			}
		}
	}
	var totals dbSvRouteOrdered
	for _, mr := range modelRows {
		model := ""
		if dbPricingSQLTruthy(mr[0]) {
			s, isStr := mr[0].(string)
			if !isStr {
				ptQFail("db_sv_route_model_not_str")
			}
			model = s
		}
		family, ok := colNormalizeModelName(model)
		if !ok || family == "" || !ptQTruthy(mr[1]) {
			continue
		}
		tokens := dbSvRouteNum(mr[1])
		if !pyGT(tokens, pyI(0)) || dbPricingClassRates(c, model) == nil {
			continue
		}
		totals.add(family, tokens)
	}
	grand := totals.sum()
	shares := jsonObj{}
	if grand.truthy() {
		for _, k := range totals.keys {
			shares = append(shares, jsonKV{k, pyDivN(totals.vals[k], grand).f})
		}
	} else if mix, ok := dbPricingPretoolBaselineMix(c); ok {
		shares = mix
	}
	source2 := "unavailable"
	switch {
	case grand.truthy():
		source2 = "robust_earliest"
	case len(shares) > 0:
		source2 = "pretool_baseline"
	}
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	overhead := dbSvRouteInt(ptQGet(dbSvRouteDict(ptQGet(snap, "totals", nil)), "estimated_total", int64(0)))
	opus := 0.0
	if v, ok := jsonObjGet(shares, "opus"); ok {
		opus = dbSvRouteNum(v).float()
	}
	modelShares := jsonObj{}
	for _, kv := range shares {
		if ptQTruthy(kv.v) {
			modelShares = append(modelShares, jsonKV{kv.k, pyRoundN(pyFl(dbSvRouteNum(kv.v).float()), 4).f})
		}
	}
	r1 := func(x float64) float64 { return pyRoundN(pyFl(x), 1).f }
	return jsonObj{
		{"version", int64(dbSvRouteBaselineVersion)}, {"activity_basis", int64(1)},
		{"typical_session", jsonObj{{"fresh_input", r1(vec[0])}, {"cache_write", r1(vec[1])},
			{"cache_read", r1(vec[2])}, {"output", r1(vec[3])}}},
		{"opus_share", pyRoundN(pyFl(opus), 4).f}, {"opus_share_source", source2},
		{"model_shares", modelShares},
		{"window", jsonObj{{"start", startS}, {"end", end.AddDate(0, 0, -1).Format("2006-01-02")},
			{"sessions_used", used}, {"sessions_total", used}, {"elapsed", !dbSmallNaive(c).Before(end)},
			{"coverage", coverage}}},
		{"method", "winsorized_mean"}, {"winsor_pct", winsor},
		{"structural_overhead_tokens", overhead},
	}
}

// dbSvRouteWinsorized is _winsorized_mean_session(rows, cap_pct) -> (vec4, n).
func dbSvRouteWinsorized(rows [][]any, capPct float64) ([4]float64, int64) {
	n := len(rows)
	if n == 0 {
		return [4]float64{}, 0
	}
	vecs := make([][4]float64, n)
	totals := make([]float64, n)
	sum4 := func(v [4]float64) float64 { return pySumN(pyFl(v[0]), pyFl(v[1]), pyFl(v[2]), pyFl(v[3])).f }
	for i, r := range rows {
		vecs[i] = dbPricingSessionTokenVector(r)
		totals[i] = sum4(vecs[i])
		if totals[i] != totals[i] {
			ptQFail("db_sv_route_winsor_nan") // sorting NaN is not reproduced
		}
	}
	sort.Float64s(totals)
	idx := pyRound0(pyFl(float64(float64(n-1) * capPct)))
	idx = min(int64(n-1), max(0, idx))
	limit := totals[idx]
	var acc [4]float64
	for _, v := range vecs {
		total := sum4(v)
		scale := 1.0
		if total > limit && total > 0 {
			scale = limit / total
		}
		for j := 0; j < 4; j++ {
			acc[j] = float64(acc[j] + float64(v[j]*scale))
		}
	}
	for j := range acc {
		acc[j] = acc[j] / float64(n)
	}
	return acc, int64(n)
}
