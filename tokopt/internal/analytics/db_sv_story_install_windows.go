//go:build windows

package analytics

// db_sv_story_install_windows.go: savings.since_install (unit "savings-closes", see
// db_sv_story_close_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings._savings_since_install / _install_date                       DbSvStorySinceInstall
//	savings_story.since_install_summary (skip_comparison: no before_after;
//	  install_anchor: the merged view's since), excluded_since_install,
//	  routing_baseline_kind                                              below
//	savings._merged_savings_uncached for the keys since_install reads    dbSvStoryInstallFull
//	routing_period.strongest                                             dbSvStoryStrongest
//
// The merged view over the install window reuses the other units' entry points
// (dbSvCoreSavingsSummary / DbSvCoreCompressionSummary / dbSvCoreMergeV5 /
// dbSvCoreVerifiedLean, DbSvEstMerged, dbSvRouteRecipe + dbSvRouteProvenance) and the
// structural card (savings-structural's for a 30-day window, else computed for the
// window's length). session_effect.summary(days) is
// dbEffectSummary. The merged view's other parts (output_waste, cache_drop, stale reads,
// progressive disclosure, labels) are not read by since_install and are not computed.
//
// _savings_since_install catches every exception (None); the all_in block catches its
// own (all_in None). A raise these lines reproduce follows that path; a hand-off of the
// reused code (pyx.PtQFail) stays a hand-off.

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func dbSvStoryRaise(what string) { panic(dbcore.DbSvStoryExc{What: what}) }

// dbSvStoryCatch runs fn; caught=true when it raised a dbcore.DbSvStoryExc.
func dbSvStoryCatch(fn func()) (caught bool) {
	_, caught = platform.CatchAs[dbcore.DbSvStoryExc](fn)
	return caught
}

// dbSvStoryOrDict is `v or {}` for a value .get is called on (AttributeError raised).
func dbSvStoryOrDict(v any) pyx.JsonObj {
	if _, isBlob := v.([]byte); isBlob {
		dbSvStoryRaise("attribute")
	}
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		dbSvStoryRaise("attribute")
	}
	return d
}

// dbSvStoryFloatExc is float(v or 0) with TypeError / ValueError raised.
func dbSvStoryFloatExc(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_story_float_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		dbSvStoryRaise("float")
	}
	return f
}

// dbSvStoryIntExc is int(v or 0) with TypeError / ValueError raised.
func dbSvStoryIntExc(v any) int64 {
	n, ok := dbcore.DbPricingIntOrSkip(v)
	if !ok {
		dbSvStoryRaise("int")
	}
	return n
}

// dbSvStoryInstallDays is (datetime.now() - datetime.fromisoformat(d)).days + 1, clamped to
// [1, 3650].
func dbSvStoryInstallDays(c *dbcore.DbCtx, d string) int64 {
	day, ok := collect.ColBfDay(d)
	if !ok || DbSvRouteISO(day) != d {
		pyx.PtQFail("db_sv_story_install_date") // install_evidence returns a canonical date
	}
	days := DbSvRouteDaysBetween(day, DbSmallNaive(c)) + 1
	return max(1, min(days, 3650))
}

// DbSvStorySinceInstall mirrors savings._savings_since_install(); nil is None. fresh: the
// cold-guard estimate is taken again (the markers were resolved since the merged view ran).
func DbSvStorySinceInstall(c *dbcore.DbCtx, fresh bool) (out any) {
	d, _ := DbSvRouteInstallEvidence(c)
	if d == "" {
		return nil
	}
	if dbSvStoryCatch(func() { out = dbSvStorySinceInstallTry(c, d, fresh) }) {
		return nil
	}
	return out
}

func dbSvStorySinceInstallTry(c *dbcore.DbCtx, d string, fresh bool) pyx.JsonObj {
	days := dbSvStoryInstallDays(c, d)
	full := dbSvStoryInstallFull(c, days, d, fresh)
	// The merged view also scans the window's cache rebuilds: since_install does
	// not read the figure, but the scan leaves the window in cache_health.json.
	DbSvCoreCacheDropSavings(c, days)
	var effect any = pyx.JsonObj{}
	if _, raised := platform.CatchAs[dbcore.DbEffectRaise](func() { effect = dbEffectSummary(c, int(days)) }); raised {
		effect = pyx.JsonObj{} // except Exception: {}
	}
	full = quality.JsonObjSet(full, "session_effect", effect)

	measured := float64(dbSvStoryFloatExc(pyx.PtQGet(full, "total_cost_usd", int64(0))) - dbSvStoryVerbosityLogged(full).Float())
	routing := dbSvStoryOrDict(DbSvStoryGet(full, "model_routing"))
	source := dbSvStoryBaselineKind(routing)
	stated := source != nil
	statedRouting := 0.0
	if stated {
		statedRouting = pyx.MaxN(pyx.Fl(0.0), pyx.Fl(dbSvStoryFloatExc(DbSvStoryGet(routing, "realized_cost_usd")))).F
	}
	var parts []pyx.Num
	for _, k := range []string{"behavioral_estimate", "uncaptured_runtime", "contamination_exit", "handover_rerun",
		"resume_lean_verified", "keepwarm_estimated", "autocompact_window_estimated", "nudge_followed",
		"cold_guard_estimated"} {
		parts = append(parts, pyx.Fl(dbSvStoryFloatExc(pyx.PtQGet(dbSvStoryOrDict(DbSvStoryGet(full, k)), "cost_saved_usd", int64(0)))))
	}
	estimated := pyx.SumN(parts...).Float()
	estimated = float64(estimated + dbSvEstModFreshAdditive(DbSvStoryGet(full, "mod_fresh_estimated"), DbSvStoryGet(full, "handover_rerun")))
	hf := dbSvStoryOrDict(DbSvStoryGet(full, "hint_followed"))
	rs := dbSvStoryOrDict(DbSvStoryGet(full, "retrieval_serve"))
	avoided := rs
	if dbSvStoryIntExc(DbSvStoryGet(hf, "events")) > 0 {
		avoided = hf
	}
	structEst := dbSvStoryOrDict(DbSvStoryGet(dbSvStoryOrDict(DbSvStoryGet(full, "structural_detail")), "estimated"))
	overhead := dbSvStoryOrDict(DbSvStoryGet(dbSvStoryOrDict(DbSvStoryGet(full, "session_effect")), "overhead"))
	more := float64(dbSvStoryFloatExc(pyx.PtQGet(avoided, "cost_saved_usd", int64(0))) + dbSvStoryFloatExc(DbSvStoryGet(structEst, "cost_saved_usd")))
	more = float64(more - pyx.MaxN(pyx.Fl(0.0), pyx.Fl(dbSvStoryFloatExc(DbSvStoryGet(overhead, "expand_usd")))).F)
	estimated = float64(estimated + more)

	var allIn any
	if dbSvStoryCatch(func() { allIn = dbSvStoryAllIn(c, full, routing, source, statedRouting, days, d) }) {
		allIn = nil
	}
	excluded := dbSvStoryExcluded(full)
	if stated {
		excluded = quality.JsonObjSet(excluded, "routing", nil)
	}
	total := pyx.RoundN(pyx.Fl(float64(measured+estimated)), 2).F
	if a, ok := allIn.(pyx.JsonObj); ok {
		total = DbSvStoryGet(a, "total_usd").(float64)
	}
	out := pyx.JsonObj{
		{K: "install_date", V: d},
		{K: "days", V: days},
	}
	out = append(out, dbSvStoryInstallSpend(c, d)...)
	return append(out, pyx.JsonObj{
		{K: "excluded_usd", V: excluded},
		{K: "measured_usd", V: pyx.RoundN(pyx.Fl(measured), 2).F},
		{K: "estimated_usd", V: pyx.RoundN(pyx.Fl(estimated), 2).F},
		{K: "total_usd", V: total},
		{K: "all_in", V: allIn},
		{K: "repriced_to_session_mix", V: pyx.PtQTruthy(DbSvStoryGet(full, "repriced_to_session_mix"))},
	}...)
}

// dbSvStoryInstallSpendBasis is install_spend.BASIS.
const dbSvStoryInstallSpendBasis = "reference card"

// dbSvStoryInstallSpend mirrors install_spend.fields(facade, install_date): spend_usd and
// spend_basis for every session dated on or after install, priced on the current reference
// card (the "now" arm of the like-for-like pricing alone, parent and claim-disjoint
// sidechain rows). The weekly limit card divides the since-install saving by it. Any
// failure, no install date, or no usable value (volume, or price coverage under the usual
// minimum) gives no keys, so the card hides itself. Never panics.
func dbSvStoryInstallSpend(c *dbcore.DbCtx, d string) (out pyx.JsonObj) {
	if d == "" {
		return nil
	}
	why := pyx.AvWhy
	defer func() {
		if r := recover(); r != nil {
			out, pyx.AvWhy = nil, why // except Exception: {}
		}
	}()
	db, err := c.DB()
	if err != nil || db == nil {
		return nil
	}
	window := dbSvRoutePriceWindow(c, db, false, "AND date >= ?", d)
	if window == nil {
		return nil
	}
	valued := dbSvRouteUsableValue(c, window)
	if valued == nil {
		return nil
	}
	usd, _ := collect.ColGet(valued, "usd").(float64)
	if !(usd > 0) || math.IsInf(usd, 0) {
		return nil
	}
	return pyx.JsonObj{{K: "spend_usd", V: pyx.RoundN(pyx.Fl(usd), 2).F}, {K: "spend_basis", V: dbSvStoryInstallSpendBasis}}
}

// dbSvStoryAllIn is the all_in block of _savings_since_install.
func dbSvStoryAllIn(c *dbcore.DbCtx, full, routing pyx.JsonObj, source any, statedRouting float64, days int64, d string) pyx.JsonObj {
	counted := DbCountedSummary(c, days, true)
	components := DbSvStoryAction(full, counted)
	display := DbSvStoryGet(components, "display").(pyx.JsonObj)
	parts := dbcore.DbCopy(DbSvStoryGet(display, "components_usd")).(pyx.JsonObj)
	parts = quality.JsonObjSet(parts, "routing_estimated", pyx.RoundN(pyx.Fl(statedRouting), 2).F)
	var period any
	if statedRouting > 0 {
		period = dbSvStoryStrongestTry(c, routing, statedRouting, d)
	}
	var estimates []pyx.Num
	for _, kv := range DbSvStoryGet(display, "estimates_usd").(pyx.JsonObj) {
		estimates = append(estimates, pyx.Fl(kv.V.(float64)))
	}
	return pyx.JsonObj{
		{K: "total_usd", V: pyx.RoundN(pyx.Fl(float64(DbSvStoryGet(display, "total_usd").(float64)+statedRouting)), 2).F},
		{K: "components_usd", V: parts}, {K: "routing_majority_period", V: period},
		{K: "estimated_usd", V: pyx.RoundN(pyx.SumN(estimates...), 2).Value()},
		{K: "routing_usd", V: pyx.RoundN(pyx.Fl(dbSvStoryFloatExc(pyx.PtQGet(components, "routing_usd", int64(0)))), 2).F},
		{K: "routing_baseline_opus_share", V: DbSvStoryGet(routing, "baseline_opus_share")}, {K: "routing_baseline_source", V: source},
		{K: "routing_baseline_basis", V: DbSvStoryGet(routing, "baseline_source")},
		{K: "routing_baseline_provenance", V: DbSvStoryGet(routing, "baseline_provenance")},
		{K: "routing_measured_baseline_opus_share", V: DbSvStoryGet(routing, "measured_baseline_opus_share")},
		{K: "routing_measured_baseline_realized_cost_usd", V: DbSvStoryGet(routing, "measured_baseline_realized_cost_usd")},
		{K: "routing_pending", V: DbSvStoryGet(routing, "evidence") == "pending"},
		{K: "routing_net_usd", V: dbSvRouteWindowNetValue(routing)}, {K: "routing_comparison", V: dbSvRouteComparison(routing)},
		{K: "routing_pending_sessions", V: dbSvStoryIntExc(DbSvStoryGet(routing, "pending_sessions"))},
		{K: "routing_unsplit_tokens", V: dbSvStoryIntExc(DbSvStoryGet(routing, "unsplit_tokens"))},
		{K: "remeasuring", V: pyx.PtQTruthy(DbSvStoryGet(counted, "remeasuring"))},
		{K: "remeasuring_sessions", V: dbSvStoryIntExc(DbSvStoryGet(counted, "remeasuring_sessions"))},
	}
}

// dbSvStoryBaselineKind mirrors savings_story.routing_baseline_kind(routing, runtime): nil is None.
func dbSvStoryBaselineKind(routing pyx.JsonObj) any {
	if ev := DbSvStoryGet(routing, "evidence"); ev == "pending" || ev == "unavailable" {
		return nil
	}
	v := DbSvStoryGet(routing, "baseline_opus_share")
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_story_float_of_blob")
	}
	share := 0.0
	if pyx.PtQTruthy(v) {
		f, st := pyx.FloatAny(v)
		if st != pyx.FloatOK {
			return nil
		}
		share = f
	}
	if share <= 0 {
		return nil
	}
	source := DbSvStoryGet(routing, "baseline_source")
	if source == "pretool_baseline" || pyx.PtQTruthy(DbSvStoryGet(routing, "baseline_stated")) {
		return "stated"
	}
	if source == "snapshot" || source == "frozen_baseline" || source == "history" {
		return "measured_at_install"
	}
	return nil
}

// dbSvStoryExcluded mirrors savings_story.excluded_since_install(summary).
func dbSvStoryExcluded(full pyx.JsonObj) pyx.JsonObj {
	routingRow := dbSvStoryOrDict(DbSvStoryGet(full, "model_routing"))
	leanRow := dbSvStoryOrDict(DbSvStoryGet(full, "resume_lean_estimated"))
	estimate := dbSvStoryOrDict(DbSvStoryGet(full, "verbosity_steer"))
	var routing, lean, verbosity any
	if v := DbSvStoryGet(routingRow, "realized_cost_usd"); v != nil {
		if ev := DbSvStoryGet(routingRow, "evidence"); ev != "pending" && ev != "unavailable" {
			routing = dbSvStoryFloatStrict(v)
		}
	}
	if v := DbSvStoryGet(leanRow, "cost_saved_usd"); v != nil {
		lean = dbSvStoryFloatStrict(v)
	}
	byCat := dbSvStoryOrDict(DbSvStoryGet(full, "by_category"))
	hasVerbosity := false
	for _, kv := range byCat {
		if strings.HasPrefix(kv.K, "verbosity") {
			hasVerbosity = true
		}
	}
	if len(estimate) > 0 || hasVerbosity {
		verbosity = float64(dbSvStoryVerbosityLogged(full).Float() + dbSvStoryFloatExc(DbSvStoryGet(estimate, "cost_saved_usd")))
	}
	return pyx.JsonObj{{K: "routing", V: routing}, {K: "lean_resumes", V: lean}, {K: "verbosity", V: verbosity}}
}

// dbSvStoryFloatStrict is float(v) (None included) with TypeError / ValueError raised.
func dbSvStoryFloatStrict(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_story_float_of_blob")
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		dbSvStoryRaise("float")
	}
	return f
}

// ---- the merged view over the install window --------------------------------------------------

// dbSvStoryInstallFull is the part of _get_merged_savings(days) under since_install_summary
// (since = the install date) that since_install reads.
func dbSvStoryInstallFull(c *dbcore.DbCtx, days int64, since string, fresh bool) pyx.JsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	comp := DbSvCoreCompressionSummary(c, days, since)
	byCat, _ := pyx.PtQGet(sum.Out, "by_category", pyx.JsonObj{}).(pyx.JsonObj)
	byCat = dbcore.DbCopy(byCat).(pyx.JsonObj)
	totalCost := dbSvCoreFloatOr0(pyx.PtQGet(sum.Out, "total_cost_usd", nil))
	byFeature, _ := pyx.PtQGet(comp, "by_feature", pyx.JsonObj{}).(pyx.JsonObj)
	_, addCost, _ := dbSvCoreMergeV5(&byCat, byFeature)
	totalCost = float64(totalCost + addCost)

	var structural any
	if days == c.SavingsDays() {
		res, err := c.Result("savings-structural")
		if err != nil {
			pyx.PtQFail("db_sv_story_structural_unit_failed")
		}
		structural, _ = dbcore.DbGet(res, "savings.structural_detail")
	} else {
		structural = dbSvStructCompute(c, int(days))
	}
	sTok := dbcore.DbPricingPyInt(dbSvCoreDictGet(structural, "tokens_saved", nil))
	sCost := dbSvCoreFloatOr0(dbSvCoreDictGet(structural, "cost_saved_usd", nil))
	baseline := dbSvCoreDictGet(structural, "baseline_source", nil)
	if sTok > 0 || pyx.PtQTruthy(baseline) {
		byCat = quality.JsonObjSet(byCat, "structural_savings", pyx.JsonObj{
			{K: "events", V: dbcore.DbPricingPyInt(dbSvCoreDictGet(structural, "events", nil))},
			{K: "tokens_saved", V: sTok}, {K: "cost_saved_usd", V: sCost},
		})
		totalCost = float64(totalCost + sCost)
	}
	verified := dbSvCoreVerifiedLean(c, days, since)

	est := DbSvEstMerged(c, days, since)
	if fresh {
		handover, _ := pyx.JsonObjGet(est, "handover_rerun")
		modFresh, _ := pyx.JsonObjGet(est, "mod_fresh_estimated")
		h, _ := handover.(pyx.JsonObj)
		est = quality.JsonObjSet(est, "cold_guard_estimated", dbSvEstColdGuard(c, days, since, h, modFresh))
	}
	routing := dbSvRouteRecipe(c, days, since)
	routing = append(routing, pyx.JsonKV{K: "baseline_provenance", V: dbSvRouteProvenance(c, routing)})

	full := pyx.JsonObj{
		{K: "resume_lean_verified", V: verified},
		{K: "total_cost_usd", V: pyx.RoundN(pyx.Fl(totalCost), 4).F},
		{K: "by_category", V: byCat},
		{K: "period_days", V: days},
		{K: "repriced_to_session_mix", V: pyx.PtQTruthy(pyx.PtQGet(sum.Out, "repriced_to_session_mix", nil))},
		{K: "structural_detail", V: structural},
		{K: "model_routing", V: routing},
	}
	return append(full, est...)
}

// ---- routing_period.strongest -----------------------------------------------------------------

var dbSvStoryFamilies = []string{"opus", "sonnet", "sonnet_legacy", "haiku"}

// dbSvStoryStrongestTry is the routing_period call of the all_in block under its
// `except Exception: pass` (None).
func dbSvStoryStrongestTry(c *dbcore.DbCtx, routing pyx.JsonObj, expected float64, d string) (out any) {
	if dbSvStoryCatch(func() {
		db, err := c.DB()
		if err != nil {
			dbSvStoryRaise("sqlite")
		}
		share := dbSvStoryFloatExc(DbSvStoryGet(routing, "baseline_opus_share"))
		other := pyx.RoundN(pyx.Fl(float64(1.0-share)), 4).F
		out = dbSvStoryStrongest(c, db, expected, d, share, other)
	}) {
		return nil
	}
	return out
}

// dbSvStoryStrongest mirrors routing_period.strongest(conn, facade, expected, start_date,
// shares={"opus": opus, "sonnet": sonnet}); nil is None.
func dbSvStoryStrongest(c *dbcore.DbCtx, db *platform.SqlDB, expected float64, start string, opus, sonnet float64) any {
	type share struct {
		fam string
		w   float64
	}
	var shares []share
	for _, s := range []share{{"opus", opus}, {"sonnet", sonnet}} {
		if s.w != 0 {
			shares = append(shares, s)
		}
	}
	weights := make([]pyx.Num, len(shares))
	for i, s := range shares {
		weights[i] = pyx.Fl(s.w)
	}
	if expected <= 0 || len(shares) == 0 || math.Abs(float64(pyx.SumN(weights...).Float()-1.0)) > 0.01 {
		return nil
	}
	rates := map[string]map[string]float64{}
	for _, fam := range dbSvStoryFamilies {
		r := dbcore.DbPricingClassRates(c, dbcore.DbPricingRoutingReferenceModel(c, fam))
		if r == nil {
			return nil
		}
		rates[fam] = r
	}
	rows, err := db.Query("SELECT daily_usage_json FROM session_log")
	if err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		dbSvStoryRaise("sqlite")
	}
	months := map[string]float64{}
	var order []string
	for _, r := range rows {
		var daily any = pyx.JsonObj{}
		switch x := r[0].(type) {
		case nil:
		case string:
			if x != "" {
				v, err := pyx.JsonLoads(x)
				if errors.Is(err, pyx.ErrPyJSONUnsure) {
					pyx.PtQFail("db_sv_story_period_json")
				}
				if err != nil {
					continue
				}
				daily = v
			}
		case []byte:
			if len(x) > 0 {
				pyx.PtQFail("db_sv_story_period_json_bytes") // json.loads decodes bytes
			}
		default:
			if dbcore.DbPricingSQLTruthy(x) {
				continue // json.loads(<number>): TypeError
			}
		}
		days, isDict := daily.(pyx.JsonObj)
		if !isDict {
			continue
		}
		for _, dkv := range days {
			models, isModels := dkv.V.(pyx.JsonObj)
			if pyx.RuneLen(dkv.K) != 10 || (start != "" && dkv.K < start) || !isModels {
				continue
			}
			for _, mkv := range models {
				family, _ := prices.ColNormalizeModelName(mkv.K)
				parts, isParts := mkv.V.(pyx.JsonObj)
				if !dbcore.DbInList(dbSvStoryFamilies, family) || !isParts || dbcore.DbPricingClassRates(c, mkv.K) == nil {
					continue
				}
				tokens := pyx.JsonObj{}
				dbcore.DbPricingAddRoutingBuckets(&tokens, parts)
				var terms []pyx.Num
				for _, k := range dbSvRouteRoutingClasses {
					var mix []pyx.Num
					for _, s := range shares {
						mix = append(mix, pyx.Fl(float64(s.w*rates[s.fam][k])))
					}
					delta := pyx.SubN(pyx.SumN(mix...), pyx.Fl(rates[family][k]))
					n, _ := pyx.PtQGet(tokens, k, int64(0)).(int64)
					terms = append(terms, pyx.MulN(pyx.I(n), delta))
				}
				month := pyx.RuneHead(dkv.K, 7)
				if _, seen := months[month]; !seen {
					order = append(order, month)
				}
				months[month] = float64(months[month] + pyx.SumN(terms...).Float()/1e6)
			}
		}
	}
	vals := make([]pyx.Num, len(order))
	for i, m := range order {
		vals[i] = pyx.Fl(months[m])
	}
	total := pyx.SumN(vals...).Float()
	if total <= 0 || math.Abs(float64(total-expected)) > pyx.MaxN(pyx.Fl(float64(0.02*expected)), pyx.Fl(1.0)).Float() {
		return nil
	}
	keys := append([]string(nil), order...)
	sort.Strings(keys)
	type choice struct {
		amount     float64
		start, end string
	}
	var best *choice
	for i := 0; i+3 < len(keys); i++ {
		span := keys[i : i+4]
		serial := make([]int64, 4)
		for n, x := range span {
			serial[n] = dbSvStoryMonthSerial(x)
		}
		ok := true
		for n := range serial {
			if serial[n] != serial[0]+int64(n) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		sumSpan := pyx.SumN(pyx.Fl(months[span[0]]), pyx.Fl(months[span[1]]), pyx.Fl(months[span[2]]), pyx.Fl(months[span[3]])).Float()
		ch := choice{sumSpan, span[0], span[3]}
		if math.IsNaN(sumSpan) {
			pyx.PtQFail("db_sv_story_period_nan")
		}
		// max(choices): the largest amount, then the later start / end.
		if best == nil || ch.amount > best.amount || (ch.amount == best.amount &&
			(ch.start > best.start || (ch.start == best.start && ch.end > best.end))) {
			best = &ch
		}
	}
	if best == nil {
		return nil
	}
	if best.amount > float64(total*.5) {
		return pyx.JsonObj{{K: "start", V: best.start}, {K: "end", V: best.end}}
	}
	return nil
}

// dbSvStoryMonthSerial is int(x[:4]) * 12 + int(x[5:]) of a month key (a key that is no
// plain "YYYY-MM" hands off: int() accepts signs, spaces and other digits).
func dbSvStoryMonthSerial(x string) int64 {
	if len(x) != 7 || x[4] != '-' {
		pyx.PtQFail("db_sv_story_period_month")
	}
	y, err1 := strconv.Atoi(x[:4])
	m, err2 := strconv.Atoi(x[5:])
	if err1 != nil || err2 != nil || !pyx.PtQASCII(x) || strings.ContainsAny(x[:4]+x[5:], "+-") {
		pyx.PtQFail("db_sv_story_period_month")
	}
	return int64(y)*12 + int64(m)
}
