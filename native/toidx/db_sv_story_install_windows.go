//go:build windows

package main

// db_sv_story_install_windows.go: savings.since_install (unit "savings-closes", see
// db_sv_story_close_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings._savings_since_install / _install_date                       dbSvStorySinceInstall
//	savings_story.since_install_summary (skip_comparison: no before_after;
//	  install_anchor: the merged view's since), excluded_since_install,
//	  routing_baseline_kind                                              below
//	savings._merged_savings_uncached for the keys since_install reads    dbSvStoryInstallFull
//	routing_period.strongest                                             dbSvStoryStrongest
//
// The merged view over the install window reuses the other units' entry points
// (dbSvCoreSavingsSummary / dbSvCoreCompressionSummary / dbSvCoreMergeV5 /
// dbSvCoreVerifiedLean, dbSvEstMerged, dbSvRouteRecipe + dbSvRouteProvenance) and the
// structural card (savings-structural's for a 30-day window, else computed for the
// window's length). session_effect.summary(days) is
// dbEffectSummary. The merged view's other parts (output_waste, cache_drop, stale reads,
// progressive disclosure, labels) are not read by since_install and are not computed.
//
// _savings_since_install catches every exception (None); the all_in block catches its
// own (all_in None). A raise these lines reproduce follows that path; a hand-off of the
// reused code (ptQFail) stays a hand-off.

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
)

// dbSvStoryExc is a Python exception on its way to one of since_install's except clauses.
type dbSvStoryExc struct{ what string }

func dbSvStoryRaise(what string) { panic(dbSvStoryExc{what}) }

// dbSvStoryCatch runs fn; caught=true when it raised a dbSvStoryExc.
func dbSvStoryCatch(fn func()) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbSvStoryExc); ok {
				caught = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// dbSvStoryOrDict is `v or {}` for a value .get is called on (AttributeError raised).
func dbSvStoryOrDict(v any) jsonObj {
	if _, isBlob := v.([]byte); isBlob {
		dbSvStoryRaise("attribute")
	}
	if !ptQTruthy(v) {
		return jsonObj{}
	}
	d, ok := v.(jsonObj)
	if !ok {
		dbSvStoryRaise("attribute")
	}
	return d
}

// dbSvStoryFloatExc is float(v or 0) with TypeError / ValueError raised.
func dbSvStoryFloatExc(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_story_float_of_blob")
	}
	if !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		dbSvStoryRaise("float")
	}
	return f
}

// dbSvStoryIntExc is int(v or 0) with TypeError / ValueError raised.
func dbSvStoryIntExc(v any) int64 {
	n, ok := dbPricingIntOrSkip(v)
	if !ok {
		dbSvStoryRaise("int")
	}
	return n
}

// dbSvStoryInstallDays is (datetime.now() - datetime.fromisoformat(d)).days + 1, clamped to
// [1, 3650].
func dbSvStoryInstallDays(c *dbCtx, d string) int64 {
	day, ok := colBfDay(d)
	if !ok || dbSvRouteISO(day) != d {
		ptQFail("db_sv_story_install_date") // install_evidence returns a canonical date
	}
	days := dbSvRouteDaysBetween(day, dbSmallNaive(c)) + 1
	return max(1, min(days, 3650))
}

// dbSvStorySinceInstall mirrors savings._savings_since_install(); nil is None. fresh: the
// cold-guard estimate is taken again (the markers were resolved since the merged view ran).
func dbSvStorySinceInstall(c *dbCtx, fresh bool) (out any) {
	d, _ := dbSvRouteInstallEvidence(c)
	if d == "" {
		return nil
	}
	if dbSvStoryCatch(func() { out = dbSvStorySinceInstallTry(c, d, fresh) }) {
		return nil
	}
	return out
}

func dbSvStorySinceInstallTry(c *dbCtx, d string, fresh bool) jsonObj {
	days := dbSvStoryInstallDays(c, d)
	full := dbSvStoryInstallFull(c, days, d, fresh)
	// The merged view also scans the window's cache rebuilds: since_install does
	// not read the figure, but the scan leaves the window in cache_health.json.
	dbSvCoreCacheDropSavings(c, days)
	var effect any = jsonObj{}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(dbEffectRaise); !ok {
					panic(r)
				}
				effect = jsonObj{} // except Exception: {}
			}
		}()
		effect = dbEffectSummary(c, int(days))
	}()
	full = jsonObjSet(full, "session_effect", effect)

	measured := float64(dbSvStoryFloatExc(ptQGet(full, "total_cost_usd", int64(0))) - dbSvStoryVerbosityLogged(full).float())
	routing := dbSvStoryOrDict(dbSvStoryGet(full, "model_routing"))
	source := dbSvStoryBaselineKind(routing)
	stated := source != nil
	statedRouting := 0.0
	if stated {
		statedRouting = pyMaxN(pyFl(0.0), pyFl(dbSvStoryFloatExc(dbSvStoryGet(routing, "realized_cost_usd")))).f
	}
	var parts []pyNum
	for _, k := range []string{"behavioral_estimate", "uncaptured_runtime", "contamination_exit", "handover_rerun",
		"resume_lean_verified", "keepwarm_estimated", "autocompact_window_estimated", "nudge_followed",
		"cold_guard_estimated"} {
		parts = append(parts, pyFl(dbSvStoryFloatExc(ptQGet(dbSvStoryOrDict(dbSvStoryGet(full, k)), "cost_saved_usd", int64(0)))))
	}
	estimated := pySumN(parts...).float()
	estimated = float64(estimated + dbSvEstModFreshAdditive(dbSvStoryGet(full, "mod_fresh_estimated"), dbSvStoryGet(full, "handover_rerun")))
	hf := dbSvStoryOrDict(dbSvStoryGet(full, "hint_followed"))
	rs := dbSvStoryOrDict(dbSvStoryGet(full, "retrieval_serve"))
	avoided := rs
	if dbSvStoryIntExc(dbSvStoryGet(hf, "events")) > 0 {
		avoided = hf
	}
	structEst := dbSvStoryOrDict(dbSvStoryGet(dbSvStoryOrDict(dbSvStoryGet(full, "structural_detail")), "estimated"))
	overhead := dbSvStoryOrDict(dbSvStoryGet(dbSvStoryOrDict(dbSvStoryGet(full, "session_effect")), "overhead"))
	more := float64(dbSvStoryFloatExc(ptQGet(avoided, "cost_saved_usd", int64(0))) + dbSvStoryFloatExc(dbSvStoryGet(structEst, "cost_saved_usd")))
	more = float64(more - pyMaxN(pyFl(0.0), pyFl(dbSvStoryFloatExc(dbSvStoryGet(overhead, "expand_usd")))).f)
	estimated = float64(estimated + more)

	var allIn any
	if dbSvStoryCatch(func() { allIn = dbSvStoryAllIn(c, full, routing, source, statedRouting, days, d) }) {
		allIn = nil
	}
	excluded := dbSvStoryExcluded(full)
	if stated {
		excluded = jsonObjSet(excluded, "routing", nil)
	}
	total := pyRoundN(pyFl(float64(measured+estimated)), 2).f
	if a, ok := allIn.(jsonObj); ok {
		total = dbSvStoryGet(a, "total_usd").(float64)
	}
	out := jsonObj{
		{"install_date", d},
		{"days", days},
	}
	out = append(out, dbSvStoryInstallSpend(c, d)...)
	return append(out, jsonObj{
		{"excluded_usd", excluded},
		{"measured_usd", pyRoundN(pyFl(measured), 2).f},
		{"estimated_usd", pyRoundN(pyFl(estimated), 2).f},
		{"total_usd", total},
		{"all_in", allIn},
		{"repriced_to_session_mix", ptQTruthy(dbSvStoryGet(full, "repriced_to_session_mix"))},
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
func dbSvStoryInstallSpend(c *dbCtx, d string) (out jsonObj) {
	if d == "" {
		return nil
	}
	why := avWhy
	defer func() {
		if r := recover(); r != nil {
			out, avWhy = nil, why // except Exception: {}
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
	usd, _ := colGet(valued, "usd").(float64)
	if !(usd > 0) || math.IsInf(usd, 0) {
		return nil
	}
	return jsonObj{{"spend_usd", pyRoundN(pyFl(usd), 2).f}, {"spend_basis", dbSvStoryInstallSpendBasis}}
}

// dbSvStoryAllIn is the all_in block of _savings_since_install.
func dbSvStoryAllIn(c *dbCtx, full, routing jsonObj, source any, statedRouting float64, days int64, d string) jsonObj {
	counted := dbCountedSummary(c, days, true)
	components := dbSvStoryAction(full, counted)
	display := dbSvStoryGet(components, "display").(jsonObj)
	parts := dbCopy(dbSvStoryGet(display, "components_usd")).(jsonObj)
	parts = jsonObjSet(parts, "routing_estimated", pyRoundN(pyFl(statedRouting), 2).f)
	var period any
	if statedRouting > 0 {
		period = dbSvStoryStrongestTry(c, routing, statedRouting, d)
	}
	var estimates []pyNum
	for _, kv := range dbSvStoryGet(display, "estimates_usd").(jsonObj) {
		estimates = append(estimates, pyFl(kv.v.(float64)))
	}
	return jsonObj{
		{"total_usd", pyRoundN(pyFl(float64(dbSvStoryGet(display, "total_usd").(float64)+statedRouting)), 2).f},
		{"components_usd", parts}, {"routing_majority_period", period},
		{"estimated_usd", pyRoundN(pySumN(estimates...), 2).value()},
		{"routing_usd", pyRoundN(pyFl(dbSvStoryFloatExc(ptQGet(components, "routing_usd", int64(0)))), 2).f},
		{"routing_baseline_opus_share", dbSvStoryGet(routing, "baseline_opus_share")}, {"routing_baseline_source", source},
		{"routing_baseline_basis", dbSvStoryGet(routing, "baseline_source")},
		{"routing_baseline_provenance", dbSvStoryGet(routing, "baseline_provenance")},
		{"routing_measured_baseline_opus_share", dbSvStoryGet(routing, "measured_baseline_opus_share")},
		{"routing_measured_baseline_realized_cost_usd", dbSvStoryGet(routing, "measured_baseline_realized_cost_usd")},
		{"routing_pending", dbSvStoryGet(routing, "evidence") == "pending"},
		{"routing_net_usd", dbSvRouteWindowNetValue(routing)}, {"routing_comparison", dbSvRouteComparison(routing)},
		{"routing_pending_sessions", dbSvStoryIntExc(dbSvStoryGet(routing, "pending_sessions"))},
		{"routing_unsplit_tokens", dbSvStoryIntExc(dbSvStoryGet(routing, "unsplit_tokens"))},
		{"remeasuring", ptQTruthy(dbSvStoryGet(counted, "remeasuring"))},
		{"remeasuring_sessions", dbSvStoryIntExc(dbSvStoryGet(counted, "remeasuring_sessions"))},
	}
}

// dbSvStoryBaselineKind mirrors savings_story.routing_baseline_kind(routing, runtime): nil is None.
func dbSvStoryBaselineKind(routing jsonObj) any {
	if ev := dbSvStoryGet(routing, "evidence"); ev == "pending" || ev == "unavailable" {
		return nil
	}
	v := dbSvStoryGet(routing, "baseline_opus_share")
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_story_float_of_blob")
	}
	share := 0.0
	if ptQTruthy(v) {
		f, st := pyFloatAny(v)
		if st != pyFloatOK {
			return nil
		}
		share = f
	}
	if share <= 0 {
		return nil
	}
	source := dbSvStoryGet(routing, "baseline_source")
	if source == "pretool_baseline" || ptQTruthy(dbSvStoryGet(routing, "baseline_stated")) {
		return "stated"
	}
	if source == "snapshot" || source == "frozen_baseline" || source == "history" {
		return "measured_at_install"
	}
	return nil
}

// dbSvStoryExcluded mirrors savings_story.excluded_since_install(summary).
func dbSvStoryExcluded(full jsonObj) jsonObj {
	routingRow := dbSvStoryOrDict(dbSvStoryGet(full, "model_routing"))
	leanRow := dbSvStoryOrDict(dbSvStoryGet(full, "resume_lean_estimated"))
	estimate := dbSvStoryOrDict(dbSvStoryGet(full, "verbosity_steer"))
	var routing, lean, verbosity any
	if v := dbSvStoryGet(routingRow, "realized_cost_usd"); v != nil {
		if ev := dbSvStoryGet(routingRow, "evidence"); ev != "pending" && ev != "unavailable" {
			routing = dbSvStoryFloatStrict(v)
		}
	}
	if v := dbSvStoryGet(leanRow, "cost_saved_usd"); v != nil {
		lean = dbSvStoryFloatStrict(v)
	}
	byCat := dbSvStoryOrDict(dbSvStoryGet(full, "by_category"))
	hasVerbosity := false
	for _, kv := range byCat {
		if strings.HasPrefix(kv.k, "verbosity") {
			hasVerbosity = true
		}
	}
	if len(estimate) > 0 || hasVerbosity {
		verbosity = float64(dbSvStoryVerbosityLogged(full).float() + dbSvStoryFloatExc(dbSvStoryGet(estimate, "cost_saved_usd")))
	}
	return jsonObj{{"routing", routing}, {"lean_resumes", lean}, {"verbosity", verbosity}}
}

// dbSvStoryFloatStrict is float(v) (None included) with TypeError / ValueError raised.
func dbSvStoryFloatStrict(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_story_float_of_blob")
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		dbSvStoryRaise("float")
	}
	return f
}

// ---- the merged view over the install window --------------------------------------------------

// dbSvStoryInstallFull is the part of _get_merged_savings(days) under since_install_summary
// (since = the install date) that since_install reads.
func dbSvStoryInstallFull(c *dbCtx, days int64, since string, fresh bool) jsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	comp := dbSvCoreCompressionSummary(c, days, since)
	byCat, _ := ptQGet(sum.Out, "by_category", jsonObj{}).(jsonObj)
	byCat = dbCopy(byCat).(jsonObj)
	totalCost := dbSvCoreFloatOr0(ptQGet(sum.Out, "total_cost_usd", nil))
	byFeature, _ := ptQGet(comp, "by_feature", jsonObj{}).(jsonObj)
	_, addCost, _ := dbSvCoreMergeV5(&byCat, byFeature)
	totalCost = float64(totalCost + addCost)

	var structural any
	if days == c.savDays() {
		res, err := c.Result("savings-structural")
		if err != nil {
			ptQFail("db_sv_story_structural_unit_failed")
		}
		structural, _ = dbGet(res, "savings.structural_detail")
	} else {
		structural = dbSvStructCompute(c, int(days))
	}
	sTok := dbPricingPyInt(dbSvCoreDictGet(structural, "tokens_saved", nil))
	sCost := dbSvCoreFloatOr0(dbSvCoreDictGet(structural, "cost_saved_usd", nil))
	baseline := dbSvCoreDictGet(structural, "baseline_source", nil)
	if sTok > 0 || ptQTruthy(baseline) {
		byCat = jsonObjSet(byCat, "structural_savings", jsonObj{
			{"events", dbPricingPyInt(dbSvCoreDictGet(structural, "events", nil))},
			{"tokens_saved", sTok}, {"cost_saved_usd", sCost},
		})
		totalCost = float64(totalCost + sCost)
	}
	verified := dbSvCoreVerifiedLean(c, days, since)

	est := dbSvEstMerged(c, days, since)
	if fresh {
		handover, _ := jsonObjGet(est, "handover_rerun")
		modFresh, _ := jsonObjGet(est, "mod_fresh_estimated")
		h, _ := handover.(jsonObj)
		est = jsonObjSet(est, "cold_guard_estimated", dbSvEstColdGuard(c, days, since, h, modFresh))
	}
	routing := dbSvRouteRecipe(c, days, since)
	routing = append(routing, jsonKV{"baseline_provenance", dbSvRouteProvenance(c, routing)})

	full := jsonObj{
		{"resume_lean_verified", verified},
		{"total_cost_usd", pyRoundN(pyFl(totalCost), 4).f},
		{"by_category", byCat},
		{"period_days", days},
		{"repriced_to_session_mix", ptQTruthy(ptQGet(sum.Out, "repriced_to_session_mix", nil))},
		{"structural_detail", structural},
		{"model_routing", routing},
	}
	return append(full, est...)
}

// ---- routing_period.strongest -----------------------------------------------------------------

var dbSvStoryFamilies = []string{"opus", "sonnet", "sonnet_legacy", "haiku"}

// dbSvStoryStrongestTry is the routing_period call of the all_in block under its
// `except Exception: pass` (None).
func dbSvStoryStrongestTry(c *dbCtx, routing jsonObj, expected float64, d string) (out any) {
	if dbSvStoryCatch(func() {
		db, err := c.DB()
		if err != nil {
			dbSvStoryRaise("sqlite")
		}
		share := dbSvStoryFloatExc(dbSvStoryGet(routing, "baseline_opus_share"))
		other := pyRoundN(pyFl(float64(1.0-share)), 4).f
		out = dbSvStoryStrongest(c, db, expected, d, share, other)
	}) {
		return nil
	}
	return out
}

// dbSvStoryStrongest mirrors routing_period.strongest(conn, facade, expected, start_date,
// shares={"opus": opus, "sonnet": sonnet}); nil is None.
func dbSvStoryStrongest(c *dbCtx, db *sqlDB, expected float64, start string, opus, sonnet float64) any {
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
	weights := make([]pyNum, len(shares))
	for i, s := range shares {
		weights[i] = pyFl(s.w)
	}
	if expected <= 0 || len(shares) == 0 || math.Abs(float64(pySumN(weights...).float()-1.0)) > 0.01 {
		return nil
	}
	rates := map[string]map[string]float64{}
	for _, fam := range dbSvStoryFamilies {
		r := dbPricingClassRates(c, dbPricingRoutingReferenceModel(c, fam))
		if r == nil {
			return nil
		}
		rates[fam] = r
	}
	rows, err := db.query("SELECT daily_usage_json FROM session_log")
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		dbSvStoryRaise("sqlite")
	}
	months := map[string]float64{}
	var order []string
	for _, r := range rows {
		var daily any = jsonObj{}
		switch x := r[0].(type) {
		case nil:
		case string:
			if x != "" {
				v, err := jsonLoads(x)
				if errors.Is(err, errPyJSONUnsure) {
					ptQFail("db_sv_story_period_json")
				}
				if err != nil {
					continue
				}
				daily = v
			}
		case []byte:
			if len(x) > 0 {
				ptQFail("db_sv_story_period_json_bytes") // json.loads decodes bytes
			}
		default:
			if dbPricingSQLTruthy(x) {
				continue // json.loads(<number>): TypeError
			}
		}
		days, isDict := daily.(jsonObj)
		if !isDict {
			continue
		}
		for _, dkv := range days {
			models, isModels := dkv.v.(jsonObj)
			if runeLen(dkv.k) != 10 || (start != "" && dkv.k < start) || !isModels {
				continue
			}
			for _, mkv := range models {
				family, _ := colNormalizeModelName(mkv.k)
				parts, isParts := mkv.v.(jsonObj)
				if !dbInList(dbSvStoryFamilies, family) || !isParts || dbPricingClassRates(c, mkv.k) == nil {
					continue
				}
				tokens := jsonObj{}
				dbPricingAddRoutingBuckets(&tokens, parts)
				var terms []pyNum
				for _, k := range dbSvRouteRoutingClasses {
					var mix []pyNum
					for _, s := range shares {
						mix = append(mix, pyFl(float64(s.w*rates[s.fam][k])))
					}
					delta := pySubN(pySumN(mix...), pyFl(rates[family][k]))
					n, _ := ptQGet(tokens, k, int64(0)).(int64)
					terms = append(terms, pyMulN(pyI(n), delta))
				}
				month := runeHead(dkv.k, 7)
				if _, seen := months[month]; !seen {
					order = append(order, month)
				}
				months[month] = float64(months[month] + pySumN(terms...).float()/1e6)
			}
		}
	}
	vals := make([]pyNum, len(order))
	for i, m := range order {
		vals[i] = pyFl(months[m])
	}
	total := pySumN(vals...).float()
	if total <= 0 || math.Abs(float64(total-expected)) > pyMaxN(pyFl(float64(0.02*expected)), pyFl(1.0)).float() {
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
		sumSpan := pySumN(pyFl(months[span[0]]), pyFl(months[span[1]]), pyFl(months[span[2]]), pyFl(months[span[3]])).float()
		ch := choice{sumSpan, span[0], span[3]}
		if math.IsNaN(sumSpan) {
			ptQFail("db_sv_story_period_nan")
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
		return jsonObj{{"start", best.start}, {"end", best.end}}
	}
	return nil
}

// dbSvStoryMonthSerial is int(x[:4]) * 12 + int(x[5:]) of a month key (a key that is no
// plain "YYYY-MM" hands off: int() accepts signs, spaces and other digits).
func dbSvStoryMonthSerial(x string) int64 {
	if len(x) != 7 || x[4] != '-' {
		ptQFail("db_sv_story_period_month")
	}
	y, err1 := strconv.Atoi(x[:4])
	m, err2 := strconv.Atoi(x[5:])
	if err1 != nil || err2 != nil || !ptQASCII(x) || strings.ContainsAny(x[:4]+x[5:], "+-") {
		ptQFail("db_sv_story_period_month")
	}
	return int64(y)*12 + int64(m)
}
