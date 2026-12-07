//go:build windows

package main

// db_sv_core_windows.go: the merged savings view of the savings payload (unit "savings-core"):
// the totals, by_category, labels, pricing and reprice disclosure, feature_net and round
// trips, compression coverage, the logged one-shot disclosure (with the counted ledger's
// billed classes applied, as _dashboard_savings_data does), resume_lean_verified,
// output_waste, cache_drop, stale_reads_reclaimable and progressive_disclosure, as
// savings._dashboard_savings_data(days=30) builds them through _get_merged_savings.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._get_merged_savings / _merged_savings_uncached   dbSvCoreMerged
//	_measure/savings._get_savings_summary / _savings_summary_uncached dbSvCoreSavingsSummary
//	_measure/savings._net_realized_savings                            dbSvCoreNetRealized
//	_measure/limit_units.net_positive_debit / net_delta_reread_compression /
//	  apply_round_trip_and_feature_net (conn=None, counted=None)      db_sv_core_summary_windows.go
//	_measure/trends._get_compression_summary and its _compression_* helpers,
//	  _measure/savings._merge_v5_compression / _logged_oneshot_pricing db_sv_core_compress_windows.go
//	_measure/savings._estimate_output_waste / _sum_tool_calls / _estimate_cache_drop_savings /
//	  _estimate_stale_reads_reclaimable / _window_input_rate_per_mtok /
//	  _estimate_compression_cost_per_mtok / _progressive_disclosure_summary,
//	  _measure/savings_story.full_bash_fetch_totals, large_transcripts.count,
//	  lean_resume_carry.verified_summary                               db_sv_core_extra_windows.go,
//	                                                                     db_gap_lean_windows.go
//	_measure/savings._apply_counted_oneshot_pricing                    dbCountedApplyOneshotPricing
//	measure._SAVINGS_CATEGORY_LABELS / _V5_COMPRESSION_CATEGORIES /
//	  _COUNTED_SE_EVENT_TYPES / _COUNTED_CE_EXCLUDED_FEATURES / _AVOIDABLE_WRITE_*   below
//
// Entry points for the later savings units (estimators, routing, story, runway); each is
// memoized per build and returns a private copy:
//
//	dbSvCoreMerged(c, days, since)             _get_merged_savings(days, since) restricted to this
//	                                           unit's keys (oneshot_pricing before the counted
//	                                           classes are applied), in Python's key order
//	dbSvCoreSavingsSummary(c, days, since)     _get_savings_summary without its estimator keys,
//	                                           plus the popped entries, the cutoff and whether the
//	                                           except branch (zero summary) was taken
//	dbSvCoreCompressionSummary(c, days, since) trends._get_compression_summary(days, since)
//	dbSvCoreNetRealized, dbSvCoreMergeV5, dbSvCoreWindowInputRate,
//	dbSvCoreCompressionCostPerMtok, dbSvCoreLabel, dbSvCoreApplyRoundTrip  the shared helpers
//
// `since` is the effective since (savings_story.install_anchor() is None in the dashboard
// build); "" is None.
//
// Hand-offs (ptQFail) beyond odd value types: a pending nudge follow-through
// (nudge_followthrough.resolve would book rows first), a window other than the structural
// unit's 30 days, and a failed savings-structural or savings-counted unit.
//
// Python's merged view also calls the estimators of other units (routing, before/after,
// behavioural, ...); a raise there makes _dashboard_savings_data fall back to the bare
// savings summary. That fallback is theirs to hand off: this unit assumes the merged view
// succeeds, as savings-structural does.

import (
	"strconv"
	"time"
)

// dbSvCoreMergedKeys are the keys of _merged_savings_uncached this unit owns, in its order.
var dbSvCoreMergedKeys = []string{
	"resume_lean_verified", "feature_net", "round_trip_unknown", "expand_round_trip_tokens",
	"expand_round_trip_usd", "total_tokens", "total_cost_usd", "total_events",
	"compression_unpriced_tokens", "oneshot_pricing", "compression_unpriced_credit_tokens",
	"compression_unpriced_debit_tokens", "by_category", "category_labels", "daily_avg_usd",
	"period_days", "pricing_detail", "repriced_to_session_mix", "reprice_detail", "output_waste",
	"cache_drop", "stale_reads_reclaimable", "progressive_disclosure",
}

func init() {
	keys := make([]string, len(dbSvCoreMergedKeys))
	for i, k := range dbSvCoreMergedKeys {
		keys[i] = "savings." + k
	}
	dbRegister(dbUnit{
		ID:    "savings-core",
		Keys:  keys,
		Deps:  []string{"savings-structural", "savings-counted"},
		Build: dbSvCoreBuild,
	})
}

// dbSvCoreDays is the days _dashboard_savings_data passes down in the dashboard build.
const dbSvCoreDays = 30

func dbSvCoreBuild(c *dbCtx) (out pyObj, err error) {
	defer dbSvCoreGuard()
	// _get_merged_savings runs (and opens trends.db through _init_trends_db) before the
	// counted summaries.
	dbCountedInitDB(c)
	merged := dbSvCoreMerged(c, dbSvCoreDays, "")
	res, err := c.Result("savings-counted")
	if err != nil {
		return nil, err
	}
	period, _ := dbGet(res, "savings.counted_period")
	periodObj, _ := period.(pyObj)
	op, _ := pyObjGet(merged, "oneshot_pricing")
	applied := dbCountedApplyOneshotPricing(pyObj{{"oneshot_pricing", op}}, periodObj)
	op, _ = pyObjGet(applied, "oneshot_pricing")
	merged = pyObjSet(merged, "oneshot_pricing", op)
	for _, kv := range merged {
		out = append(out, pyKV{"savings." + kv.k, kv.v})
	}
	return out, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

// dbSvCoreRaise is a Python exception (sqlite3.Error and the like) on its way to an except clause.
type dbSvCoreRaise struct{ what string }

func dbSvCoreThrow(what string) { panic(dbSvCoreRaise{what}) }

// dbSvCoreTry runs fn; raised=true when a sqlite3 error (dbSvCoreRaise or the collect
// helpers' colDBError) escaped it.
func dbSvCoreTry(fn func()) (raised bool) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case dbSvCoreRaise, colDBError:
			raised = true
		default:
			panic(r)
		}
	}()
	fn()
	return false
}

// dbSvCoreGuard turns a hand-off of the reused collect / pricing code into ptQFail.
func dbSvCoreGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_sv_core_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_sv_core_db_error")
	case fallbackErr:
		ptQFail("db_sv_core_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_sv_core_uncaught_" + r.what) // never escapes a dbSvCoreTry; kept as a guard
	default:
		panic(r)
	}
}

// ---- shared helpers ------------------------------------------------------------------------

// dbSvCoreNaiveCutoff is datetime.now() - timedelta(days=days) (naive local).
func dbSvCoreNaiveCutoff(c *dbCtx, days int64) time.Time {
	if days > 2_000_000 || days < -2_000_000 {
		ptQFail("db_sv_core_window_overflow") // datetime range: OverflowError
	}
	return dbSmallNaive(c).AddDate(0, 0, -int(days))
}

// dbSvCoreCutoffISO is (datetime.now() - timedelta(days=days)).isoformat().
func dbSvCoreCutoffISO(c *dbCtx, days int64) string {
	return dbSmallISO(dbSvCoreNaiveCutoff(c, days))
}

// dbSvCoreCutoffDate is (datetime.now() - timedelta(days=days)).strftime("%Y-%m-%d").
func dbSvCoreCutoffDate(c *dbCtx, days int64) string {
	return dbSvCoreNaiveCutoff(c, days).Format("2006-01-02")
}

// dbSvCoreDB is _init_trends_db() for a reader: trends.db created or migrated, then the
// build's read-only connection.
func dbSvCoreDB(c *dbCtx) *pyDB {
	dbCountedInitDB(c)
	db, err := c.DB()
	if err != nil {
		ptQFail("db_sv_core_trends_unreadable")
	}
	return db
}

// dbSvCoreFloatOr0 is float(v or 0.0) where a failure would escape to the caller.
func dbSvCoreFloatOr0(v any) float64 {
	f, ok := dbSvCoreFloatOrSkip(v)
	if !ok {
		ptQFail("db_sv_core_float_raises")
	}
	return f
}

// dbSvCoreFloatOrSkip is float(v or 0.0), ok=false where Python raises TypeError/ValueError.
func dbSvCoreFloatOrSkip(v any) (float64, bool) {
	if !dbPricingSQLTruthy(v) {
		return 0.0, true
	}
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_sv_core_float_of_blob")
	}
	f, st := pyFloatAny(v)
	return f, st == pyFloatOK
}

// dbSvCoreDel is d.pop(key) on an ordered dict.
func dbSvCoreDel(d pyObj, key string) pyObj {
	for i := range d {
		if d[i].k == key {
			return append(d[:i:i], d[i+1:]...)
		}
	}
	return d
}

// dbSvCoreDictGet is d.get(key, def) where d must be a dict (an entry of by_category).
func dbSvCoreDictGet(v any, key string, def any) any {
	d, isObj := v.(pyObj)
	if !isObj {
		ptQFail("db_sv_core_entry_not_a_dict") // .get on a non-dict: AttributeError
	}
	return ptQGet(d, key, def)
}

// ---- _merged_savings_uncached --------------------------------------------------------------

// dbSvCoreMerged is _get_merged_savings(days, since) for this unit's keys (see the file
// comment), memoized per build.
func dbSvCoreMerged(c *dbCtx, days int64, since string) pyObj {
	defer dbSvCoreGuard()
	key := "db_sv_core.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvCoreMergedCompute(c, days, since) }).(pyObj)
}

func dbSvCoreMergedCompute(c *dbCtx, days int64, since string) pyObj {
	if days != dbSvStructDays {
		ptQFail("db_sv_core_structural_window") // the structural unit is built for 30 days only
	}
	sum := dbSvCoreSavingsSummary(c, days, since)
	comp := dbSvCoreCompressionSummary(c, days, since)
	byCat, _ := ptQGet(sum.Out, "by_category", pyObj{}).(pyObj)
	byCat = dbCopy(byCat).(pyObj)
	totalTokens := dbPricingPyInt(ptQGet(sum.Out, "total_tokens", nil))
	totalCost := dbSvCoreFloatOr0(ptQGet(sum.Out, "total_cost_usd", nil))
	totalEvents := dbPricingPyInt(ptQGet(sum.Out, "total_events", nil))

	byFeature, _ := ptQGet(comp, "by_feature", pyObj{}).(pyObj)
	addTok, addCost, addEvents := dbSvCoreMergeV5(&byCat, byFeature)
	totalTokens = pyAddN(pyI(totalTokens), pyI(addTok)).i
	totalCost = float64(totalCost + addCost)
	totalEvents = pyAddN(pyI(totalEvents), pyI(addEvents)).i

	// Structural (cumulative) savings: the savings-structural unit's structural_detail.
	res, err := c.Result("savings-structural")
	if err != nil {
		ptQFail("db_sv_core_structural_unit_failed")
	}
	structural, _ := dbGet(res, "savings.structural_detail")
	sTok := dbPricingPyInt(dbSvCoreDictGet(structural, "tokens_saved", nil))
	sCost := dbSvCoreFloatOr0(dbSvCoreDictGet(structural, "cost_saved_usd", nil))
	sEvents := dbPricingPyInt(dbSvCoreDictGet(structural, "events", nil))
	baseline := dbSvCoreDictGet(structural, "baseline_source", nil)
	if sTok > 0 || ptQTruthy(baseline) {
		byCat = pyObjSet(byCat, "structural_savings", pyObj{
			{"events", sEvents},
			{"tokens_saved", sTok},
			{"cost_saved_usd", sCost},
			{"baseline_source", baseline},
			{"baseline_date", dbSvCoreDictGet(structural, "baseline_date", nil)},
			{"overhead_delta", dbSvCoreDictGet(structural, "overhead_delta", int64(0))},
		})
		totalTokens = pyAddN(pyI(totalTokens), pyI(sTok)).i
		totalCost = float64(totalCost + sCost)
		totalEvents = pyAddN(pyI(totalEvents), pyI(sEvents)).i
	}

	// Pricing detail: the rate of the active model's card.
	activeModel := dbPricingResolveSessionModel(c, "")
	tier := dbPricingTier(c)
	rate := 3.0
	if card, ok := dbPricingTierData(c, "").models[activeModel]; ok {
		if v, ok := card["input"]; ok {
			rate = v
		}
	}

	outputWaste := dbSvCoreOutputWaste(c, days)
	cacheDrop := pyObjSet(dbSvCoreCacheDropSavings(c, days), "unscanned_large_sessions", dbSvCoreLargeTranscripts(c, days))
	stale := dbSvCoreStaleReads(c, days)
	verified := dbSvCoreVerifiedLean(c, days, since)

	for i := range byCat {
		e, isObj := byCat[i].v.(pyObj)
		if !isObj {
			continue
		}
		if _, has := pyObjGet(e, "label"); !has {
			byCat[i].v = append(e[:len(e):len(e)], pyKV{"label", dbSvCoreLabel(byCat[i].k)})
		}
	}
	fnet := dbSvCoreApplyRoundTrip(pyObj{
		{"by_category", dbCopy(byCat)}, {"total_tokens", totalTokens},
		{"total_cost_usd", totalCost}, {"total_events", totalEvents},
	})
	featureNet, _ := pyObjGet(fnet, "feature_net")

	sumKey := func(k string) int64 {
		var n int64
		for _, kv := range byCat {
			n = pyAddN(pyI(n), pyI(dbPricingPyInt(dbSvCoreDictGet(kv.v, k, int64(0))))).i
		}
		return n
	}
	unpriced := sumKey("unpriced_tokens")
	oneshot := dbSvCoreLoggedOneshotPricing(byCat)
	credit := sumKey("unpriced_credit_tokens")
	debit := sumKey("unpriced_debit_tokens")
	labels := pyObj{}
	for _, kv := range byCat {
		labels = append(labels, pyKV{kv.k, dbSvCoreLabel(kv.k)})
	}
	return pyObj{
		{"resume_lean_verified", verified},
		{"feature_net", featureNet},
		{"round_trip_unknown", ptQGet(sum.Out, "round_trip_unknown", int64(0))},
		{"expand_round_trip_tokens", ptQGet(sum.Out, "expand_round_trip_tokens", int64(0))},
		{"expand_round_trip_usd", ptQGet(sum.Out, "expand_round_trip_usd", 0.0)},
		{"total_tokens", totalTokens},
		{"total_cost_usd", pyRoundN(pyFl(totalCost), 4).f},
		{"total_events", totalEvents},
		{"compression_unpriced_tokens", unpriced},
		{"oneshot_pricing", oneshot},
		{"compression_unpriced_credit_tokens", credit},
		{"compression_unpriced_debit_tokens", debit},
		{"by_category", byCat},
		{"category_labels", labels},
		{"daily_avg_usd", pyRoundN(pyDivN(pyFl(totalCost), pyI(max(days, 1))), 4).f},
		{"period_days", days},
		{"pricing_detail", pyObj{{"model", activeModel}, {"tier", tier}, {"rate_usd_per_mtok", rate}}},
		{"repriced_to_session_mix", ptQTruthy(ptQGet(sum.Out, "repriced_to_session_mix", nil))},
		{"reprice_detail", ptQGet(sum.Out, "reprice_detail", nil)},
		{"output_waste", outputWaste},
		{"cache_drop", cacheDrop},
		{"stale_reads_reclaimable", stale},
		{"progressive_disclosure", dbSvCoreProgressive(c, days)},
	}
}

// ---- labels and category sets (measure.py) --------------------------------------------------

// dbSvCoreLabels is _SAVINGS_CATEGORY_LABELS ({**legacy, **v5, **structural}).
var dbSvCoreLabels = map[string]string{
	// _LEGACY_SAVINGS_LABELS
	"setup_optimization": "Setup optimization", "checkpoint_restore": "Checkpoint restores [est]",
	"resume_lean": "Lean resumes", "tool_archive": "Tool replacements",
	"bash_archive_reexpand": "Bash output re-expanded", "builtin_grep": "Built-in Grep compression",
	"builtin_glob": "Built-in Glob compression", "structure_map": "Structure maps",
	"codemap_outline": "Code map re-read outlines", "codemap_lookup": "Code map lookups [est]",
	"big_read_preview": "Big non-code read previews", "mcp_cap": "MCP output cap [est]",
	"contextignore_block": "Ignored-file reads blocked", "redundant_block": "Redundant rereads blocked",
	"verbosity_steer": "Verbosity steering [est]", "verbosity_steer_measured": "Concise output [est]",
	"tool_archive_refetch_block": "Re-fetches answered from archive", "keepwarm": "Cache kept warm",
	// _V5_COMPRESSION_LABELS
	"delta_read": "Delta reads", "quality_nudge": "Quality nudges",
	"bash_compress_git": "Bash compress (git)", "bash_compress_pytest": "Bash compress (pytest)",
	"bash_compress_jest": "Bash compress (jest)", "bash_compress_npm": "Bash compress (npm)",
	"bash_compress_ls": "Bash compress (ls)", "bash_compress_lint": "Bash compress (lint)",
	"bash_compress_logs": "Bash compress (logs)", "bash_compress_tree": "Bash compress (tree)",
	"bash_compress_progress": "Bash compress (progress)", "bash_compress_list": "Bash compress (list)",
	"bash_compress_build": "Bash compress (build)", "bash_compress_test_exts": "Bash compress (test runners)",
	"bash_compress_search": "Bash compress (search results)", "bash_search_noise_fold": "Bash search noise folding",
	"bash_compress_stack": "Bash compress (stack traces)", "bash_compress_k8s": "Bash compress (k8s)",
	"bash_compress_cloud": "Bash compress (cloud CLI)", "bash_generic": "Bash compress (other commands)",
	"first_read_skeleton": "First-read code skeleton", "bash_compress_pipeline": "Bash compress (pipelines)",
	"crossturn_dedup": "Cross-turn dedup", "bash_compress_json": "Bash compress (JSON)",
	"bash_compress_csv": "Bash compress (CSV)", "build_output_compress": "Build output compression",
	"mod_clean": "Clean-up from the Claude Code mod", "mod_clean_first": "Clean-up first from the Claude Code mod",
	"cmd_git_diff_stat": "Git diff --stat compression", "cmd_git_ls": "Git ls-files/ls-tree compression",
	"cmd_gh_log": "GitHub Actions log compression", "cmd_gh_list": "GitHub CLI list compression",
	"cmd_terraform": "Terraform/OpenTofu plan compression", "cmd_kubectl_describe": "kubectl describe compression",
	"cmd_pkg_install": "Package installer compression", "cmd_mypy": "mypy output compression",
	"pipe_compress": "Bash pipelines", "bash_reread_unchanged": "Bash unchanged file re-reads",
	"large_output_policy": "Large Bash output policy",
	// _STRUCTURAL_SAVINGS_LABELS
	"structural_savings": "Structural (cumulative)",
}

// dbSvCoreLabel is _SAVINGS_CATEGORY_LABELS.get(k, k).
func dbSvCoreLabel(k string) string {
	if v, ok := dbSvCoreLabels[k]; ok {
		return v
	}
	return k
}

// dbSvCoreV5 is _V5_COMPRESSION_CATEGORIES (the v5 label keys minus quality_nudge).
var dbSvCoreV5 = func() map[string]bool {
	out := map[string]bool{}
	for _, k := range []string{
		"delta_read", "bash_compress_git", "bash_compress_pytest", "bash_compress_jest", "bash_compress_npm",
		"bash_compress_ls", "bash_compress_lint", "bash_compress_logs", "bash_compress_tree",
		"bash_compress_progress", "bash_compress_list", "bash_compress_build", "bash_compress_test_exts",
		"bash_compress_search", "bash_search_noise_fold", "bash_compress_stack", "bash_compress_k8s",
		"bash_compress_cloud", "bash_generic", "first_read_skeleton", "bash_compress_pipeline",
		"crossturn_dedup", "bash_compress_json", "bash_compress_csv", "build_output_compress", "mod_clean",
		"mod_clean_first", "cmd_git_diff_stat", "cmd_git_ls", "cmd_gh_log", "cmd_gh_list", "cmd_terraform",
		"cmd_kubectl_describe", "cmd_pkg_install", "cmd_mypy", "big_read_preview", "pipe_compress",
		"bash_reread_unchanged", "large_output_policy",
	} {
		out[k] = true
	}
	return out
}()

// dbSvCoreCountedSE is measure._COUNTED_SE_EVENT_TYPES.
var dbSvCoreCountedSE = map[string]bool{
	"tool_archive": true, "tool_archive_reexpand": true, "tool_archive_refetch_block": true,
	"structure_map": true, "delta_read": true, "delta_read_reread": true, "codemap_outline": true,
	"builtin_grep": true, "builtin_glob": true, "big_read_preview": true,
}

// dbSvCoreCountedCEExcluded is measure._COUNTED_CE_EXCLUDED_FEATURES.
var dbSvCoreCountedCEExcluded = map[string]bool{
	"quality_nudge": true, "loop_detection": true, "cohort_demoted": true, "fresh_session_nudge": true,
	"cache_drop_warning": true, "first_read_edit_followup": true, "delta_read": true,
	"delta_read_reread": true, "structure_map": true, "big_read_preview": true,
}
