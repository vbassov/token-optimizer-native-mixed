//go:build windows

package analytics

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
// Hand-offs (pyx.PtQFail) beyond odd value types: any raise that escapes the merged view (Python
// would fall back to the bare savings summary).
//
// Entry points for the later savings units (story, runway): dbSvRouteRecipe(c, days, since)
// (the memoized _routing_recipe) and DbSvRouteMerged(c, days, since) (model_routing with its
// provenance, then before_after), both memoized per build.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "savings-routing",
		Keys:  []string{"savings.model_routing", "savings.before_after"},
		Deps:  []string{"savings-core", "savings-estimators"},
		Build: dbSvRouteBuild,
	})
}

func dbSvRouteBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbSvRouteGuard)
	// The merged view fails as a whole: without its other parts there is nothing to add to.
	for _, dep := range []string{"savings-core", "savings-estimators"} {
		if _, err := c.Result(dep); err != nil {
			return nil, err
		}
	}
	for _, kv := range DbSvRouteMerged(c, c.SavingsDays(), "") {
		out = append(out, pyx.JsonKV{K: "savings." + kv.K, V: kv.V})
	}
	return out, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

func dbSvRouteThrow(kind string) { panic(dbcore.DbSvRouteRaise{Kind: kind}) }

// dbSvRouteCatch runs fn; caught=true when it raised one of kinds ("*" is except Exception).
// The sqlite errors of the reused core / collect helpers count as "sqlite".
func dbSvRouteCatch(fn func(), kinds ...string) bool {
	_, caught := platform.CatchWhere(fn, func(p any) bool {
		kind := "sqlite"
		if x, ok := p.(dbcore.DbSvRouteRaise); ok {
			kind = x.Kind
		} else if !dbSvCoreSQL(p) {
			return false
		}
		return settings.ContainsStr(kinds, "*") || settings.ContainsStr(kinds, kind)
	})
	return caught
}

// ---- value helpers -------------------------------------------------------------------------

// dbSvRouteNum is a number Python does arithmetic on (TypeError for anything else).
func dbSvRouteNum(v any) pyx.Num {
	if _, isStr := v.(string); isStr {
		dbSvRouteThrow("type")
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		dbSvRouteThrow("type")
	}
	return n
}

// dbSvRouteFloat is float(v or 0) (ValueError / TypeError raised).
func dbSvRouteFloat(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_route_float_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	switch st {
	case pyx.FloatTypeError:
		dbSvRouteThrow("type")
	case pyx.FloatValueError:
		dbSvRouteThrow("value")
	}
	return f
}

// dbSvRouteInt is int(v or 0) (ValueError / TypeError raised as "value").
func dbSvRouteInt(v any) int64 {
	n, ok := dbcore.DbPricingIntOrSkip(v)
	if !ok {
		dbSvRouteThrow("value")
	}
	return n
}

// dbSvRouteDict is `v or {}` for a value Python then calls .get on (AttributeError otherwise).
func dbSvRouteDict(v any) pyx.JsonObj {
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		dbSvRouteThrow("attribute")
	}
	return d
}

// dbSvRouteShare is one (model, share) pair of a share dict that passes `s and s > 0`.
type dbSvRouteShare struct {
	m string
	s pyx.Num
}

// dbSvRouteShares is [(m, s) for m, s in shares.items() if s and s > 0].
func dbSvRouteShares(shares pyx.JsonObj) []dbSvRouteShare {
	var out []dbSvRouteShare
	for _, kv := range shares {
		if !pyx.PtQTruthy(kv.V) {
			continue
		}
		n := dbSvRouteNum(kv.V)
		if pyx.GT(n, pyx.I(0)) {
			out = append(out, dbSvRouteShare{kv.K, n})
		}
	}
	return out
}

// dbSvRouteIntEnv / dbSvRouteFloatEnv are measure's _int_env / _float_env constants (read once).
func dbSvRouteIntEnv(c *dbcore.DbCtx, key string, def int64) int64 {
	return c.Memo("db_sv_route.env:"+key, func() any { return dbTurnsIntEnv(c, key, def) }).(int64)
}

func dbSvRouteFloatEnv(c *dbcore.DbCtx, key string, def float64, repr string) float64 {
	return c.Memo("db_sv_route.env:"+key, func() any { return dbSvCoreFloatEnv(c, key, def, repr) }).(float64)
}

// dbSvRouteRoutingClasses is measure._ROUTING_CLASSES.
var dbSvRouteRoutingClasses = []string{"fresh_input", "cache_create_5m", "cache_create_1h", "cache_read", "output", "unsplit"}

// ---- the merged view's routing keys -------------------------------------------------------

// DbSvRouteMerged is model_routing and before_after of _get_merged_savings(days, since),
// memoized per build.
func DbSvRouteMerged(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvRouteGuard)
	key := "db_sv_route.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvRouteMergedCompute(c, days, since) }).(pyx.JsonObj)
}

func dbSvRouteMergedCompute(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	est := DbSvEstMerged(c, days, since)
	part := func(k string) any { v, _ := pyx.JsonObjGet(est, k); return v }
	or := func(v any) any {
		if pyx.PtQTruthy(v) {
			return v
		}
		return pyx.JsonObj{}
	}
	routing := dbSvRouteRecipe(c, days, since)
	routing = append(routing, pyx.JsonKV{K: "baseline_provenance", V: dbSvRouteProvenance(c, routing)})
	pools := pyx.JsonObj{
		{K: "uncaptured_runtime", V: part("uncaptured_runtime")},
		{K: "behavioral_loops", V: part("behavioral_estimate")},
		{K: "hint_followed", V: or(part("hint_followed"))},
		{K: "handover_rerun", V: part("handover_rerun")},
		{K: "retrieval_serve", V: part("retrieval_serve")},
		{K: "resume_lean", V: or(part("resume_lean_estimated"))},
		{K: "checkpoint_restore", V: or(part("checkpoint_restore_estimated"))},
	}
	ba := dbSvRouteBeforeAfter(c, days, since, pools, routing)
	return pyx.JsonObj{{K: "model_routing", V: routing}, {K: "before_after", V: ba}}
}

// ---- routing_savings.unrestricted ----------------------------------------------------------

// dbSvRouteRecipe is _routing_recipe(days, since) (memoized; "" since is None).
func dbSvRouteRecipe(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvRouteGuard)
	key := "db_sv_route.recipe:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvRouteUnrestricted(c, days, since) }).(pyx.JsonObj)
}

func dbSvRouteRoutingZero() pyx.JsonObj {
	return pyx.JsonObj{
		{K: "realized_cost_usd", V: 0.0}, {K: "potential_cost_usd", V: 0.0},
		{K: "potential_tokens", V: int64(0)}, {K: "potential_tokens_monthly", V: int64(0)},
		{K: "potential_billable_tokens", V: int64(0)}, {K: "potential_by_class", V: pyx.JsonObj{}}, {K: "unsplit_tokens", V: int64(0)},
		{K: "potential_unsplit_excluded_tokens", V: int64(0)},
		{K: "premium_models", V: []any{}}, {K: "premium_share", V: 0.0}, {K: "premium_cost_usd", V: 0.0},
		{K: "unpriced_models", V: []any{}}, {K: "unpriced_tokens", V: int64(0)}, {K: "unpriced_share", V: 0.0},
		{K: "free_models", V: []any{}}, {K: "free_tokens", V: int64(0)},
		{K: "compared_share", V: 0.0},
		{K: "baseline_rate_basis", V: pyx.JsonObj{}}, {K: "baseline_reference_priced", V: []any{}},
		{K: "standardized_baseline_cost_usd", V: 0.0}, {K: "standardized_actual_cost_usd", V: 0.0},
		{K: "actual_cost_usd", V: 0.0}, {K: "generation_price_delta_usd", V: 0.0},
		{K: "baseline_opus_share", V: 0.0}, {K: "current_opus_share", V: 0.0},
		{K: "measured_baseline_opus_share", V: nil},
		{K: "measured_baseline_realized_cost_usd", V: nil},
		{K: "measured_baseline_source", V: nil},
		{K: "measured_baseline_first_date", V: nil},
		{K: "baseline_source", V: nil}, {K: "evidence", V: "unavailable"},
	}
}

// dbSvRouteUnrestricted is routing_savings.unrestricted(days, since): every raise inside its
// try returns `zero` as far as it was built.
func dbSvRouteUnrestricted(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	zero := dbSvRouteRoutingZero()
	var res pyx.JsonObj
	if dbSvRouteCatch(func() { res = dbSvRouteUnrestrictedTry(c, days, since, &zero) }, "*") {
		return zero
	}
	return res
}

// dbSvRouteClassMap is one model's {class: tokens} (ints, or floats in the model-mix fallback).
type dbSvRouteClassMap struct {
	keys []string
	vals map[string]pyx.Num
}

func (m *dbSvRouteClassMap) get(k string) pyx.Num {
	if v, ok := m.vals[k]; ok {
		return v
	}
	return pyx.I(0)
}

type dbSvRouteOrdered struct {
	keys []string
	vals map[string]pyx.Num
}

func (o *dbSvRouteOrdered) add(k string, n pyx.Num) {
	if o.vals == nil {
		o.vals = map[string]pyx.Num{}
	}
	cur, ok := o.vals[k]
	if !ok {
		o.keys = append(o.keys, k)
		cur = pyx.I(0)
	}
	o.vals[k] = pyx.AddN(cur, n)
}

// report is [mid for mid, _t in sorted(d.items(), key=lambda kv: -kv[1])].
func (o *dbSvRouteOrdered) report() []any {
	keys := append([]string(nil), o.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return pyx.GT(o.vals[keys[i]], o.vals[keys[j]]) })
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

func (o *dbSvRouteOrdered) sum() pyx.Num {
	items := make([]pyx.Num, len(o.keys))
	for i, k := range o.keys {
		items[i] = o.vals[k]
	}
	return pyx.SumN(items...)
}

func dbSvRouteUnrestrictedTry(c *dbcore.DbCtx, days int64, since string, zero *pyx.JsonObj) pyx.JsonObj {
	current := dbcore.DbPricingModelMixShares(c, int(days), since, "")
	*zero = append(*zero, pyx.JsonKV{K: "activity_coverage",
		V: pyx.PtQGet(current, "activity_coverage", pyx.JsonObj{{K: "complete", V: true}, {K: "undated_sessions", V: int64(0)}})})
	curShares, _ := pyx.PtQGet(current, "shares", pyx.JsonObj{}).(pyx.JsonObj)
	curTotal := dbcore.DbPricingPyInt(pyx.PtQGet(current, "total_tokens", int64(0)))
	if len(curShares) == 0 || curTotal <= 0 {
		return *zero
	}
	baseAny, baseSource, baseStated := dbSvRouteCreditBaseline(c)
	if !pyx.PtQTruthy(baseAny) {
		return *zero
	}
	baseShares, isDict := baseAny.(pyx.JsonObj)
	if !isDict {
		dbSvRouteThrow("attribute") // .items() / .get on a non-dict
	}
	withZero := func() pyx.JsonObj { return dbcore.DbCopy(*zero).(pyx.JsonObj) }

	pending := dbcore.DbPricingRoutingPendingSessions(c, int(days), since, "")
	if pending != 0 {
		out := quality.JsonObjSet(withZero(), "evidence", "pending")
		out = quality.JsonObjSet(out, "pending_sessions", pending)
		return quality.JsonObjSet(out, "baseline_source", baseSource)
	}

	usage := dbcore.DbPricingRoutingUsageByModel(c, int(days), since, "")
	fromRows := len(usage) > 0
	var models []string
	classesOf := map[string]*dbSvRouteClassMap{}
	if fromRows {
		for _, kv := range usage {
			cm := &dbSvRouteClassMap{vals: map[string]pyx.Num{}}
			for _, p := range kv.V.(pyx.JsonObj) {
				cm.keys = append(cm.keys, p.K)
				cm.vals[p.K] = pyx.PtQMustNum(p.V)
			}
			models = append(models, kv.K)
			classesOf[kv.K] = cm
		}
	} else {
		for _, kv := range curShares {
			share := pyx.PtQMustNum(kv.V)
			models = append(models, kv.K)
			classesOf[kv.K] = &dbSvRouteClassMap{keys: []string{"unsplit"},
				vals: map[string]pyx.Num{"unsplit": pyx.MulN(share, pyx.I(curTotal))}}
		}
	}
	famOf := map[string]string{}
	for _, m := range models {
		if fromRows {
			f, ok := prices.ColNormalizeModelName(m)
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
		r := dbcore.DbPricingClassRates(c, model)
		ratesCache[model] = ratesEntry{r}
		return r
	}

	var pricedModels []string
	priced := map[string]*dbSvRouteClassMap{}
	var unpricedBy, freeBy dbSvRouteOrdered
	unsplit, potExcluded := pyx.Fl(0.0), pyx.Fl(0.0)
	for _, m := range models {
		classes := classesOf[m]
		if famOf[m] == "" {
			continue
		}
		if rates(m) != nil {
			unsplit = pyx.AddN(unsplit, classes.get("unsplit"))
			if famOf[m] == "opus" {
				potExcluded = pyx.AddN(potExcluded, classes.get("unsplit"))
			}
			split := &dbSvRouteClassMap{vals: map[string]pyx.Num{}}
			var vals []pyx.Num
			for _, k := range classes.keys {
				if k == "unsplit" {
					continue
				}
				split.keys = append(split.keys, k)
				split.vals[k] = classes.vals[k]
				vals = append(vals, classes.vals[k])
			}
			if pyx.GT(pyx.SumN(vals...), pyx.I(0)) {
				pricedModels = append(pricedModels, m)
				priced[m] = split
			}
			continue
		}
		var toks []pyx.Num
		for _, k := range dbSvRouteRoutingClasses {
			toks = append(toks, classes.get(k))
		}
		if dbcore.DbPricingModelStatus(c, m) == "free" {
			freeBy.add(m, pyx.SumN(toks...))
		} else {
			unpricedBy.add(m, pyx.SumN(toks...))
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
				classTotals[k] = pyx.AddN(pyx.Fl(classTotals[k]), priced[m].get(k)).F
			}
		}
	}
	totalsList := make([]pyx.Num, len(dbSvRouteRoutingClasses))
	for i, k := range dbSvRouteRoutingClasses {
		totalsList[i] = pyx.Fl(classTotals[k])
	}
	pooled := pyx.SumN(totalsList...)

	unpricedTokens := dbSvRouteTrunc(unpricedBy.sum())
	freeTokens := dbSvRouteTrunc(freeBy.sum())
	coverageFields := func() pyx.JsonObj {
		total := pyx.AddN(pyx.AddN(pyx.AddN(pyx.I(unpricedTokens), pyx.I(freeTokens)), pooled), unsplit)
		share := any(0.0)
		if pyx.GT(total, pyx.I(0)) {
			share = pyx.RoundN(pyx.DivN(pyx.I(unpricedTokens), total), 4).Value()
		}
		return pyx.JsonObj{
			{K: "unpriced_models", V: unpricedBy.report()}, {K: "unpriced_tokens", V: unpricedTokens},
			{K: "unpriced_share", V: share},
			{K: "free_models", V: freeBy.report()}, {K: "free_tokens", V: freeTokens},
			{K: "unsplit_tokens", V: pyx.Round0(unsplit)},
			{K: "potential_unsplit_excluded_tokens", V: pyx.Round0(potExcluded)},
			{K: "baseline_source", V: baseSource},
		}
	}
	if !pyx.GT(pooled, pyx.I(0)) {
		out := withZero()
		for _, kv := range coverageFields() {
			out = quality.JsonObjSet(out, kv.K, kv.V)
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
		ref := dbcore.DbPricingRoutingReferenceModel(c, fam)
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
	renormalized := func(shares pyx.JsonObj) []dbSvRouteShare {
		var kept []dbSvRouteShare
		for _, kv := range shares {
			if !pyx.PtQTruthy(kv.V) {
				continue
			}
			s := dbSvRouteNum(kv.V)
			if !pyx.GT(s, pyx.I(0)) || fixed(kv.K) == nil {
				continue
			}
			kept = append(kept, dbSvRouteShare{kv.K, s})
		}
		vals := make([]pyx.Num, len(kept))
		for i, e := range kept {
			vals[i] = e.s
		}
		total := pyx.SumN(vals...)
		if !pyx.GT(total, pyx.I(0)) {
			return nil
		}
		out := make([]dbSvRouteShare, len(kept))
		for i, e := range kept {
			out[i] = dbSvRouteShare{e.m, pyx.DivN(e.s, total)}
		}
		return out
	}
	basePriced := renormalized(baseShares)

	familyPrice := func(f string) pyx.Num {
		r := mustFixed(f)
		terms := make([]pyx.Num, len(dbSvRouteRoutingClasses))
		for i, k := range dbSvRouteRoutingClasses {
			terms[i] = pyx.Fl(float64(classTotals[k] * r[k]))
		}
		return pyx.DivN(pyx.SumN(terms...), pooled)
	}

	ceilingFam, hasCeiling := "", false
	var ceilingKey pyx.Num
	for _, e := range basePriced {
		k := familyPrice(e.m)
		if !hasCeiling || pyx.GT(k, ceilingKey) {
			ceilingFam, ceilingKey, hasCeiling = e.m, k, true
		}
	}
	baselineCeiling, ceilingOutput := pyx.Fl(0.0), 0.0
	if hasCeiling && ceilingFam != "" {
		baselineCeiling = familyPrice(ceilingFam)
		ceilingOutput = mustFixed(ceilingFam)["output"]
	}
	var premium []string
	premiumSet := map[string]bool{}
	for _, f := range famOrder {
		if pyx.GT(familyPrice(f), baselineCeiling) && pyx.GT(baselineCeiling, pyx.I(0)) && mustFixed(f)["output"] > ceilingOutput {
			premium = append(premium, f)
		}
	}
	sort.Strings(premium)
	for _, f := range premium {
		premiumSet[f] = true
	}
	var shareTerms []pyx.Num
	for _, f := range premium {
		v, ok := pyx.JsonObjGet(curShares, f)
		if !ok {
			v = 0.0
		}
		shareTerms = append(shareTerms, pyx.PtQMustNum(v))
	}
	premiumShare := pyx.SumN(shareTerms...)
	var costTerms []pyx.Num
	for _, m := range pricedModels {
		if !premiumSet[famOf[m]] {
			continue
		}
		r := rates(m)
		for _, k := range dbSvRouteRoutingClasses {
			costTerms = append(costTerms, pyx.MulN(priced[m].get(k), pyx.Fl(r[k])))
		}
	}
	premiumCost := pyx.DivN(pyx.SumN(costTerms...), pyx.I(1_000_000))

	var kept []string
	for _, m := range pricedModels {
		if !premiumSet[famOf[m]] {
			kept = append(kept, m)
		}
	}
	keptTotals := map[string]pyx.Num{}
	for _, k := range dbSvRouteRoutingClasses {
		var t []pyx.Num
		for _, m := range kept {
			t = append(t, priced[m].get(k))
		}
		keptTotals[k] = pyx.SumN(t...)
	}
	var stdActualTerms, actualTerms []pyx.Num
	for _, m := range kept {
		fr := mustFixed(famOf[m])
		for _, k := range dbSvRouteRoutingClasses {
			stdActualTerms = append(stdActualTerms, pyx.MulN(priced[m].get(k), pyx.Fl(fr[k])))
		}
	}
	stdActual := pyx.DivN(pyx.SumN(stdActualTerms...), pyx.I(1_000_000))
	stdBaseline := pyx.Fl(0.0)
	if len(basePriced) > 0 {
		var outer []pyx.Num
		for _, k := range dbSvRouteRoutingClasses {
			var inner []pyx.Num
			for _, e := range basePriced {
				inner = append(inner, pyx.MulN(e.s, pyx.Fl(mustFixed(e.m)[k])))
			}
			outer = append(outer, pyx.MulN(keptTotals[k], pyx.SumN(inner...)))
		}
		stdBaseline = pyx.DivN(pyx.SumN(outer...), pyx.I(1_000_000))
	}
	for _, m := range kept {
		r := rates(m)
		for _, k := range dbSvRouteRoutingClasses {
			actualTerms = append(actualTerms, pyx.MulN(priced[m].get(k), pyx.Fl(r[k])))
		}
	}
	actualCost := pyx.DivN(pyx.SumN(actualTerms...), pyx.I(1_000_000))
	realized := pyx.Fl(0.0)
	if len(basePriced) > 0 && len(kept) > 0 {
		realized = pyx.MaxN(pyx.Fl(0.0), pyx.SubN(stdBaseline, stdActual))
	}

	keptList := make([]pyx.Num, len(dbSvRouteRoutingClasses))
	for i, k := range dbSvRouteRoutingClasses {
		keptList[i] = keptTotals[k]
	}
	compared := pyx.SumN(keptList...)
	windowTokens := pyx.AddN(pyx.AddN(pyx.AddN(pyx.I(unpricedTokens), pyx.I(freeTokens)), pooled), unsplit)

	// POTENTIAL
	fraction := dbSvRouteFloatEnv(c, "TOKEN_OPTIMIZER_ROUTABLE_OPUS_FRACTION", 0.2, "0.2")
	target := dbcore.DbPricingRoutingTargetModel(c)
	targetRates := rates(target)
	byTok := map[string]pyx.Num{}
	byUSD := map[string]pyx.Num{}
	for _, k := range dbSvRouteRoutingClasses {
		byTok[k], byUSD[k] = pyx.I(0), pyx.Fl(0.0)
	}
	for _, m := range pricedModels {
		if famOf[m] != "opus" || targetRates == nil {
			continue
		}
		mRates := rates(m)
		for _, k := range []string{"fresh_input", "output"} {
			tok := priced[m].get(k)
			if !tok.Truthy() {
				continue
			}
			scaled := pyx.MulN(tok, pyx.Fl(fraction))
			byTok[k] = pyx.AddN(byTok[k], scaled)
			byUSD[k] = pyx.AddN(byUSD[k], pyx.DivN(pyx.MulN(scaled, pyx.Fl(float64(mRates[k]-targetRates[k]))), pyx.I(1_000_000)))
		}
	}
	collect := func(m map[string]pyx.Num, keys []string) pyx.Num {
		items := make([]pyx.Num, len(keys))
		for i, k := range keys {
			items[i] = m[k]
		}
		return pyx.SumN(items...)
	}
	potentialCost := pyx.MaxN(pyx.Fl(0.0), collect(byUSD, dbSvRouteRoutingClasses))
	potentialTokens := pyx.Round0(collect(byTok, dbSvRouteRoutingClasses))
	monthly := pyx.Round0(pyx.MulN(pyx.DivN(pyx.I(potentialTokens), pyx.I(max(days, 1))), pyx.I(30)))
	billable := pyx.Round0(collect(byTok, dbcore.DbPricingBillableClasses))
	opusShare := pyx.PtQMustNum(pyx.PtQGet(curShares, "opus", 0.0))

	tokenClasses := []any{}
	byClass := pyx.JsonObj{}
	for _, k := range dbSvRouteRoutingClasses {
		if byTok[k].Truthy() {
			tokenClasses = append(tokenClasses, k)
		}
		if byTok[k].Truthy() || byUSD[k].Truthy() {
			byClass = append(byClass, pyx.JsonKV{K: k, V: pyx.JsonObj{{K: "tokens", V: pyx.Round0(byTok[k])}, {K: "usd", V: pyx.RoundN(byUSD[k], 4).Value()}}})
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
	rateBasis := pyx.JsonObj{}
	for _, f := range fams {
		if b, ok := famRateBasis[f]; ok {
			rateBasis = append(rateBasis, pyx.JsonKV{K: f, V: b})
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
	baseOpus, has := pyx.JsonObjGet(baseShares, "opus")
	if !has {
		baseOpus = 0.0
	}
	baseOpusN := dbSvRouteNum(baseOpus)
	comparedShare := any(0.0)
	if pyx.GT(windowTokens, pyx.I(0)) {
		comparedShare = pyx.RoundN(pyx.DivN(compared, windowTokens), 4).Value()
	}
	evidence := "unavailable"
	if pyx.GT(compared, pyx.I(0)) && len(basePriced) > 0 {
		evidence = "estimated"
	}
	actZero, _ := pyx.JsonObjGet(*zero, "activity_coverage")
	out := pyx.JsonObj{
		{K: "activity_coverage", V: dbcore.DbCopy(actZero)},
		{K: "realized_cost_usd", V: pyx.RoundN(realized, 4).Value()},
		{K: "potential_cost_usd", V: pyx.RoundN(potentialCost, 4).Value()},
		{K: "potential_tokens", V: potentialTokens},
		{K: "potential_tokens_monthly", V: monthly},
		{K: "potential_billable_tokens", V: billable},
		{K: "potential_token_classes", V: tokenClasses},
		{K: "potential_by_class", V: byClass},
		{K: "potential_basis", V: "api_rate_equivalent"},
		{K: "target_model", V: target},
		{K: "pricing_basis", V: "per_token_class_generation_card"},
		{K: "premium_models", V: premiumList},
		{K: "premium_share", V: pyx.RoundN(premiumShare, 4).Value()},
		{K: "premium_cost_usd", V: pyx.RoundN(premiumCost, 4).Value()},
	}
	out = append(out, coverageFields()...)
	out = append(out,
		pyx.JsonKV{K: "baseline_opus_share", V: pyx.RoundN(baseOpusN, 4).Value()},
		pyx.JsonKV{K: "current_opus_share", V: pyx.RoundN(opusShare, 4).Value()},
		pyx.JsonKV{K: "measured_baseline_opus_share", V: nil},
		pyx.JsonKV{K: "measured_baseline_realized_cost_usd", V: nil},
		pyx.JsonKV{K: "measured_baseline_source", V: nil},
		pyx.JsonKV{K: "measured_baseline_first_date", V: nil},
		pyx.JsonKV{K: "baseline_stated", V: baseStated},
		pyx.JsonKV{K: "routable_fraction", V: fraction},
		pyx.JsonKV{K: "realized_basis", V: "standardized_reference_card"},
		pyx.JsonKV{K: "baseline_rate_basis", V: rateBasis},
		pyx.JsonKV{K: "baseline_reference_priced", V: refList},
		pyx.JsonKV{K: "standardized_baseline_cost_usd", V: pyx.RoundN(stdBaseline, 4).Value()},
		pyx.JsonKV{K: "standardized_actual_cost_usd", V: pyx.RoundN(stdActual, 4).Value()},
		pyx.JsonKV{K: "actual_cost_usd", V: pyx.RoundN(actualCost, 4).Value()},
		pyx.JsonKV{K: "generation_price_delta_usd", V: pyx.RoundN(pyx.SubN(actualCost, stdActual), 4).Value()},
		pyx.JsonKV{K: "compared_share", V: comparedShare},
		pyx.JsonKV{K: "evidence", V: evidence},
	)
	return out
}

// dbSvRouteTrunc is int(x) of a sum (int stays, a float truncates).
func dbSvRouteTrunc(n pyx.Num) int64 {
	if !n.IsF {
		return n.I
	}
	if n.F != n.F || n.F-n.F != 0 {
		dbSvRouteThrow("value")
	}
	return pyx.TruncInt(n.F)
}

// ---- routing_credit.baseline ---------------------------------------------------------------

// dbSvRouteCreditBaseline is routing_credit.baseline(f) -> (shares, source, stated, early_mix)
// without early_mix (unused here); shares nil and source "" are None.
func dbSvRouteCreditBaseline(c *dbcore.DbCtx) (any, any, bool) {
	frozen := pyx.JsonObj{}
	if st := dbSvRouteBaselineState(c); st != nil {
		frozen = st
	}
	shares := pyx.PtQGet(frozen, "model_shares", nil)
	if !pyx.PtQTruthy(shares) {
		shares = pyx.JsonObj{}
	}
	statedFrozen := ledger.ColCtdJSONEqStr(pyx.PtQGet(frozen, "opus_share_source", nil), "pretool_baseline")
	window := dbSvRouteDict(pyx.PtQGet(frozen, "window", nil))
	coverage := pyx.PtQGet(window, "coverage", nil)
	if !pyx.PtQTruthy(coverage) && pyx.PtQTruthy(pyx.PtQGet(window, "start", nil)) && pyx.PtQTruthy(pyx.PtQGet(window, "end", nil)) {
		date, source := DbSvRouteInstallEvidence(c)
		cov := dbSvRouteWindowCoverage(pyx.PtQGet(window, "start", nil), pyx.PtQGet(window, "end", nil), date, source)
		coverage, _ = pyx.JsonObjGet(cov, "coverage")
	}
	if pyx.PtQTruthy(shares) && !statedFrozen && ledger.ColCtdJSONEqStr(coverage, "pre_install") {
		return shares, "frozen_baseline", false
	}
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	mix := dbSvRouteDict(pyx.PtQGet(snap, "model_mix", nil))
	if ledger.ColCtdJSONEqInt(pyx.PtQGet(mix, "activity_basis", nil), 1) && pyx.PtQTruthy(pyx.PtQGet(mix, "shares", nil)) {
		return pyx.PtQGet(mix, "shares", nil), "snapshot", false
	}
	early, hasEarly := dbcore.DbPricingEarliestModelMix(c, 14)
	first := ""
	if hasEarly {
		first, _ = pyx.PtQGet(early, "first_date", "").(string)
	}
	boundary, _ := DbSvRouteInstallEvidence(c)
	if boundary == "" {
		if ts := pyx.PtQGet(snap, "timestamp", nil); pyx.PtQTruthy(ts) {
			boundary = pyx.RuneHead(pyx.PtQStr(ts), 10)
		}
	}
	if boundary == "" {
		boundary = dbcore.DbDate(c.Now(), c.Loc).Format("2006-01-02")
	}
	if hasEarly && pyx.PtQTruthy(pyx.PtQGet(early, "shares", nil)) && (first == "" || first < boundary) {
		return pyx.PtQGet(early, "shares", nil), "history", false
	}
	if stated, ok := dbcore.DbPricingPretoolBaselineMix(c); ok {
		return stated, "pretool_baseline", true
	}
	if pyx.PtQTruthy(shares) && statedFrozen {
		return shares, "frozen_baseline", true
	}
	if pyx.PtQTruthy(shares) && pyx.PtQTruthy(pyx.PtQGet(window, "end", nil)) {
		return shares, "frozen_baseline", false
	}
	return nil, nil, false
}

// ---- baseline_provenance -------------------------------------------------------------------

// dbSvRouteReadJSON is baseline_provenance._read_json(path) or {}.
func dbSvRouteReadJSON(path string) pyx.JsonObj {
	v, ok := collect.ColTailReadJSON(path, "db_sv_route_read_json")
	if !ok {
		return pyx.JsonObj{}
	}
	d, isDict := v.(pyx.JsonObj)
	if !isDict {
		return pyx.JsonObj{}
	}
	return d
}

// dbSvRouteDay is baseline_provenance._day(value): ok=false is None.
func dbSvRouteDay(v any) (time.Time, bool) {
	if s, isStr := v.(string); isStr {
		return collect.ColBfDay(s)
	}
	return time.Time{}, false // str(<non-str>)[:10] never parses as a date
}

func DbSvRouteISO(t time.Time) string { return t.Format("2006-01-02") }

// DbSvRouteDaysBetween is (b - a).days for two midnight datetimes (any year range).
func DbSvRouteDaysBetween(a, b time.Time) int64 {
	d := b.Unix() - a.Unix()
	q := d / 86400
	if d%86400 != 0 && d < 0 {
		q--
	}
	return q
}

// DbSvRouteInstallEvidence is install_evidence(facade) -> (date, source) ("" = None).
func DbSvRouteInstallEvidence(c *dbcore.DbCtx) (string, string) {
	var best time.Time
	source := ""
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	if d, ok := dbSvRouteDay(pyx.PtQGet(snap, "timestamp", nil)); ok {
		best, source = d, "snapshot"
	}
	if settings.SsStructExists(c.TrendsDB) {
		if d, ok := collect.ColBfFirstEventDay(&store.ColEnv{TrendsPath: c.TrendsDB}); ok && (source == "" || d.Before(best)) {
			best, source = d, "first_event"
		}
	}
	if source != "" {
		return DbSvRouteISO(best), source
	}
	if d, ok := dbSvRouteEarliestSessionDay(c); ok {
		return DbSvRouteISO(d), "earliest_session"
	}
	return "", ""
}

// dbSvRouteEarliestSessionDay is baseline_provenance._earliest_session_day(facade).
func dbSvRouteEarliestSessionDay(c *dbcore.DbCtx) (d time.Time, ok bool) {
	if !settings.SsStructExists(c.TrendsDB) {
		return time.Time{}, false
	}
	dbSvRouteCatch(func() {
		db := dbSvCoreDB(c)
		if store.ColEnsureActivityView(db) != nil {
			return
		}
		row, err := db.QueryRow("SELECT MIN(date) FROM session_activity WHERE date >= '2000'")
		if err != nil || row == nil || !dbcore.DbPricingSQLTruthy(row[0]) {
			return
		}
		d, ok = dbSvRouteDay(row[0])
	}, "*")
	return d, ok
}

// dbSvRouteWindowCoverage is window_coverage(start, end, {"date": date, "source": source}).
func dbSvRouteWindowCoverage(start, end any, date, source string) pyx.JsonObj {
	s, okS := dbSvRouteDay(start)
	e, okE := dbSvRouteDay(end)
	isoOr := func(t time.Time, ok bool) any {
		if !ok {
			return nil
		}
		return DbSvRouteISO(t)
	}
	out := pyx.JsonObj{{K: "start", V: isoOr(s, okS)}, {K: "end", V: isoOr(e, okE)}, {K: "coverage", V: "unknown"},
		{K: "install_date", V: dbcore.DbPricingNullable(date)}, {K: "install_source", V: dbcore.DbPricingNullable(source)},
		{K: "window_days", V: nil}, {K: "post_install_days", V: nil}}
	if !okS || !okE || e.Before(s) {
		return out
	}
	days := DbSvRouteDaysBetween(s, e) + 1
	out = quality.JsonObjSet(out, "window_days", days)
	d, okD := collect.ColBfDay(date)
	if !okD || (source != "snapshot" && source != "first_event") {
		return out
	}
	post := int64(0)
	if !d.After(e) {
		from := s
		if d.After(s) {
			from = d
		}
		post = DbSvRouteDaysBetween(from, e) + 1
	}
	out = quality.JsonObjSet(out, "post_install_days", post)
	switch {
	case post <= max(1, pyx.TruncInt(float64(days)*0.10)):
		out = quality.JsonObjSet(out, "coverage", "pre_install")
	case !d.After(s):
		out = quality.JsonObjSet(out, "coverage", "post_install")
	default:
		out = quality.JsonObjSet(out, "coverage", "partial")
	}
	return out
}

// dbSvRouteSpan is _span(cov).
func dbSvRouteSpan(cov pyx.JsonObj) string {
	s, e := pyx.PtQGet(cov, "start", nil), pyx.PtQGet(cov, "end", nil)
	if pyx.PtQTruthy(s) && pyx.PtQTruthy(e) {
		return pyx.PtQStr(s) + " to " + pyx.PtQStr(e)
	}
	return ""
}

// dbSvRouteTransformationCopy is _transformation_copy(cov) -> (lead, note).
func dbSvRouteTransformationCopy(cov pyx.JsonObj) (string, string) {
	span := dbSvRouteSpan(cov)
	where := ""
	if span != "" {
		where = " (" + span + ")"
	}
	state, _ := pyx.PtQGet(cov, "coverage", nil).(string)
	if state == "pre_install" {
		return "compared with your own baseline from before you installed" + where + ".", ""
	}
	lead := "compared with your earliest tracked month" + where + "."
	var note string
	switch state {
	case "post_install":
		note = "Token Optimizer was already running in that month (installed " + dbSvRoutePct(pyx.PtQGet(cov, "install_date", nil)) +
			"), so this is the change since then. Your usage from before install is not on record, so no " +
			"before-and-after-install gap can be measured."
	case "partial":
		note = "Token Optimizer was installed on " + dbSvRoutePct(pyx.PtQGet(cov, "install_date", nil)) +
			", inside that month (" + strconv.FormatInt(pyx.PtQGet(cov, "post_install_days", int64(0)).(int64), 10) +
			" of its " + strconv.FormatInt(pyx.PtQGet(cov, "window_days", int64(0)).(int64), 10) +
			" days came after install), so part of the baseline is not from before install."
	default:
		note = "The install date is not on record, so it is not known whether Token Optimizer " +
			"was already running in that month."
	}
	if ledger.ColCtdJSONEqStr(pyx.PtQGet(cov, "pending_anchor", nil), "building") {
		note += " A closer baseline is still being built from your older transcripts; " +
			"this figure will update when it is ready."
	}
	return lead, note
}

// dbSvRoutePct is "%s" % v for a str-or-None value.
func dbSvRoutePct(v any) string {
	s, _ := pyx.StrScalar(v)
	return s
}

// dbSvRouteTransformation is baseline_provenance.transformation(facade, baseline, weight_pool)
// (nil for None; wp nil for no pool).
func dbSvRouteTransformation(c *dbcore.DbCtx, baseline pyx.JsonObj, wp *DbSvRoutePool) (res any) {
	if dbSvRouteCatch(func() { res = dbSvRouteTransformationTry(c, baseline, wp) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteTransformationTry(c *dbcore.DbCtx, baseline pyx.JsonObj, wp *DbSvRoutePool) any {
	window := dbSvRouteDict(pyx.PtQGet(baseline, "window", nil))
	anchor, start, end := "frozen_session", pyx.PtQGet(window, "start", nil), pyx.PtQGet(window, "end", nil)
	var pending any
	if wp != nil {
		var ok bool
		if anchor, start, end, pending, ok = dbSvRoutePoolAnchor(c, wp, start, end); !ok {
			return nil // datetime() of a bad month raised: except Exception
		}
	}
	unit := "session"
	if wp != nil {
		unit = DbSvRouteUnitWord(wp.Unit, "request")
	}
	date, source := DbSvRouteInstallEvidence(c)
	cov := dbSvRouteWindowCoverage(start, end, date, source)
	if ledger.ColCtdJSONEqStr(pyx.PtQGet(window, "coverage", nil), "post_install") {
		cov = quality.JsonObjSet(cov, "coverage", "post_install")
	}
	stated := ledger.ColCtdJSONEqStr(pyx.PtQGet(baseline, "opus_share_source", nil), "pretool_baseline")
	share := 0.0
	if dbSvRouteCatch(func() { share = dbSvRouteFloat(pyx.PtQGet(baseline, "opus_share", nil)) }, "type", "value") {
		stated, share = false, 0.0
	}
	mixSource := "current_mix"
	switch {
	case stated:
		mixSource = "stated"
	case pyx.PtQTruthy(pyx.PtQGet(baseline, "model_shares", nil)) || share > 0:
		mixSource = "measured"
	}
	cov = append(cov, pyx.JsonKV{K: "anchor", V: anchor}, pyx.JsonKV{K: "pending_anchor", V: pending}, pyx.JsonKV{K: "mix_source", V: mixSource})
	lead, note := dbSvRouteTransformationCopy(cov)
	cov = append(cov, pyx.JsonKV{K: "lead", V: lead}, pyx.JsonKV{K: "note", V: note})
	if st, _ := pyx.PtQGet(cov, "coverage", nil).(string); st == "post_install" || st == "partial" {
		span := dbSvRouteSpan(cov)
		where := ""
		if span != "" {
			where = " (" + span + ")"
		}
		cov = append(cov,
			pyx.JsonKV{K: "versus", V: "at your earliest month's cost per " + unit},
			pyx.JsonKV{K: "versus_label", V: "At your earliest month's cost per " + unit},
			pyx.JsonKV{K: "claim", V: "At the cost per " + unit + " of your earliest tracked month" + where +
				", this period would cost you this much more."})
	}
	notes := map[string]string{
		"stated":      "stated by you (set-baseline)",
		"measured":    "measured in your earliest tracked month",
		"current_mix": "not measured, so your current mix is used on both sides",
	}
	return append(cov, pyx.JsonKV{K: "mix_note", V: notes[mixSource]})
}

// dbSvRouteRoutingWindow is _routing_window(facade, source) (nil = None).
func dbSvRouteRoutingWindow(c *dbcore.DbCtx, source string) (any, any) {
	switch source {
	case "snapshot":
		snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
		if end, ok := dbSvRouteDay(pyx.PtQGet(snap, "timestamp", nil)); ok {
			return DbSvRouteISO(end.AddDate(0, 0, -14)), DbSvRouteISO(end)
		}
	case "frozen_baseline":
		state := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"))
		window := dbSvRouteDict(pyx.PtQGet(state, "window", nil))
		return pyx.PtQGet(window, "start", nil), pyx.PtQGet(window, "end", nil)
	case "history":
		early, _ := dbcore.DbPricingEarliestModelMix(c, 14)
		if first, ok := dbSvRouteDay(pyx.PtQGet(early, "first_date", nil)); ok {
			return DbSvRouteISO(first), DbSvRouteISO(first.AddDate(0, 0, 14))
		}
	}
	return nil, nil
}

// dbSvRouteProvenance is baseline_provenance.routing(facade, result) (nil for None).
func dbSvRouteProvenance(c *dbcore.DbCtx, result pyx.JsonObj) (res any) {
	if dbSvRouteCatch(func() { res = dbSvRouteProvenanceTry(c, result) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteProvenanceTry(c *dbcore.DbCtx, result pyx.JsonObj) any {
	src := pyx.PtQGet(result, "baseline_source", nil)
	if !pyx.PtQTruthy(src) {
		return nil
	}
	source, isStr := src.(string)
	if !isStr {
		pyx.PtQFail("db_sv_route_baseline_source_type")
	}
	pct := ""
	share := dbSvRouteCatch(func() {
		f := dbSvRouteFloat(pyx.PtQGet(result, "baseline_opus_share", nil))
		x := float64(f * 100)
		switch {
		case x != x:
			dbSvRouteThrow("value") // round(nan): ValueError
		case x-x != 0:
			dbSvRouteThrow("overflow") // round(inf): OverflowError, out of the inner except
		}
		pct = strconv.FormatInt(pyx.Round0(pyx.Fl(x)), 10) + "%"
	}, "type", "value")
	_ = share
	if source == "pretool_baseline" || pyx.PtQTruthy(pyx.PtQGet(result, "baseline_stated", nil)) {
		return pyx.JsonObj{{K: "source", V: source}, {K: "kind", V: "stated"}, {K: "coverage", V: "stated"},
			{K: "lead", V: "At your stated " + pct + " Opus baseline."},
			{K: "short", V: "assuming " + pct + " Opus before Token Optimizer"},
			{K: "ledger", V: "Estimated routing, at your stated " + pct + " Opus baseline"}}
	}
	date, isrc := DbSvRouteInstallEvidence(c)
	var cov pyx.JsonObj
	if source == "snapshot" && isrc == "snapshot" {
		start, end := dbSvRouteRoutingWindow(c, source)
		cov = dbSvRouteWindowCoverage(start, end, "", "")
		cov = quality.JsonObjSet(cov, "coverage", "pre_install")
		cov = quality.JsonObjSet(cov, "install_date", date)
		cov = quality.JsonObjSet(cov, "install_source", "snapshot")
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
	switch st, _ := pyx.PtQGet(cov, "coverage", nil).(string); st {
	case "pre_install":
		lead = "Compared with your measured model mix before install (" + pct + " Opus" + when + ")."
		short = "against your measured " + pct + " Opus mix before install"
	case "post_install", "partial":
		lead = "Compared with your earliest measured model mix (" + pct + " Opus" + when + "). Token Optimizer was " +
			"already running then (installed " + dbSvRoutePct(pyx.PtQGet(cov, "install_date", nil)) + "), so this is the shift since that period and " +
			"understates the shift since install."
		short = "against your earliest measured mix, " + pct + " Opus" + when + ", with Token Optimizer already " +
			"running"
	default:
		lead = "Compared with your earliest measured model mix (" + pct + " Opus" + when + "). The install date is " +
			"not on record, so it is not known whether Token Optimizer was already running " +
			"then."
		short = "against your earliest measured mix, " + pct + " Opus" + when
	}
	return append(cov, pyx.JsonKV{K: "source", V: source}, pyx.JsonKV{K: "kind", V: "measured"}, pyx.JsonKV{K: "lead", V: lead},
		pyx.JsonKV{K: "short", V: short}, pyx.JsonKV{K: "ledger", V: "Estimated routing, " + short})
}

// ---- install_baseline ----------------------------------------------------------------------

const dbSvRouteBaselineVersion = 5 // measure._BASELINE_VERSION

// dbSvRouteBaselineState is _get_baseline_state() = install_baseline.get(True) (nil = None).
func dbSvRouteBaselineState(c *dbcore.DbCtx) pyx.JsonObj {
	path := filepath.Join(c.SnapshotDir, "baseline_state.json")
	oldV, read := collect.ColTailReadJSON(path, "db_sv_route_baseline_json")
	old, isDict := oldV.(pyx.JsonObj)
	if read && isDict && ledger.ColCtdJSONEqInt(pyx.PtQGet(old, "version", nil), dbSvRouteBaselineVersion) &&
		ledger.ColCtdJSONEqInt(pyx.PtQGet(old, "activity_basis", nil), 1) {
		return old
	}
	if read && isDict {
		v := pyx.PtQGet(old, "version", nil)
		if !ledger.ColCtdJSONEqInt(v, 3) && !ledger.ColCtdJSONEqInt(v, 4) && !ledger.ColCtdJSONEqInt(v, 5) {
			return nil
		}
	}
	usableOld := read && isDict && ledger.ColCtdJSONEqInt(pyx.PtQGet(old, "activity_basis", nil), 1) &&
		pyx.PtQTruthy(pyx.PtQGet(old, "typical_session", nil))
	if usableOld {
		if _, src := DbSvRouteInstallEvidence(c); src != "snapshot" && src != "first_event" {
			return old
		}
	}
	state := dbSvRouteComputeBaseline(c)
	elapsed := false
	if state != nil {
		w, _ := pyx.PtQGet(state, "window", nil).(pyx.JsonObj)
		elapsed = pyx.PtQTruthy(pyx.PtQGet(w, "elapsed", nil))
	}
	if state == nil || !elapsed {
		if usableOld {
			return old
		}
		if oldV == nil {
			if adopted := dbSvRouteAdopt(c); adopted != nil && ledger.ColCtdJSONEqInt(pyx.PtQGet(adopted, "activity_basis", nil), 1) {
				return adopted
			}
		}
		return state
	}
	// A shrinking baseline means the history thinned: the incumbent stays, the candidate is
	// parked beside it (OSError: pass).
	if usableOld && dbSvRouteShrinkMaterial(c, old, state) {
		cand := append(append(pyx.JsonObj{}, state...),
			pyx.JsonKV{K: "rejected_reason", V: "materially smaller than the existing baseline"},
			pyx.JsonKV{K: "rejected_at", V: dbSmallISO(DbSmallNaive(c))},
			pyx.JsonKV{K: "incumbent_cost_usd", V: pyx.RoundN(pyx.Fl(dbSvRouteBaselineCost(c, old)), 4).F},
			pyx.JsonKV{K: "candidate_cost_usd", V: pyx.RoundN(pyx.Fl(dbSvRouteBaselineCost(c, state)), 4).F})
		_ = collect.ColTailWriteBaselineState(filepath.Join(c.SnapshotDir, "baseline_state.candidate.json"), cand)
		return old
	}
	if isDict {
		// The older version is kept once as baseline_state.v<version>.json (shutil.copy2); an
		// OSError there skips the freeze and returns the state unstamped.
		ver, _ := pyx.PtQNumOf(pyx.PtQGet(old, "version", nil)) // a known version: a number
		backup := filepath.Join(c.SnapshotDir, "baseline_state.v"+ver.Str()+".json")
		if _, err := os.Stat(backup); err != nil {
			if !os.IsNotExist(err) || MtCopy2(path, backup) != nil {
				return state
			}
		}
	}
	state = append(state, pyx.JsonKV{K: "captured_at", V: dbSmallISO(DbSmallNaive(c))}, pyx.JsonKV{K: "source", V: "frozen_from_history"})
	_ = collect.ColTailWriteBaselineState(path, state) // OSError: pass
	return state
}

// dbSvRouteShrinkMaterial is _baseline_shrink_is_material(incumbent, candidate).
func dbSvRouteShrinkMaterial(c *dbcore.DbCtx, incumbent, candidate pyx.JsonObj) (material bool) {
	costPct, readPct := 0.15, 0.25 // _BASELINE_SHRINK_COST_PCT, _BASELINE_SHRINK_CACHE_READ_PCT
	incCost, candCost := dbSvRouteBaselineCost(c, incumbent), dbSvRouteBaselineCost(c, candidate)
	if incCost > 0 && candCost < float64(incCost*(1-costPct)) {
		return true
	}
	if dbSvRouteCatch(func() {
		incCR := dbSvRouteFloat(pyx.PtQGet(dbSvRouteDict(pyx.PtQGet(incumbent, "typical_session", nil)), "cache_read", nil))
		candCR := dbSvRouteFloat(pyx.PtQGet(dbSvRouteDict(pyx.PtQGet(candidate, "typical_session", nil)), "cache_read", nil))
		material = incCR > 0 && candCR < float64(incCR*(1-readPct))
	}, "type", "value") {
		return false
	}
	return material
}

// dbSvRouteBaselineCost is _baseline_priced_cost(data): one typical_session at the
// baseline's own model shares (0.0 on a KeyError / TypeError / ValueError).
func dbSvRouteBaselineCost(c *dbcore.DbCtx, data pyx.JsonObj) float64 {
	tsV, has := dbcore.DbGet(data, "typical_session")
	if !has {
		return 0
	}
	models := map[string]prices.ColCard{}
	if td := dbcore.DbPricingTierData(c, ""); td != nil {
		models = td.Models
	}
	sharesV := pyx.PtQGet(data, "model_shares", nil)
	if !pyx.PtQTruthy(sharesV) {
		return 0
	}
	shares, isDict := sharesV.(pyx.JsonObj)
	if !isDict {
		pyx.PtQFail("db_sv_route_baseline_shares_type") // .items() of a non-dict: AttributeError
	}
	total := 0.0
	for _, kv := range shares {
		if !pyx.PtQTruthy(kv.V) {
			continue
		}
		share, st := pyx.FloatAny(kv.V)
		if st != pyx.FloatOK {
			return 0
		}
		norm, ok := prices.ColNormalizeModelName(kv.K)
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
		ts, isDict := tsV.(pyx.JsonObj)
		if !isDict {
			return 0 // ts["..."] of a non-dict: TypeError
		}
		var parts [4]float64
		for i, k := range []string{"fresh_input", "output", "cache_read", "cache_write"} {
			v, has := dbcore.DbGet(ts, k)
			if !has {
				return 0
			}
			n, isNum := pyx.PtQNumOf(v)
			if !isNum {
				return 0
			}
			parts[i] = n.Float()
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
	data     pyx.JsonObj
	ts, cost float64
}

// dbSvRouteAdopt is _adopt_orphaned_baseline(): the candidate with the oldest captured_at
// (ties: the larger priced cost), migrated and stamped; nil is None. Nothing is written.
func dbSvRouteAdopt(c *dbcore.DbCtx) pyx.JsonObj {
	cands := dbSvRouteAdoptionCandidates(c)
	if len(cands) == 0 {
		return nil
	}
	for i := range cands {
		ts, has := collect.ColLREpoch(pyx.PtQGet(cands[i].data, "captured_at", nil))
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
	d := append(pyx.JsonObj{}, best.data...)
	// _migrate_baseline: a well-formed candidate is version 3, 4 or 5.
	if v := pyx.PtQGet(d, "version", nil); !ledger.ColCtdJSONEqInt(v, dbSvRouteBaselineVersion) {
		if _, has := dbcore.DbGet(d, "structural_overhead_tokens"); !has {
			d = append(d, pyx.JsonKV{K: "structural_overhead_tokens", V: int64(0)})
		}
		d = quality.JsonObjSet(d, "version", int64(dbSvRouteBaselineVersion))
		d = quality.JsonObjSet(d, "migrated_from_version", v)
	}
	d = quality.JsonObjSet(d, "adopted_from", best.path)
	d = quality.JsonObjSet(d, "adopted_at", dbSmallISO(DbSmallNaive(c)))
	return quality.JsonObjSet(d, "adoption_rule", "oldest_captured_at")
}

// dbSvRouteAdoptionCandidates is _baseline_adoption_candidates(): the well-formed baselines of
// the sibling plugin identities (data and data.* dirs), then the legacy backup dir's.
func dbSvRouteAdoptionCandidates(c *dbcore.DbCtx) []dbSvRouteCand {
	if pyx.StripSpace(c.Getenv("TOKEN_OPTIMIZER_BASELINE_ADOPT")) == "0" {
		return nil
	}
	var out []dbSvRouteCand
	consider := func(path, base string) {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() || platform.IsSymlink(path) || st.Size() > 256*1024 { // _BASELINE_MAX_BYTES
			return
		}
		if !platform.IsSafeSubdir(filepath.Dir(path), base) {
			return
		}
		resolved, err := platform.ResolveStrict(path)
		if err != nil || !platform.IsRelativeTo(resolved, platform.ResolveLoose(base)) {
			return
		}
		v, ok := collect.ColTailReadJSON(path, "db_sv_route_adopt_json")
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
			if platform.IsSymlink(variant) || !platform.IsDirFollow(variant) {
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
func dbSvRouteSiblings(c *dbcore.DbCtx, base string) []string {
	var all []string
	if platform.IsDirFollow(base) {
		for _, p := range dbSvRouteGlobPrefix(base, "token-optimizer-") {
			if platform.IsSafeSubdir(p, base) {
				all = append(all, p)
			}
		}
	}
	active := ""
	if c.PluginData != "" {
		active = platform.ResolveLoose(c.PluginData)
	}
	var out []string
	for _, p := range all {
		if active != "" && platform.SamePath(platform.ResolveLoose(p), active) {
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
func dbSvRouteWellFormed(v any) (pyx.JsonObj, bool) {
	d, isDict := v.(pyx.JsonObj)
	if !isDict {
		return nil, false
	}
	ver := pyx.PtQGet(d, "version", nil)
	if !ledger.ColCtdJSONEqInt(ver, 3) && !ledger.ColCtdJSONEqInt(ver, 4) && !ledger.ColCtdJSONEqInt(ver, 5) {
		return nil, false
	}
	ts, isDict := pyx.PtQGet(d, "typical_session", nil).(pyx.JsonObj)
	if !isDict {
		return nil, false
	}
	for _, k := range []string{"fresh_input", "cache_write", "cache_read", "output"} {
		n, isNum := pyx.PtQNumOf(pyx.PtQGet(ts, k, nil))
		if !isNum || pyx.LT(n, pyx.I(0)) {
			return nil, false
		}
	}
	shares, isDict := pyx.PtQGet(d, "model_shares", nil).(pyx.JsonObj)
	return d, isDict && len(shares) > 0
}

var dbSvRouteISODayRe = pyx.LazyRe(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// dbSvRouteFromISO is datetime.fromisoformat(str(v)[:10]) (ValueError raised as "value").
func dbSvRouteFromISO(v any) time.Time {
	if v == nil {
		dbSvRouteThrow("value") // "None"
	}
	s := pyx.RuneHead(dbcore.DbPricingSQLStr(v), 10)
	if !dbSvRouteISODayRe().MatchString(s) {
		pyx.PtQFail("db_sv_route_iso_day_shape") // fromisoformat's other shapes are not reproduced
	}
	if !store.ColActivityDay(s) {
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
		return "f:" + pyx.FloatStr(x)
	case string:
		return "s:" + x
	case []byte:
		return "b:" + string(x)
	}
	pyx.PtQFail("db_sv_route_key_type")
	return ""
}

// dbSvRouteComputeBaseline is install_baseline.compute() (nil = None).
func dbSvRouteComputeBaseline(c *dbcore.DbCtx) (state pyx.JsonObj) {
	if dbSvRouteCatch(func() { state = dbSvRouteComputeBaselineTry(c) }, "sqlite", "os", "value", "type", "overflow") {
		return nil
	}
	return state
}

func dbSvRouteComputeBaselineTry(c *dbcore.DbCtx) pyx.JsonObj {
	db := dbSvCoreDB(c)
	if store.ColEnsureActivityView(db) != nil {
		dbSvRouteThrow("sqlite")
	}
	rows, err := db.Query("SELECT date,id,input_tokens,output_tokens,cache_create_5m_tokens," +
		"cache_create_1h_tokens,cache_hit_rate FROM session_activity " +
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain,0)=0 ORDER BY date,id")
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	if len(rows) == 0 {
		return nil
	}
	date, source := DbSvRouteInstallEvidence(c)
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
	type acc struct{ v [5]pyx.Num }
	var order []string
	vectors := map[string]*acc{}
	num := func(v any) pyx.Num {
		if !dbcore.DbPricingSQLTruthy(v) {
			return pyx.I(0)
		}
		return dbSvRouteNum(v)
	}
	for _, r := range selected {
		k := dbSvRouteKey(r[1])
		a, ok := vectors[k]
		if !ok {
			a = &acc{[5]pyx.Num{pyx.Fl(0), pyx.Fl(0), pyx.Fl(0), pyx.Fl(0), pyx.Fl(0)}}
			vectors[k] = a
			order = append(order, k)
		}
		for i := 0; i < 4; i++ {
			a.v[i] = pyx.AddN(a.v[i], num(r[i+2]))
		}
		a.v[4] = pyx.AddN(a.v[4], pyx.MulN(num(r[2]), num(r[6])))
	}
	windowRows := make([][]any, 0, len(order))
	for _, k := range order {
		a := vectors[k]
		hit := 0.0
		if a.v[0].Truthy() {
			hit = pyx.DivN(a.v[4], a.v[0]).F
		}
		windowRows = append(windowRows, []any{a.v[0].F, a.v[1].F, a.v[2].F, a.v[3].F, hit})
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
	if mr, err := db.Query("SELECT model, SUM(total_tokens) FROM model_daily WHERE date >= ? AND date < ? GROUP BY model",
		startS, endS); err == nil {
		for _, r := range mr {
			modelRows = append(modelRows, [2]any{r[0], r[1]})
		}
	}
	if len(modelRows) == 0 {
		if raw, err := db.Query("SELECT model_usage_json, all_model_usage_json FROM session_activity "+
			"WHERE date >= ? AND date < ? AND COALESCE(is_sidechain,0)=0", startS, endS); err == nil {
			for _, r := range raw {
				usage := dbcore.DbPricingSafeJSONDict(r[0])
				if len(usage) == 0 {
					usage = dbcore.DbPricingSafeJSONDict(r[1])
				}
				for _, kv := range usage {
					modelRows = append(modelRows, [2]any{kv.K, kv.V})
				}
			}
		}
	}
	var totals dbSvRouteOrdered
	for _, mr := range modelRows {
		model := ""
		if dbcore.DbPricingSQLTruthy(mr[0]) {
			s, isStr := mr[0].(string)
			if !isStr {
				pyx.PtQFail("db_sv_route_model_not_str")
			}
			model = s
		}
		family, ok := prices.ColNormalizeModelName(model)
		if !ok || family == "" || !pyx.PtQTruthy(mr[1]) {
			continue
		}
		tokens := dbSvRouteNum(mr[1])
		if !pyx.GT(tokens, pyx.I(0)) || dbcore.DbPricingClassRates(c, model) == nil {
			continue
		}
		totals.add(family, tokens)
	}
	grand := totals.sum()
	shares := pyx.JsonObj{}
	if grand.Truthy() {
		for _, k := range totals.keys {
			shares = append(shares, pyx.JsonKV{K: k, V: pyx.DivN(totals.vals[k], grand).F})
		}
	} else if mix, ok := dbcore.DbPricingPretoolBaselineMix(c); ok {
		shares = mix
	}
	source2 := "unavailable"
	switch {
	case grand.Truthy():
		source2 = "robust_earliest"
	case len(shares) > 0:
		source2 = "pretool_baseline"
	}
	snap := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, "snapshot_before.json"))
	overhead := dbSvRouteInt(pyx.PtQGet(dbSvRouteDict(pyx.PtQGet(snap, "totals", nil)), "estimated_total", int64(0)))
	opus := 0.0
	if v, ok := pyx.JsonObjGet(shares, "opus"); ok {
		opus = dbSvRouteNum(v).Float()
	}
	modelShares := pyx.JsonObj{}
	for _, kv := range shares {
		if pyx.PtQTruthy(kv.V) {
			modelShares = append(modelShares, pyx.JsonKV{K: kv.K, V: pyx.RoundN(pyx.Fl(dbSvRouteNum(kv.V).Float()), 4).F})
		}
	}
	r1 := func(x float64) float64 { return pyx.RoundN(pyx.Fl(x), 1).F }
	return pyx.JsonObj{
		{K: "version", V: int64(dbSvRouteBaselineVersion)}, {K: "activity_basis", V: int64(1)},
		{K: "typical_session", V: pyx.JsonObj{{K: "fresh_input", V: r1(vec[0])}, {K: "cache_write", V: r1(vec[1])},
			{K: "cache_read", V: r1(vec[2])}, {K: "output", V: r1(vec[3])}}},
		{K: "opus_share", V: pyx.RoundN(pyx.Fl(opus), 4).F}, {K: "opus_share_source", V: source2},
		{K: "model_shares", V: modelShares},
		{K: "window", V: pyx.JsonObj{{K: "start", V: startS}, {K: "end", V: end.AddDate(0, 0, -1).Format("2006-01-02")},
			{K: "sessions_used", V: used}, {K: "sessions_total", V: used}, {K: "elapsed", V: !DbSmallNaive(c).Before(end)},
			{K: "coverage", V: coverage}}},
		{K: "method", V: "winsorized_mean"}, {K: "winsor_pct", V: winsor},
		{K: "structural_overhead_tokens", V: overhead},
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
	sum4 := func(v [4]float64) float64 { return pyx.SumN(pyx.Fl(v[0]), pyx.Fl(v[1]), pyx.Fl(v[2]), pyx.Fl(v[3])).F }
	for i, r := range rows {
		vecs[i] = dbcore.DbPricingSessionTokenVector(r)
		totals[i] = sum4(vecs[i])
		if totals[i] != totals[i] {
			pyx.PtQFail("db_sv_route_winsor_nan") // sorting NaN is not reproduced
		}
	}
	sort.Float64s(totals)
	idx := pyx.Round0(pyx.Fl(float64(float64(n-1) * capPct)))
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
