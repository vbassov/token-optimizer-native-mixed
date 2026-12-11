//go:build windows

package analytics

// db_sv_core_windows.go: the merged savings view of the savings payload (unit "savings-core"):
// the totals, by_category, labels, pricing and reprice disclosure, feature_net and round
// trips, compression coverage, the logged one-shot disclosure (with the counted ledger's
// billed classes applied, as _dashboard_savings_data does), resume_lean_verified,
// output_waste, cache_drop, stale_reads_reclaimable and progressive_disclosure, as
// savings._dashboard_savings_data(days=30) builds them through _get_merged_savings.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._get_merged_savings / _merged_savings_uncached   DbSvCoreMerged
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
//	_measure/savings._apply_counted_oneshot_pricing                    DbCountedApplyOneshotPricing
//	measure._SAVINGS_CATEGORY_LABELS / _V5_COMPRESSION_CATEGORIES /
//	  _COUNTED_SE_EVENT_TYPES / _COUNTED_CE_EXCLUDED_FEATURES / _AVOIDABLE_WRITE_*   below
//
// Entry points for the later savings units (estimators, routing, story, runway); each is
// memoized per build and returns a private copy:
//
//	DbSvCoreMerged(c, days, since)             _get_merged_savings(days, since) restricted to this
//	                                           unit's keys (oneshot_pricing before the counted
//	                                           classes are applied), in Python's key order
//	dbSvCoreSavingsSummary(c, days, since)     _get_savings_summary without its estimator keys,
//	                                           plus the popped entries, the cutoff and whether the
//	                                           except branch (zero summary) was taken
//	DbSvCoreCompressionSummary(c, days, since) trends._get_compression_summary(days, since)
//	dbSvCoreNetRealized, dbSvCoreMergeV5, dbSvCoreWindowInputRate,
//	dbSvCoreCompressionCostPerMtok, DbSvCoreLabel, dbSvCoreApplyRoundTrip  the shared helpers
//
// `since` is the effective since (savings_story.install_anchor() is None in the dashboard
// build); "" is None.
//
// Hand-offs (pyx.PtQFail) beyond odd value types: a pending nudge follow-through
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "savings-core",
		Keys:  keys,
		Deps:  []string{"savings-structural", "savings-counted"},
		Build: dbSvCoreBuild,
	})
}

func dbSvCoreBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	// _get_merged_savings runs (and opens trends.db through _init_trends_db) before the
	// counted summaries.
	DbCountedInitDB(c)
	merged := DbSvCoreMerged(c, c.SavingsDays(), "")
	res, err := c.Result("savings-counted")
	if err != nil {
		return nil, err
	}
	period, _ := dbcore.DbGet(res, "savings.counted_period")
	periodObj, _ := period.(pyx.JsonObj)
	op, _ := pyx.JsonObjGet(merged, "oneshot_pricing")
	applied := DbCountedApplyOneshotPricing(pyx.JsonObj{{K: "oneshot_pricing", V: op}}, periodObj)
	op, _ = pyx.JsonObjGet(applied, "oneshot_pricing")
	merged = quality.JsonObjSet(merged, "oneshot_pricing", op)
	for _, kv := range merged {
		out = append(out, pyx.JsonKV{K: "savings." + kv.K, V: kv.V})
	}
	return out, nil
}

// ---- Python exceptions ---------------------------------------------------------------------

func dbSvCoreThrow(what string) { panic(dbcore.DbSvCoreRaise{What: what}) }

// dbSvCoreTry runs fn; raised=true when a sqlite3 error (dbcore.DbSvCoreRaise or the collect
// helpers' store.ColDBError) escaped it.
func dbSvCoreTry(fn func()) bool {
	_, raised := platform.CatchWhere(fn, dbSvCoreSQL)
	return raised
}

// dbSvCoreSQL reports whether panic payload p is a sqlite3 error of the core or
// the collect helpers.
func dbSvCoreSQL(p any) bool {
	switch p.(type) {
	case dbcore.DbSvCoreRaise, store.ColDBError:
		return true
	}
	return false
}

// ---- shared helpers ------------------------------------------------------------------------

// dbSvCoreNaiveCutoff is datetime.now() - timedelta(days=days) (naive local).
func dbSvCoreNaiveCutoff(c *dbcore.DbCtx, days int64) time.Time {
	if days > 2_000_000 || days < -2_000_000 {
		pyx.PtQFail("db_sv_core_window_overflow") // datetime range: OverflowError
	}
	return DbSmallNaive(c).AddDate(0, 0, -int(days))
}

// DbSvCoreCutoffISO is (datetime.now() - timedelta(days=days)).isoformat().
func DbSvCoreCutoffISO(c *dbcore.DbCtx, days int64) string {
	return dbSmallISO(dbSvCoreNaiveCutoff(c, days))
}

// dbSvCoreCutoffDate is (datetime.now() - timedelta(days=days)).strftime("%Y-%m-%d").
func dbSvCoreCutoffDate(c *dbcore.DbCtx, days int64) string {
	return dbSvCoreNaiveCutoff(c, days).Format("2006-01-02")
}

// dbSvCoreDB is _init_trends_db() for a reader: trends.db created or migrated, then the
// build's read-only connection.
func dbSvCoreDB(c *dbcore.DbCtx) *platform.SqlDB {
	DbCountedInitDB(c)
	db, err := c.DB()
	if err != nil {
		pyx.PtQFail("db_sv_core_trends_unreadable")
	}
	return db
}

// dbSvCoreFloatOr0 is float(v or 0.0) where a failure would escape to the caller.
func dbSvCoreFloatOr0(v any) float64 {
	f, ok := dbSvCoreFloatOrSkip(v)
	if !ok {
		pyx.PtQFail("db_sv_core_float_raises")
	}
	return f
}

// dbSvCoreFloatOrSkip is float(v or 0.0), ok=false where Python raises TypeError/ValueError.
func dbSvCoreFloatOrSkip(v any) (float64, bool) {
	if !dbcore.DbPricingSQLTruthy(v) {
		return 0.0, true
	}
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_sv_core_float_of_blob")
	}
	f, st := pyx.FloatAny(v)
	return f, st == pyx.FloatOK
}

// dbSvCoreDel is d.pop(key) on an ordered dict.
func dbSvCoreDel(d pyx.JsonObj, key string) pyx.JsonObj {
	for i := range d {
		if d[i].K == key {
			return append(d[:i:i], d[i+1:]...)
		}
	}
	return d
}

// dbSvCoreDictGet is d.get(key, def) where d must be a dict (an entry of by_category).
func dbSvCoreDictGet(v any, key string, def any) any {
	d, isObj := v.(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("db_sv_core_entry_not_a_dict") // .get on a non-dict: AttributeError
	}
	return pyx.PtQGet(d, key, def)
}

// ---- _merged_savings_uncached --------------------------------------------------------------

// DbSvCoreMerged is _get_merged_savings(days, since) for this unit's keys (see the file
// comment), memoized per build.
func DbSvCoreMerged(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	key := "db_sv_core.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvCoreMergedCompute(c, days, since) }).(pyx.JsonObj)
}

func dbSvCoreMergedCompute(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	if days != c.SavingsDays() {
		pyx.PtQFail("db_sv_core_structural_window") // the structural unit is built for one window
	}
	sum := dbSvCoreSavingsSummary(c, days, since)
	comp := DbSvCoreCompressionSummary(c, days, since)
	byCat, _ := pyx.PtQGet(sum.Out, "by_category", pyx.JsonObj{}).(pyx.JsonObj)
	byCat = dbcore.DbCopy(byCat).(pyx.JsonObj)
	totalTokens := dbcore.DbPricingPyInt(pyx.PtQGet(sum.Out, "total_tokens", nil))
	totalCost := dbSvCoreFloatOr0(pyx.PtQGet(sum.Out, "total_cost_usd", nil))
	totalEvents := dbcore.DbPricingPyInt(pyx.PtQGet(sum.Out, "total_events", nil))

	byFeature, _ := pyx.PtQGet(comp, "by_feature", pyx.JsonObj{}).(pyx.JsonObj)
	addTok, addCost, addEvents := dbSvCoreMergeV5(&byCat, byFeature)
	totalTokens = pyx.AddN(pyx.I(totalTokens), pyx.I(addTok)).I
	totalCost = float64(totalCost + addCost)
	totalEvents = pyx.AddN(pyx.I(totalEvents), pyx.I(addEvents)).I

	// Structural (cumulative) savings: the savings-structural unit's structural_detail.
	res, err := c.Result("savings-structural")
	if err != nil {
		pyx.PtQFail("db_sv_core_structural_unit_failed")
	}
	structural, _ := dbcore.DbGet(res, "savings.structural_detail")
	sTok := dbcore.DbPricingPyInt(dbSvCoreDictGet(structural, "tokens_saved", nil))
	sCost := dbSvCoreFloatOr0(dbSvCoreDictGet(structural, "cost_saved_usd", nil))
	sEvents := dbcore.DbPricingPyInt(dbSvCoreDictGet(structural, "events", nil))
	baseline := dbSvCoreDictGet(structural, "baseline_source", nil)
	if sTok > 0 || pyx.PtQTruthy(baseline) {
		byCat = quality.JsonObjSet(byCat, "structural_savings", pyx.JsonObj{
			{K: "events", V: sEvents},
			{K: "tokens_saved", V: sTok},
			{K: "cost_saved_usd", V: sCost},
			{K: "baseline_source", V: baseline},
			{K: "baseline_date", V: dbSvCoreDictGet(structural, "baseline_date", nil)},
			{K: "overhead_delta", V: dbSvCoreDictGet(structural, "overhead_delta", int64(0))},
		})
		totalTokens = pyx.AddN(pyx.I(totalTokens), pyx.I(sTok)).I
		totalCost = float64(totalCost + sCost)
		totalEvents = pyx.AddN(pyx.I(totalEvents), pyx.I(sEvents)).I
	}

	// Pricing detail: the rate of the active model's card.
	activeModel := dbcore.DbPricingResolveSessionModel(c, "")
	tier := dbcore.DbPricingTier(c)
	rate := 3.0
	if card, ok := dbcore.DbPricingTierData(c, "").Models[activeModel]; ok {
		if v, ok := card["input"]; ok {
			rate = v
		}
	}

	outputWaste := dbSvCoreOutputWaste(c, days)
	cacheDrop := quality.JsonObjSet(DbSvCoreCacheDropSavings(c, days), "unscanned_large_sessions", dbSvCoreLargeTranscripts(c, days))
	stale := dbSvCoreStaleReads(c, days)
	verified := dbSvCoreVerifiedLean(c, days, since)

	for i := range byCat {
		e, isObj := byCat[i].V.(pyx.JsonObj)
		if !isObj {
			continue
		}
		if _, has := pyx.JsonObjGet(e, "label"); !has {
			byCat[i].V = append(e[:len(e):len(e)], pyx.JsonKV{K: "label", V: DbSvCoreLabel(byCat[i].K)})
		}
	}
	fnet := dbSvCoreApplyRoundTrip(pyx.JsonObj{
		{K: "by_category", V: dbcore.DbCopy(byCat)}, {K: "total_tokens", V: totalTokens},
		{K: "total_cost_usd", V: totalCost}, {K: "total_events", V: totalEvents},
	})
	featureNet, _ := pyx.JsonObjGet(fnet, "feature_net")

	sumKey := func(k string) int64 {
		var n int64
		for _, kv := range byCat {
			n = pyx.AddN(pyx.I(n), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(kv.V, k, int64(0))))).I
		}
		return n
	}
	unpriced := sumKey("unpriced_tokens")
	oneshot := dbSvCoreLoggedOneshotPricing(byCat)
	credit := sumKey("unpriced_credit_tokens")
	debit := sumKey("unpriced_debit_tokens")
	labels := pyx.JsonObj{}
	for _, kv := range byCat {
		labels = append(labels, pyx.JsonKV{K: kv.K, V: DbSvCoreLabel(kv.K)})
	}
	return pyx.JsonObj{
		{K: "resume_lean_verified", V: verified},
		{K: "feature_net", V: featureNet},
		{K: "round_trip_unknown", V: pyx.PtQGet(sum.Out, "round_trip_unknown", int64(0))},
		{K: "expand_round_trip_tokens", V: pyx.PtQGet(sum.Out, "expand_round_trip_tokens", int64(0))},
		{K: "expand_round_trip_usd", V: pyx.PtQGet(sum.Out, "expand_round_trip_usd", 0.0)},
		{K: "total_tokens", V: totalTokens},
		{K: "total_cost_usd", V: pyx.RoundN(pyx.Fl(totalCost), 4).F},
		{K: "total_events", V: totalEvents},
		{K: "compression_unpriced_tokens", V: unpriced},
		{K: "oneshot_pricing", V: oneshot},
		{K: "compression_unpriced_credit_tokens", V: credit},
		{K: "compression_unpriced_debit_tokens", V: debit},
		{K: "by_category", V: byCat},
		{K: "category_labels", V: labels},
		{K: "daily_avg_usd", V: pyx.RoundN(pyx.DivN(pyx.Fl(totalCost), pyx.I(max(days, 1))), 4).F},
		{K: "period_days", V: days},
		{K: "pricing_detail", V: pyx.JsonObj{{K: "model", V: activeModel}, {K: "tier", V: tier}, {K: "rate_usd_per_mtok", V: rate}}},
		{K: "repriced_to_session_mix", V: pyx.PtQTruthy(pyx.PtQGet(sum.Out, "repriced_to_session_mix", nil))},
		{K: "reprice_detail", V: pyx.PtQGet(sum.Out, "reprice_detail", nil)},
		{K: "output_waste", V: outputWaste},
		{K: "cache_drop", V: cacheDrop},
		{K: "stale_reads_reclaimable", V: stale},
		{K: "progressive_disclosure", V: dbSvCoreProgressive(c, days)},
	}
}

// ---- labels and category sets (measure.py) --------------------------------------------------

// DbSvCoreLabels is _SAVINGS_CATEGORY_LABELS ({**legacy, **v5, **structural}).
var DbSvCoreLabels = map[string]string{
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

// DbSvCoreLabel is _SAVINGS_CATEGORY_LABELS.get(k, k).
func DbSvCoreLabel(k string) string {
	if v, ok := DbSvCoreLabels[k]; ok {
		return v
	}
	return k
}

// DbSvCoreV5 is _V5_COMPRESSION_CATEGORIES (the v5 label keys minus quality_nudge).
var DbSvCoreV5 = func() map[string]bool {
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
