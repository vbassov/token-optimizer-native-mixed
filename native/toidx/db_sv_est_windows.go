//go:build windows

package main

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
// every such raise hands off (ptQFail "db_sv_est_summary_raises_*"). A raise in an estimator
// of the merged view (cold_guard.estimate is outside every try) would make
// _dashboard_savings_data fall back to the bare summary: also a hand-off.
//
// Entry point for the later savings units (routing's before_after reads the pools, story and
// runway the summary keys): dbSvEstMerged(c, days, since), memoized per build, in Python's
// key order.

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"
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
	dbRegister(dbUnit{
		ID:    "savings-estimators",
		Keys:  keys,
		Deps:  []string{"savings-core"},
		Build: dbSvEstBuild,
	})
}

// dbSvEstAutocompactLabel is autocompact_advice.LABEL.
const dbSvEstAutocompactLabel = "Earlier auto-compact"

func dbSvEstBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbSvEstGuard()
	// The merged view fails as a whole: without savings-core there is nothing to add to.
	if _, err := c.Result("savings-core"); err != nil {
		return nil, err
	}
	for _, kv := range dbSvEstMerged(c, c.savDays(), "") {
		if kv.k == "cold_guard_estimated" {
			kv.v = dbSvEstColdRefresh(c) // the payload takes it after cold_guard's savings refresh
		}
		out = append(out, jsonKV{"savings." + kv.k, kv.v})
	}
	return out, nil
}

// dbSvEstGuard turns a hand-off of the reused collect / pricing / core code into ptQFail.
func dbSvEstGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_sv_est_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_sv_est_db_error")
	case fallbackErr:
		ptQFail("db_sv_est_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_sv_est_uncaught_" + colReasonSlug(r.what))
	case dbCacheRaise:
		ptQFail("db_sv_est_uncaught_" + colReasonSlug(r.why))
	default:
		panic(r)
	}
}

// dbSvEstMerged is the estimator keys of _get_merged_savings(days, since), memoized per build.
func dbSvEstMerged(c *dbCtx, days int64, since string) jsonObj {
	defer dbSvEstGuard()
	key := "db_sv_est.merged:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvEstMergedCompute(c, days, since) }).(jsonObj)
}

func dbSvEstMergedCompute(c *dbCtx, days int64, since string) jsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	parts := dbSvEstSummaryParts(c, days, since)
	comp := dbSvCoreCompressionSummary(c, days, since)
	part := func(k string) any { v, _ := jsonObjGet(parts, k); return v }

	uncaptured := dbSvEstUncaptured(c, days, comp, sum.Out)
	behavioral := dbSvEstBehavioral(c, days)
	contamination := dbSvEstContamination(c, days)
	handover := dbSvEstHandover(c, days)
	retrieval := dbSvEstRetrieval(c, days)
	cold := dbSvEstColdGuard(c, days, since, handover, part("mod_fresh_estimated"))
	return jsonObj{
		{"uncaptured_runtime", uncaptured},
		{"behavioral_estimate", behavioral},
		{"contamination_exit", contamination},
		{"handover_rerun", handover},
		{"retrieval_serve", retrieval},
		{"one_time_setup", part("one_time_setup")},
		{"keepwarm_estimated", part("keepwarm_estimated")},
		{"autocompact_window_estimated", part("autocompact_window_estimated")},
		{"mod_fresh_estimated", part("mod_fresh_estimated")},
		{"mod_compaction_actions", part("mod_compaction_actions")},
		{"cold_guard_estimated", cold},
		{"hint_followed", part("hint_followed_estimated")},
		{"nudge_followed", part("nudge_followed")},
		{"verbosity_steer", part("verbosity_steer_estimated")},
		{"resume_lean_estimated", part("resume_lean_estimated")},
		{"checkpoint_restore_estimated", part("checkpoint_restore_estimated")},
		{"verbosity_output_estimated", part("verbosity_output_estimated")},
	}
}

// ---- the estimator keys of _savings_summary_uncached ---------------------------------------

// dbSvEstSummaryParts is the estimator keys of _get_savings_summary(days, since) in the
// summary's order (memoized with it): every value None on the except branch.
func dbSvEstSummaryParts(c *dbCtx, days int64, since string) jsonObj {
	defer dbSvEstGuard()
	key := "db_sv_est.summary:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvEstSummaryCompute(c, days, since) }).(jsonObj)
}

var dbSvEstSummaryKeys = []string{
	"one_time_setup", "keepwarm_estimated", "autocompact_window_estimated", "mod_fresh_estimated",
	"mod_compaction_actions", "hint_followed_estimated", "nudge_followed", "codemap_lookup_estimated",
	"verbosity_steer_estimated", "resume_lean_estimated", "checkpoint_restore_estimated",
	"verbosity_output_estimated",
}

func dbSvEstSummaryCompute(c *dbCtx, days int64, since string) jsonObj {
	sum := dbSvCoreSavingsSummary(c, days, since)
	if sum.Failed {
		out := make(jsonObj, len(dbSvEstSummaryKeys))
		for i, k := range dbSvEstSummaryKeys {
			out[i] = jsonKV{k, nil}
		}
		return out
	}
	popped := func(k string) any { v, _ := jsonObjGet(sum.Popped, k); return v }
	db := dbSvCoreDB(c)
	// Inside the summary's connection block, after the reprice.
	fix := dbSvEstResumeFix(c, db, sum.Cutoff)

	resumeLean := popped("resume_lean")
	if ptQTruthy(resumeLean) && fix.repriced != 0 {
		e, isObj := resumeLean.(jsonObj)
		if !isObj {
			ptQFail("db_sv_est_summary_raises_resume_entry")
		}
		cur, has := jsonObjGet(e, "cost_saved_usd")
		n, isNum := ptQNumOf(cur)
		if !has || !isNum {
			ptQFail("db_sv_est_summary_raises_resume_cost") // KeyError / TypeError
		}
		v := pyMaxN(pyFl(0.0), pyAddN(n, pyRoundN(pyFl(fix.delta), 6))) // resume_fix["delta_usd"] is rounded
		e = jsonObjSet(e, "cost_saved_usd", pyRoundN(v, 4).value())
		resumeLean = jsonObjSet(e, "exact_card_reprice", fix.obj())
	}
	vout := dbSvEstSummaryPool(c, popped("verbosity_steer_measured"))

	var autocompact any
	if v := popped("autocompact_window_estimated"); ptQTruthy(v) {
		e, isObj := v.(jsonObj)
		if !isObj {
			ptQFail("db_sv_est_summary_raises_autocompact_entry")
		}
		autocompact = jsonObjSet(append(jsonObj(nil), e...), "label", dbSvEstAutocompactLabel)
	}
	keepwarm := dbSvEstKeepwarm(c, sum.Cutoff)
	return jsonObj{
		{"one_time_setup", popped("setup_optimization")},
		{"keepwarm_estimated", keepwarm},
		{"autocompact_window_estimated", autocompact},
		{"mod_fresh_estimated", dbSvEstModFresh(c, sum.Cutoff)},
		{"mod_compaction_actions", dbSvEstModCompaction(c, sum.Cutoff)},
		{"hint_followed_estimated", popped("hint_followed")},
		{"nudge_followed", popped("nudge_followed")},
		{"codemap_lookup_estimated", popped("codemap_lookup")},
		{"verbosity_steer_estimated", popped("verbosity_steer")},
		{"resume_lean_estimated", resumeLean},
		{"checkpoint_restore_estimated", popped("checkpoint_restore")},
		{"verbosity_output_estimated", vout},
	}
}

// ---- counted_pricing_v5.resume_lean_reprice ------------------------------------------------

type dbSvEstFix struct {
	delta                        float64
	repriced, unresolved, tokens int64
}

func (f dbSvEstFix) obj() jsonObj {
	return jsonObj{{"delta_usd", pyRoundN(pyFl(f.delta), 6).f}, {"repriced_events", f.repriced},
		{"unresolved_events", f.unresolved}, {"tokens", f.tokens}}
}

// dbSvEstResumeFix mirrors resume_lean_reprice(conn, _counted_table(conn, "savings_events"),
// cutoff, exact_card) with the summary's exact card (_counted_exact_card on the active tier).
func dbSvEstResumeFix(c *dbCtx, db *sqlDB, cutoff string) dbSvEstFix {
	var out dbSvEstFix
	var rows [][]any
	if dbSvCoreTry(func() {
		cols, err := dbPricingColumns(db, "session_log")
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		if !cols["model_usage_breakdown_json"] {
			return
		}
		table := colCountedTable(db, "savings_events")
		rows, err = db.query("SELECT s.tokens_saved, s.cost_saved_usd, s.model, s.detail, "+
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
		tokens, ok1 := dbPricingIntOrSkip(r[0])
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
		out.tokens = pyAddN(pyI(out.tokens), pyI(tokens)).i
	}
	return out
}

// dbSvEstResumeRateKey is resume_rate_key(detail) ("" = None).
func dbSvEstResumeRateKey(detail any) string {
	text := ""
	if dbPricingSQLTruthy(detail) {
		if _, isBlob := detail.([]byte); isBlob {
			ptQFail("db_sv_est_resume_detail_blob")
		}
		text = ptQStr(detail)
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
func dbSvEstResumeExactRate(c *dbCtx, breakdownJSON, family any, rateKey string) (float64, bool) {
	if rateKey == "" {
		return 0, false
	}
	model := dbSvEstResumeExactModel(breakdownJSON, family)
	if model == "" {
		return 0, false
	}
	card := dbPricingExactCard(c, model, "", nil)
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
	v, err := jsonLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("db_sv_est_breakdown_json_unsure")
	}
	breakdown, isObj := v.(jsonObj)
	if err != nil || !isObj {
		return ""
	}
	type sized struct {
		total int64
		model string
	}
	var all []sized
	for _, kv := range breakdown {
		if kv.k == "" || strings.HasPrefix(kv.k, "<") {
			continue
		}
		var total int64
		if parts, isParts := kv.v.(jsonObj); isParts {
			for _, p := range parts {
				x, isNum := p.v.(json.Number)
				if !isNum || !pyNumberIsInt(x) {
					continue // bool, float, str, ... are left out
				}
				if num := ptQMustNum(x); num.i > 0 {
					total = pyAddN(pyI(total), num).i
				}
			}
		}
		if total > 0 {
			all = append(all, sized{total, kv.k})
		}
	}
	if ptQTruthy(family) {
		if _, isBlob := family.([]byte); isBlob {
			ptQFail("db_sv_est_resume_family_blob")
		}
		fam := ptQLower(ptQStr(family))
		var same []sized
		for _, it := range all {
			if strings.Contains(ptQLower(it.model), fam) {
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
func dbSvEstSummaryPool(c *dbCtx, booked any) jsonObj {
	entry := jsonObj{}
	if ptQTruthy(booked) {
		e, isObj := booked.(jsonObj)
		if !isObj {
			ptQFail("db_sv_est_summary_raises_verbosity_entry")
		}
		entry = e
	}
	mustInt := func(v any) int64 {
		n, ok := dbPricingIntOrSkip(v)
		if !ok {
			ptQFail("db_sv_est_summary_raises_int")
		}
		return n
	}
	events := mustInt(ptQGet(entry, "events", int64(0)))
	bookedUSD, ok := dbSvCoreFloatOrSkip(ptQGet(entry, "cost_saved_usd", 0.0))
	if !ok {
		ptQFail("db_sv_est_summary_raises_float")
	}
	pool := jsonObj{
		{"events", events}, {"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0},
		{"booked_tokens", mustInt(ptQGet(entry, "tokens_saved", int64(0)))},
		{"booked_usd", pyRoundN(pyFl(bookedUSD), 4).f},
		{"output_tokens", int64(0)}, {"reread_tokens", int64(0)}, {"reread_usd", 0.0},
		{"basis", "not_measured"}, {"tier", "estimated"},
	}
	study := dbSvEstLoadStudy(c)
	if study == nil || !ptQTruthy(ptQGet(study, "matched", nil)) {
		return pool
	}
	key := func(o any, k string) any {
		d, isObj := o.(jsonObj)
		if !isObj {
			ptQFail("db_sv_est_summary_raises_study_shape")
		}
		v, has := jsonObjGet(d, k)
		if !has {
			ptQFail("db_sv_est_summary_raises_study_key")
		}
		return v
	}
	getOf := func(o any, k string) any {
		d, isObj := o.(jsonObj)
		if !isObj {
			ptQFail("db_sv_est_summary_raises_study_shape")
		}
		return ptQGet(d, k, nil)
	}
	matched, ok := dbPricingIntStrict(key(study, "matched"))
	if !ok {
		ptQFail("db_sv_est_summary_raises_int")
	}
	perEvent := key(study, "per_event")
	net := key(perEvent, "net")
	boundaries, ok := dbPricingIntStrict(ptQGet(study, "control_boundaries", int64(0)))
	if !ok {
		ptQFail("db_sv_est_summary_raises_int")
	}
	pool = jsonObjSet(pool, "basis", "net_of_control")
	pool = append(pool,
		jsonKV{"study_window_utc", ptQGet(study, "window_utc", nil)},
		jsonKV{"study_events", matched},
		jsonKV{"control_boundaries", boundaries},
		jsonKV{"net_per_event_tokens", getOf(net, "mean")},
		jsonKV{"net_per_event_ci95", getOf(net, "ci95")},
		jsonKV{"booked_per_event_tokens", getOf(key(perEvent, "booked"), "mean")},
		jsonKV{"control_per_event_tokens", getOf(key(perEvent, "control"), "mean")},
	)
	per := func(v any) pyNum {
		f, st := pyFloatAny(v)
		if st != pyFloatOK {
			ptQFail("db_sv_est_summary_raises_float")
		}
		return pyDivN(pyMaxN(pyFl(0.0), pyFl(f)), pyI(matched))
	}
	ev := pyI(events)
	outTok := pyMulN(per(key(key(study, "output_tokens"), "net")), ev)
	outUSD := pyMulN(per(key(key(study, "output_usd"), "net")), ev)
	rrTok := pyMulN(per(key(key(study, "reread_tokens"), "net")), ev)
	rrUSD := pyMulN(per(key(key(study, "reread_usd"), "net")), ev)
	tokens := pyTruncInt(pyAddN(outTok, rrTok).f)
	pool = jsonObjSet(pool, "output_tokens", pyTruncInt(outTok.f))
	pool = jsonObjSet(pool, "reread_tokens", pyTruncInt(rrTok.f))
	pool = jsonObjSet(pool, "reread_usd", pyRoundN(rrUSD, 4).f)
	pool = jsonObjSet(pool, "tokens_saved", tokens)
	pool = jsonObjSet(pool, "cost_saved_usd", pyRoundN(pyAddN(outUSD, rrUSD), 4).f)
	if tokens == 0 {
		pool = jsonObjSet(pool, "basis", "no_reduction_net_of_control")
	}
	return pool
}

// dbSvEstLoadStudy is output_reread.load_study(): the stored study, nil for None.
func dbSvEstLoadStudy(c *dbCtx) jsonObj {
	v, ok := colTailReadJSON(filepath.Join(c.SnapshotDir, "verbosity-study.json"), "output_reread_study_json")
	if !ok {
		return nil
	}
	data, isDict := v.(jsonObj)
	if !isDict || !colCtdJSONEqInt(colGet(data, "version"), 1) {
		return nil
	}
	cv, has := jsonObjGet(data, "computed_at_utc")
	s, isStr := cv.(string)
	if !has || !isStr {
		return nil // KeyError / TypeError
	}
	d, ok := colTailISO(s)
	if !ok || d.aware {
		return nil // ValueError, or naive minus aware: TypeError
	}
	if c.Now().UnixMicro()-d.wallUS > colTailStudyStaleUS {
		return nil
	}
	return data
}

// ---- mod_fresh_booking.summary / mod_compaction_booking.summary -----------------------------

// dbSvEstModFresh mirrors mod_fresh_booking.summary(facade, cutoff): nil for None.
func dbSvEstModFresh(c *dbCtx, cutoff string) any {
	db, err := c.DB()
	if err != nil {
		return nil
	}
	row, err := db.queryRow("SELECT count(*), sum(estimated_usd), sum(estimated_usd IS NULL) "+
		"FROM mod_fresh_receipts WHERE timestamp >= ?", cutoff)
	if err != nil || row == nil || !dbPricingSQLTruthy(row[0]) {
		return nil
	}
	usd, ok1 := dbSvCoreFloatOrSkip(row[1])
	unpriced, ok2 := dbPricingIntOrSkip(row[2])
	if !ok1 || !ok2 {
		return nil
	}
	return jsonObj{{"events", row[0]}, {"cost_saved_usd", usd}, {"unpriced_events", unpriced}, {"evidence", "estimated"}}
}

// dbSvEstModCompaction mirrors mod_compaction_booking.summary(facade, cutoff): nil for None.
func dbSvEstModCompaction(c *dbCtx, cutoff string) any {
	db, err := c.DB()
	if err != nil {
		return nil
	}
	has, err := db.queryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='mod_action_receipts'")
	if err != nil {
		return nil
	}
	join, unpriced := "", "count(*)"
	if has != nil {
		join, unpriced = "LEFT JOIN mod_action_receipts r ON r.action_id=o.action_id", "sum(r.action_id IS NULL)"
	}
	row, err := db.queryRow("SELECT count(*),"+unpriced+" FROM mod_action_observations o "+join+
		" WHERE o.timestamp >= ?", cutoff)
	if err != nil || row == nil || !dbPricingSQLTruthy(row[0]) {
		return nil
	}
	n, ok := dbPricingIntOrSkip(row[1])
	if !ok {
		return nil
	}
	return jsonObj{{"events", row[0]}, {"unpriced_events", n}}
}

// dbSvEstModFreshAdditive is mod_fresh_booking.additive(pool, handover).
func dbSvEstModFreshAdditive(pool, handover any) float64 {
	cost := func(d any) (float64, bool) {
		o := jsonObj{}
		if ptQTruthy(d) {
			x, isObj := d.(jsonObj)
			if !isObj {
				ptQFail("db_sv_est_additive_not_a_dict") // .get: AttributeError, not caught
			}
			o = x
		}
		return dbSvCoreFloatOrSkip(ptQGet(o, "cost_saved_usd", int64(0)))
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
