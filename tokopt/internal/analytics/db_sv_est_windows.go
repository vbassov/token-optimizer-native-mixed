//go:build windows

package analytics

// db_sv_est_windows.go: the estimated-tier lines of the savings payload (unit
// "savings-estimators"): uncaptured_runtime, behavioral_estimate, contamination_exit,
// handover_rerun, retrieval_serve, cold_guard_estimated and the estimator keys of the
// savings summary (one_time_setup, keepwarm_estimated, autocompact_window_estimated,
// mod_fresh_estimated, mod_compaction_actions, hint_followed, nudge_followed, verbosity_steer,
// resume_lean_estimated, checkpoint_restore_estimated, verbosity_output_estimated), as
// savings._dashboard_savings_data(days=30) builds them through _get_merged_savings.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._savings_summary_uncached (the estimator keys; the rest is
//	  savings-core's dbSvCoreSavingsSummary)                              below
//	_measure/counted_pricing_v5.resume_lean_reprice / resume_rate_key /
//	  resume_exact_model / resume_exact_rate                              below
//	_measure/output_reread.summary_pool / load_study                      below
//	_measure/keepwarm_economics.headline_pool / verified_summary / manual_count,
//	  cache_policy.keepwarm_spend_summary (pings, realized_count, net_usd),
//	                                                                      db_sv_est_keepwarm_windows.go
//	  cache_policy.keepwarm_detect_realized                               db_gap_keepwarm_windows.go
//	_measure/mod_fresh_booking.summary / additive, mod_compaction_booking.summary
//	                                                                      below
//	_measure/savings._estimate_uncaptured_runtime / _estimate_behavioral_savings /
//	  _estimate_contamination_exit_savings / _estimate_handover_rerun_savings /
//	  _estimate_retrieval_serve_savings, measure._LOOP_*_SQL / _NUDGE_*_SQL /
//	  _CHECKPOINT_RESTORED_SQL / _RETRIEVAL_SERVED_SQL and their env knobs
//	                                                                      db_sv_est_cohort_windows.go
//	_measure/cold_guard.estimate / _markers / _blocks / _net_estimate / _price_card / _rate /
//	  _overlapping_credits, continuity._resume_lean_already_credited     db_sv_est_cold_windows.go
//	_measure/autocompact_advice.LABEL                                     below
//
// Python's rule that a raise in an estimator part of the summary zeroes the whole summary
// (its `except Exception` branch) cannot be expressed next to savings-core's summary, so
// every such raise hands off (pyx.PtQFail "db_sv_est_summary_raises_*"). A raise in an estimator
// of the merged view (cold_guard.estimate is outside every try) would make
// _dashboard_savings_data fall back to the bare summary: also a hand-off.
//
// Entry point for the later savings units (routing's before_after reads the pools, story and
// runway the summary keys): DbSvEstMerged(c, days, since), memoized per build, in Python's
// key order.

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvEstKeys are the keys of _merged_savings_uncached this unit owns, in its order.
var dbSvEstKeys = []string{
	"uncaptured_runtime", "behavioral_estimate", "contamination_exit", "handover_rerun",
	"retrieval_serve", "one_time_setup", "keepwarm_estimated", "autocompact_window_estimated",
	"mod_fresh_estimated", "mod_compaction_actions", "cold_guard_estimated", "hint_followed",
	"nudge_followed", "verbosity_steer", "resume_lean_estimated", "checkpoint_restore_estimated",
	"verbosity_output_estimated",
}

func init() {
	keys := make([]string, len(dbSvEstKeys))
	for i, k := range dbSvEstKeys {
		keys[i] = "savings." + k
	}
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "savings-estimators",
		Keys:  keys,
		Deps:  []string{"savings-core"},
		Build: dbSvEstBuild,
	})
}

// DbSvEstAutocompactLabel is autocompact_advice.LABEL.
const DbSvEstAutocompactLabel = "Earlier auto-compact"

func dbSvEstBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbSvEstGuard)
	// The merged view fails as a whole: without savings-core there is nothing to add to.
	if _, err := c.Result("savings-core"); err != nil {
		return nil, err
	}
	for _, kv := range DbSvEstMerged(c, c.SavingsDays(), "") {
		if kv.K == "cold_guard_estimated" {
			kv.V = DbSvEstColdRefresh(c) // the payload takes it after cold_guard's savings refresh
		}
		out = append(out, pyx.JsonKV{K: "savings." + kv.K, V: kv.V})
	}
	return out, nil
}

// DbSvEstMerged is the estimator keys of _get_merged_savings(days, since), memoized per build.
func DbSvEstMerged(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvEstGuard)
	key := "db_sv_est.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvEstMergedCompute(c, days, since) }).(pyx.JsonObj)
}

func dbSvEstMergedCompute(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	parts := dbSvEstSummaryParts(c, days, since)
	comp := DbSvCoreCompressionSummary(c, days, since)
	part := func(k string) any { v, _ := pyx.JsonObjGet(parts, k); return v }

	uncaptured := dbSvEstUncaptured(c, days, comp, sum.Out)
	behavioral := dbSvEstBehavioral(c, days)
	contamination := dbSvEstContamination(c, days)
	handover := dbSvEstHandover(c, days)
	retrieval := dbSvEstRetrieval(c, days)
	cold := dbSvEstColdGuard(c, days, since, handover, part("mod_fresh_estimated"))
	return pyx.JsonObj{
		{K: "uncaptured_runtime", V: uncaptured},
		{K: "behavioral_estimate", V: behavioral},
		{K: "contamination_exit", V: contamination},
		{K: "handover_rerun", V: handover},
		{K: "retrieval_serve", V: retrieval},
		{K: "one_time_setup", V: part("one_time_setup")},
		{K: "keepwarm_estimated", V: part("keepwarm_estimated")},
		{K: "autocompact_window_estimated", V: part("autocompact_window_estimated")},
		{K: "mod_fresh_estimated", V: part("mod_fresh_estimated")},
		{K: "mod_compaction_actions", V: part("mod_compaction_actions")},
		{K: "cold_guard_estimated", V: cold},
		{K: "hint_followed", V: part("hint_followed_estimated")},
		{K: "nudge_followed", V: part("nudge_followed")},
		{K: "verbosity_steer", V: part("verbosity_steer_estimated")},
		{K: "resume_lean_estimated", V: part("resume_lean_estimated")},
		{K: "checkpoint_restore_estimated", V: part("checkpoint_restore_estimated")},
		{K: "verbosity_output_estimated", V: part("verbosity_output_estimated")},
	}
}

// ---- the estimator keys of _savings_summary_uncached ---------------------------------------

// dbSvEstSummaryParts is the estimator keys of _get_savings_summary(days, since) in the
// summary's order (memoized with it): every value None on the except branch.
func dbSvEstSummaryParts(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvEstGuard)
	key := "db_sv_est.summary:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvEstSummaryCompute(c, days, since) }).(pyx.JsonObj)
}

var dbSvEstSummaryKeys = []string{
	"one_time_setup", "keepwarm_estimated", "autocompact_window_estimated", "mod_fresh_estimated",
	"mod_compaction_actions", "hint_followed_estimated", "nudge_followed", "codemap_lookup_estimated",
	"verbosity_steer_estimated", "resume_lean_estimated", "checkpoint_restore_estimated",
	"verbosity_output_estimated",
}

func dbSvEstSummaryCompute(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	if sum.Failed {
		out := make(pyx.JsonObj, len(dbSvEstSummaryKeys))
		for i, k := range dbSvEstSummaryKeys {
			out[i] = pyx.JsonKV{K: k, V: nil}
		}
		return out
	}
	popped := func(k string) any { v, _ := pyx.JsonObjGet(sum.Popped, k); return v }
	db := dbSvCoreDB(c)
	// Inside the summary's connection block, after the reprice.
	fix := dbSvEstResumeFix(c, db, sum.Cutoff)

	resumeLean := popped("resume_lean")
	if pyx.PtQTruthy(resumeLean) && fix.repriced != 0 {
		e, isObj := resumeLean.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_sv_est_summary_raises_resume_entry")
		}
		cur, has := pyx.JsonObjGet(e, "cost_saved_usd")
		n, isNum := pyx.PtQNumOf(cur)
		if !has || !isNum {
			pyx.PtQFail("db_sv_est_summary_raises_resume_cost") // KeyError / TypeError
		}
		v := pyx.MaxN(pyx.Fl(0.0), pyx.AddN(n, pyx.RoundN(pyx.Fl(fix.delta), 6))) // resume_fix["delta_usd"] is rounded
		e = quality.JsonObjSet(e, "cost_saved_usd", pyx.RoundN(v, 4).Value())
		resumeLean = quality.JsonObjSet(e, "exact_card_reprice", fix.obj())
	}
	vout := dbSvEstSummaryPool(c, popped("verbosity_steer_measured"))

	var autocompact any
	if v := popped("autocompact_window_estimated"); pyx.PtQTruthy(v) {
		e, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_sv_est_summary_raises_autocompact_entry")
		}
		autocompact = quality.JsonObjSet(append(pyx.JsonObj(nil), e...), "label", DbSvEstAutocompactLabel)
	}
	keepwarm := dbSvEstKeepwarm(c, sum.Cutoff)
	return pyx.JsonObj{
		{K: "one_time_setup", V: popped("setup_optimization")},
		{K: "keepwarm_estimated", V: keepwarm},
		{K: "autocompact_window_estimated", V: autocompact},
		{K: "mod_fresh_estimated", V: dbSvEstModFresh(c, sum.Cutoff)},
		{K: "mod_compaction_actions", V: dbSvEstModCompaction(c, sum.Cutoff)},
		{K: "hint_followed_estimated", V: popped("hint_followed")},
		{K: "nudge_followed", V: popped("nudge_followed")},
		{K: "codemap_lookup_estimated", V: popped("codemap_lookup")},
		{K: "verbosity_steer_estimated", V: popped("verbosity_steer")},
		{K: "resume_lean_estimated", V: resumeLean},
		{K: "checkpoint_restore_estimated", V: popped("checkpoint_restore")},
		{K: "verbosity_output_estimated", V: vout},
	}
}

// ---- counted_pricing_v5.resume_lean_reprice ------------------------------------------------

type dbSvEstFix struct {
	delta                        float64
	repriced, unresolved, tokens int64
}

func (f dbSvEstFix) obj() pyx.JsonObj {
	return pyx.JsonObj{{K: "delta_usd", V: pyx.RoundN(pyx.Fl(f.delta), 6).F}, {K: "repriced_events", V: f.repriced},
		{K: "unresolved_events", V: f.unresolved}, {K: "tokens", V: f.tokens}}
}

// dbSvEstResumeFix mirrors resume_lean_reprice(conn, _counted_table(conn, "savings_events"),
// cutoff, exact_card) with the summary's exact card (_counted_exact_card on the active tier).
func dbSvEstResumeFix(c *dbcore.DbCtx, db *platform.SqlDB, cutoff string) dbSvEstFix {
	var out dbSvEstFix
	var rows [][]any
	if dbSvCoreTry(func() {
		cols, err := dbcore.DbPricingColumns(db, "session_log")
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		if !cols["model_usage_breakdown_json"] {
			return
		}
		table := store.ColCountedTable(db, "savings_events")
		rows, err = db.Query("SELECT s.tokens_saved, s.cost_saved_usd, s.model, s.detail, "+
			"  (SELECT l.model_usage_breakdown_json FROM session_log l "+
			"   WHERE l.session_uuid = s.session_uuid ORDER BY l.id DESC LIMIT 1) "+
			"FROM "+table+" s WHERE s.event_type = 'resume_lean' AND s.timestamp >= ?", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return dbSvEstFix{}
	}
	for _, r := range rows {
		tokens, ok1 := dbcore.DbPricingIntOrSkip(r[0])
		cost, ok2 := dbSvCoreFloatOrSkip(r[1])
		if !ok1 || !ok2 {
			continue
		}
		if tokens <= 0 {
			continue
		}
		rate, ok := dbSvEstResumeExactRate(c, r[4], r[2], dbSvEstResumeRateKey(r[3]))
		if !ok {
			out.unresolved++
			continue
		}
		out.delta = float64(out.delta + float64(float64(float64(tokens)*rate)/1e6-cost))
		out.repriced++
		out.tokens = pyx.AddN(pyx.I(out.tokens), pyx.I(tokens)).I
	}
	return out
}

// dbSvEstResumeRateKey is resume_rate_key(detail) ("" = None).
func dbSvEstResumeRateKey(detail any) string {
	text := ""
	if dbcore.DbPricingSQLTruthy(detail) {
		if _, isBlob := detail.([]byte); isBlob {
			pyx.PtQFail("db_sv_est_resume_detail_blob")
		}
		text = pyx.PtQStr(detail)
	}
	for _, m := range [][2]string{{"cold 1h cache-write", "cache_write_1h"}, {"warm cache-read", "cache_read"},
		{"working-set fallback", "cache_read"}} {
		if strings.Contains(text, m[0]) {
			return m[1]
		}
	}
	return ""
}

// dbSvEstResumeExactRate is resume_exact_rate(breakdown_json, family, rate_key, exact_card):
// ok=false for (None, None).
func dbSvEstResumeExactRate(c *dbcore.DbCtx, breakdownJSON, family any, rateKey string) (float64, bool) {
	if rateKey == "" {
		return 0, false
	}
	model := dbSvEstResumeExactModel(breakdownJSON, family)
	if model == "" {
		return 0, false
	}
	card := dbcore.DbPricingExactCard(c, model, "", nil)
	rate, has := card[rateKey]
	finite := func(v float64, has bool) bool { return has && !math.IsNaN(v) && !math.IsInf(v, 0) }
	if rateKey == "cache_write_1h" && !finite(rate, has) {
		rate, has = card["cache_write"]
	}
	if !finite(rate, has) || rate < 0 {
		return 0, false
	}
	return rate, true
}

// dbSvEstResumeExactModel is resume_exact_model(breakdown_json, family) ("" = None).
func dbSvEstResumeExactModel(breakdownJSON, family any) string {
	text, isStr := breakdownJSON.(string)
	if !isStr {
		return "" // not a dict once loaded (sqlite3 gives str, int, float, bytes or None)
	}
	v, err := pyx.JsonLoads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_sv_est_breakdown_json_unsure")
	}
	breakdown, isObj := v.(pyx.JsonObj)
	if err != nil || !isObj {
		return ""
	}
	type sized struct {
		total int64
		model string
	}
	var all []sized
	for _, kv := range breakdown {
		if kv.K == "" || strings.HasPrefix(kv.K, "<") {
			continue
		}
		var total int64
		if parts, isParts := kv.V.(pyx.JsonObj); isParts {
			for _, p := range parts {
				x, isNum := p.V.(json.Number)
				if !isNum || !pyx.NumberIsInt(x) {
					continue // bool, float, str, ... are left out
				}
				if num := pyx.PtQMustNum(x); num.I > 0 {
					total = pyx.AddN(pyx.I(total), num).I
				}
			}
		}
		if total > 0 {
			all = append(all, sized{total, kv.K})
		}
	}
	if pyx.PtQTruthy(family) {
		if _, isBlob := family.([]byte); isBlob {
			pyx.PtQFail("db_sv_est_resume_family_blob")
		}
		fam := pyx.PtQLower(pyx.PtQStr(family))
		var same []sized
		for _, it := range all {
			if strings.Contains(pyx.PtQLower(it.model), fam) {
				same = append(same, it)
			}
		}
		switch {
		case len(same) > 0:
			all = same
		case fam == "opus" || fam == "sonnet" || fam == "haiku" || fam == "fable" || fam == "mythos":
			return ""
		}
	}
	if len(all) == 0 {
		return ""
	}
	best := all[0]
	for _, it := range all[1:] {
		if it.total > best.total || (it.total == best.total && it.model > best.model) {
			best = it
		}
	}
	return best.model
}

// ---- output_reread.summary_pool ------------------------------------------------------------

// dbSvEstSummaryPool mirrors output_reread.summary_pool(booked_entry) with the stored study.
func dbSvEstSummaryPool(c *dbcore.DbCtx, booked any) pyx.JsonObj {
	entry := pyx.JsonObj{}
	if pyx.PtQTruthy(booked) {
		e, isObj := booked.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_sv_est_summary_raises_verbosity_entry")
		}
		entry = e
	}
	mustInt := func(v any) int64 {
		n, ok := dbcore.DbPricingIntOrSkip(v)
		if !ok {
			pyx.PtQFail("db_sv_est_summary_raises_int")
		}
		return n
	}
	events := mustInt(pyx.PtQGet(entry, "events", int64(0)))
	bookedUSD, ok := dbSvCoreFloatOrSkip(pyx.PtQGet(entry, "cost_saved_usd", 0.0))
	if !ok {
		pyx.PtQFail("db_sv_est_summary_raises_float")
	}
	pool := pyx.JsonObj{
		{K: "events", V: events}, {K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0},
		{K: "booked_tokens", V: mustInt(pyx.PtQGet(entry, "tokens_saved", int64(0)))},
		{K: "booked_usd", V: pyx.RoundN(pyx.Fl(bookedUSD), 4).F},
		{K: "output_tokens", V: int64(0)}, {K: "reread_tokens", V: int64(0)}, {K: "reread_usd", V: 0.0},
		{K: "basis", V: "not_measured"}, {K: "tier", V: "estimated"},
	}
	study := dbSvEstLoadStudy(c)
	if study == nil || !pyx.PtQTruthy(pyx.PtQGet(study, "matched", nil)) {
		return pool
	}
	key := func(o any, k string) any {
		d, isObj := o.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_sv_est_summary_raises_study_shape")
		}
		v, has := pyx.JsonObjGet(d, k)
		if !has {
			pyx.PtQFail("db_sv_est_summary_raises_study_key")
		}
		return v
	}
	getOf := func(o any, k string) any {
		d, isObj := o.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_sv_est_summary_raises_study_shape")
		}
		return pyx.PtQGet(d, k, nil)
	}
	matched, ok := dbcore.DbPricingIntStrict(key(study, "matched"))
	if !ok {
		pyx.PtQFail("db_sv_est_summary_raises_int")
	}
	perEvent := key(study, "per_event")
	net := key(perEvent, "net")
	boundaries, ok := dbcore.DbPricingIntStrict(pyx.PtQGet(study, "control_boundaries", int64(0)))
	if !ok {
		pyx.PtQFail("db_sv_est_summary_raises_int")
	}
	pool = quality.JsonObjSet(pool, "basis", "net_of_control")
	pool = append(pool,
		pyx.JsonKV{K: "study_window_utc", V: pyx.PtQGet(study, "window_utc", nil)},
		pyx.JsonKV{K: "study_events", V: matched},
		pyx.JsonKV{K: "control_boundaries", V: boundaries},
		pyx.JsonKV{K: "net_per_event_tokens", V: getOf(net, "mean")},
		pyx.JsonKV{K: "net_per_event_ci95", V: getOf(net, "ci95")},
		pyx.JsonKV{K: "booked_per_event_tokens", V: getOf(key(perEvent, "booked"), "mean")},
		pyx.JsonKV{K: "control_per_event_tokens", V: getOf(key(perEvent, "control"), "mean")},
	)
	per := func(v any) pyx.Num {
		f, st := pyx.FloatAny(v)
		if st != pyx.FloatOK {
			pyx.PtQFail("db_sv_est_summary_raises_float")
		}
		return pyx.DivN(pyx.MaxN(pyx.Fl(0.0), pyx.Fl(f)), pyx.I(matched))
	}
	ev := pyx.I(events)
	outTok := pyx.MulN(per(key(key(study, "output_tokens"), "net")), ev)
	outUSD := pyx.MulN(per(key(key(study, "output_usd"), "net")), ev)
	rrTok := pyx.MulN(per(key(key(study, "reread_tokens"), "net")), ev)
	rrUSD := pyx.MulN(per(key(key(study, "reread_usd"), "net")), ev)
	tokens := pyx.TruncInt(pyx.AddN(outTok, rrTok).F)
	pool = quality.JsonObjSet(pool, "output_tokens", pyx.TruncInt(outTok.F))
	pool = quality.JsonObjSet(pool, "reread_tokens", pyx.TruncInt(rrTok.F))
	pool = quality.JsonObjSet(pool, "reread_usd", pyx.RoundN(rrUSD, 4).F)
	pool = quality.JsonObjSet(pool, "tokens_saved", tokens)
	pool = quality.JsonObjSet(pool, "cost_saved_usd", pyx.RoundN(pyx.AddN(outUSD, rrUSD), 4).F)
	if tokens == 0 {
		pool = quality.JsonObjSet(pool, "basis", "no_reduction_net_of_control")
	}
	return pool
}

// dbSvEstLoadStudy is output_reread.load_study(): the stored study, nil for None.
func dbSvEstLoadStudy(c *dbcore.DbCtx) pyx.JsonObj {
	v, ok := collect.ColTailReadJSON(filepath.Join(c.SnapshotDir, "verbosity-study.json"), "output_reread_study_json")
	if !ok {
		return nil
	}
	data, isDict := v.(pyx.JsonObj)
	if !isDict || !ledger.ColCtdJSONEqInt(collect.ColGet(data, "version"), 1) {
		return nil
	}
	cv, has := pyx.JsonObjGet(data, "computed_at_utc")
	s, isStr := cv.(string)
	if !has || !isStr {
		return nil // KeyError / TypeError
	}
	d, ok := ledger.ColTailISO(s)
	if !ok || d.Aware {
		return nil // ValueError, or naive minus aware: TypeError
	}
	if c.Now().UnixMicro()-d.WallUS > collect.ColTailStudyStaleUS {
		return nil
	}
	return data
}

// ---- mod_fresh_booking.summary / mod_compaction_booking.summary -----------------------------

// dbSvEstModFresh mirrors mod_fresh_booking.summary(facade, cutoff): nil for None.
func dbSvEstModFresh(c *dbcore.DbCtx, cutoff string) any {
	db, err := c.DB()
	if err != nil {
		return nil
	}
	row, err := db.QueryRow("SELECT count(*), sum(estimated_usd), sum(estimated_usd IS NULL) "+
		"FROM mod_fresh_receipts WHERE timestamp >= ?", cutoff)
	if err != nil || row == nil || !dbcore.DbPricingSQLTruthy(row[0]) {
		return nil
	}
	usd, ok1 := dbSvCoreFloatOrSkip(row[1])
	unpriced, ok2 := dbcore.DbPricingIntOrSkip(row[2])
	if !ok1 || !ok2 {
		return nil
	}
	return pyx.JsonObj{{K: "events", V: row[0]}, {K: "cost_saved_usd", V: usd}, {K: "unpriced_events", V: unpriced}, {K: "evidence", V: "estimated"}}
}

// dbSvEstModCompaction mirrors mod_compaction_booking.summary(facade, cutoff): nil for None.
func dbSvEstModCompaction(c *dbcore.DbCtx, cutoff string) any {
	db, err := c.DB()
	if err != nil {
		return nil
	}
	has, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='mod_action_receipts'")
	if err != nil {
		return nil
	}
	join, unpriced := "", "count(*)"
	if has != nil {
		join, unpriced = "LEFT JOIN mod_action_receipts r ON r.action_id=o.action_id", "sum(r.action_id IS NULL)"
	}
	row, err := db.QueryRow("SELECT count(*),"+unpriced+" FROM mod_action_observations o "+join+
		" WHERE o.timestamp >= ?", cutoff)
	if err != nil || row == nil || !dbcore.DbPricingSQLTruthy(row[0]) {
		return nil
	}
	n, ok := dbcore.DbPricingIntOrSkip(row[1])
	if !ok {
		return nil
	}
	return pyx.JsonObj{{K: "events", V: row[0]}, {K: "unpriced_events", V: n}}
}

// dbSvEstModFreshAdditive is mod_fresh_booking.additive(pool, handover).
func dbSvEstModFreshAdditive(pool, handover any) float64 {
	cost := func(d any) (float64, bool) {
		o := pyx.JsonObj{}
		if pyx.PtQTruthy(d) {
			x, isObj := d.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("db_sv_est_additive_not_a_dict") // .get: AttributeError, not caught
			}
			o = x
		}
		return dbSvCoreFloatOrSkip(pyx.PtQGet(o, "cost_saved_usd", int64(0)))
	}
	h, ok := cost(handover)
	if !ok {
		return 0.0
	}
	if h > 0 {
		return 0.0
	}
	p, ok := cost(pool)
	if !ok || !(p > 0.0) {
		return 0.0
	}
	return p
}
