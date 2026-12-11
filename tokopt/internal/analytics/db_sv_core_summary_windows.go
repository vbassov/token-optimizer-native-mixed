//go:build windows

package analytics

// db_sv_core_summary_windows.go: _get_savings_summary / _savings_summary_uncached,
// _net_realized_savings and limit_units' netting rules (see db_sv_core_windows.go).

import (
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvCoreSum is _savings_summary_uncached(days, since) for the savings-core unit and the
// units after it.
type dbSvCoreSum struct {
	// Out is the summary dict without the estimator keys (one_time_setup, keepwarm_estimated,
	// autocompact_window_estimated, mod_fresh_estimated, mod_compaction_actions,
	// hint_followed_estimated, nudge_followed, codemap_lookup_estimated,
	// verbosity_steer_estimated, resume_lean_estimated, checkpoint_restore_estimated,
	// verbosity_output_estimated): Python puts them between period_days and
	// repriced_to_session_mix. On the except branch it is the zero summary.
	Out pyx.JsonObj
	// Popped is _net_realized_savings' popped dict: name -> entry (nil for None), in pop order.
	Popped pyx.JsonObj
	Cutoff string
	Failed bool // the except branch: every estimator key is None
}

// dbSvCoreSavingsSummary is _get_savings_summary(days, since), memoized per build.
func dbSvCoreSavingsSummary(c *dbcore.DbCtx, days int64, since string) dbSvCoreSum {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	key := "db_sv_core.summary:" + strconv.FormatInt(days, 10) + ":" + since
	s := c.Memo(key, func() any { return dbSvCoreSummaryCompute(c, days, since) }).(dbSvCoreSum)
	s.Out = dbcore.DbCopy(s.Out).(pyx.JsonObj)
	s.Popped = dbcore.DbCopy(s.Popped).(pyx.JsonObj)
	return s
}

// dbSvCoreRow is one (event_type, events, tokens_saved, cost_saved_usd) aggregate, with
// `tok or 0` and `cost or 0.0` already applied.
type dbSvCoreRow struct {
	EventType string
	Events    int64
	Tokens    int64
	Cost      pyx.Num
}

// dbSvCorePopNames are the entries _net_realized_savings relocates out of the realized total.
var dbSvCorePopNames = []string{
	"setup_optimization", "mcp_cap", "hint_followed", "verbosity_steer", "resume_lean",
	"checkpoint_restore", "verbosity_steer_measured", "codemap_lookup", "keepwarm_estimated",
	"autocompact_window_estimated", "nudge_followed",
}

func dbSvCoreSummaryCompute(c *dbcore.DbCtx, days int64, since string) dbSvCoreSum {
	// autocompact_advice.refresh_if_allowed only runs inside dashboard-server.py.
	db := dbSvCoreDB(c)
	dbSvEstNudgeResolve(c) // nudge_followthrough.resolve(facade, conn): db_sv_est_nudge_windows.go
	cutoff := since
	if cutoff == "" {
		cutoff = DbSvCoreCutoffISO(c, days)
	}
	zero := dbSvCoreSum{Cutoff: cutoff, Failed: true, Popped: pyx.JsonObj{}, Out: pyx.JsonObj{
		{K: "total_tokens", V: int64(0)}, {K: "total_cost_usd", V: 0.0}, {K: "total_events", V: int64(0)},
		{K: "by_category", V: pyx.JsonObj{}}, {K: "daily_avg_usd", V: 0.0}, {K: "period_days", V: days},
		{K: "repriced_to_session_mix", V: false}, {K: "reprice_detail", V: nil},
	}}
	var rows []dbSvCoreRow
	var rep dbcore.DbPricingReprice
	if dbSvCoreTry(func() {
		rows = dbSvCoreSavingsRows(db, cutoff)
		rep = dbcore.DbPricingSessionModelReprice(c, db, cutoff, nil, false)
	}) {
		return zero
	}
	var deltas []dbcore.DbPricingRepriceDelta
	for _, d := range rep.Deltas {
		if d.EventType != "nudge_followed" && d.EventType != "autocompact_window_estimated" {
			deltas = append(deltas, d)
		}
	}
	net := dbSvCoreNetRealized(rows, deltas)

	daily := pyx.Fl(0.0)
	if days > 0 {
		daily = pyx.DivN(pyx.Fl(net.TotalCost), pyx.I(days))
	}
	labels := pyx.JsonObj{}
	for _, kv := range net.ByCategory {
		labels = append(labels, pyx.JsonKV{K: kv.K, V: DbSvCoreLabel(kv.K)})
	}
	unpriced := int64(0)
	if rep.HasUnpriced {
		unpriced = pyx.Round0(rep.Unpriced)
	}
	usd := make([]pyx.Num, len(deltas))
	for i, d := range deltas {
		usd[i] = pyx.Fl(d.USD)
	}
	out := pyx.JsonObj{
		{K: "total_tokens", V: net.TotalTokens},
		{K: "total_cost_usd", V: pyx.RoundN(pyx.Fl(net.TotalCost), 4).F},
		{K: "total_events", V: net.TotalEvents},
		{K: "by_category", V: net.ByCategory},
		{K: "category_labels", V: labels},
		{K: "daily_avg_usd", V: pyx.RoundN(daily, 4).F},
		{K: "period_days", V: days},
		{K: "repriced_to_session_mix", V: net.Repriced},
		{K: "reprice_detail", V: pyx.JsonObj{
			{K: "repriced_tokens", V: rep.Repriced},
			{K: "unmeasured_tokens", V: rep.Unmeasured},
			{K: "unpriced_tokens", V: unpriced},
			{K: "delta_usd", V: pyx.RoundN(pyx.SumN(usd...), 4).Value()},
			{K: "basis", V: "session_log.model_usage_json token-weighted mix"},
		}},
	}
	return dbSvCoreSum{Out: dbSvCoreApplyRoundTrip(out), Popped: net.Popped, Cutoff: cutoff}
}

// dbSvCoreSavingsRows is the summary's savings_events aggregate (counted view, re-expand
// split when the table has a detail column). A sqlite3 error is thrown.
func dbSvCoreSavingsRows(db *platform.SqlDB, cutoff string) []dbSvCoreRow {
	table := store.ColCountedTable(db, "savings_events")
	cols, err := dbcore.DbPricingColumns(db, table)
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	expr := "event_type"
	if cols["detail"] {
		expr = dbcore.DbPricingReexpandType("")
	}
	res, err := db.Query("SELECT "+expr+", "+
		"SUM(CASE WHEN event_type = 'checkpoint_restore' AND COALESCE(tokens_saved, 0) <= 0 THEN 0 ELSE 1 END) as cnt, "+
		"SUM(tokens_saved) as tok, SUM(cost_saved_usd) as cost "+
		"FROM "+table+" WHERE timestamp >= ? GROUP BY 1 ORDER BY tok DESC", cutoff)
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	out := make([]dbSvCoreRow, 0, len(res))
	for _, r := range res {
		et, ok := dbcore.DbPricingSQLText(r[0], "savings_event_type")
		if !ok {
			pyx.PtQFail("db_sv_core_event_type_null") // a None dict key: not reproduced
		}
		cnt, isInt := r[1].(int64)
		if !isInt {
			pyx.PtQFail("db_sv_core_event_count_type")
		}
		row := dbSvCoreRow{EventType: et, Events: cnt, Cost: pyx.Fl(0.0)}
		switch x := r[2].(type) {
		case nil:
		case int64:
			row.Tokens = x
		default:
			pyx.PtQFail("db_sv_core_tokens_not_int") // REAL tokens_saved: float totals not reproduced
		}
		switch x := r[3].(type) {
		case nil:
		case int64:
			if x != 0 {
				row.Cost = pyx.I(x)
			}
		case float64:
			if x != 0 {
				row.Cost = pyx.Fl(x)
			}
		default:
			pyx.PtQFail("db_sv_core_cost_type")
		}
		out = append(out, row)
	}
	return out
}

// ---- _net_realized_savings -----------------------------------------------------------------

// dbSvCoreNet is the (by_category, total_tokens, total_cost, total_events, popped,
// repriced_to_session_mix) tuple of _net_realized_savings.
type dbSvCoreNet struct {
	ByCategory  pyx.JsonObj
	TotalTokens int64
	TotalCost   float64
	TotalEvents int64
	Popped      pyx.JsonObj
	Repriced    bool
}

// dbSvCoreNetRealized mirrors savings._net_realized_savings(rows, reprice_deltas); deltas are
// the reprice dict's (event_type, usd) items in order (by_day off).
func dbSvCoreNetRealized(rows []dbSvCoreRow, deltas []dbcore.DbPricingRepriceDelta) dbSvCoreNet {
	byCat := pyx.JsonObj{}
	tt, te := int64(0), int64(0)
	tc := pyx.Fl(0.0)
	for _, r := range rows {
		byCat = quality.JsonObjSet(byCat, r.EventType, pyx.JsonObj{
			{K: "events", V: r.Events}, {K: "tokens_saved", V: r.Tokens}, {K: "cost_saved_usd", V: pyx.RoundN(r.Cost, 4).Value()},
		})
		tt = pyx.AddN(pyx.I(tt), pyx.I(r.Tokens)).I
		tc = pyx.AddN(tc, r.Cost)
		te = pyx.AddN(pyx.I(te), pyx.I(r.Events)).I
	}
	total := tc.F

	repriced := false
	for _, d := range deltas {
		v, ok := pyx.JsonObjGet(byCat, d.EventType)
		if !ok || !pyx.PtQTruthy(v) {
			continue
		}
		cur := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
		byCat = quality.JsonObjSet(byCat, d.EventType, quality.JsonObjSet(v.(pyx.JsonObj), "cost_saved_usd", pyx.RoundN(pyx.Fl(float64(cur+d.USD)), 4).F))
		total = float64(total + d.USD)
		repriced = true
	}

	popped := pyx.JsonObj{}
	for _, name := range dbSvCorePopNames {
		v, ok := pyx.JsonObjGet(byCat, name)
		if ok {
			byCat = dbSvCoreDel(byCat, name)
		}
		popped = append(popped, pyx.JsonKV{K: name, V: v})
		if ok && pyx.PtQTruthy(v) {
			tt = pyx.SubN(pyx.I(tt), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", nil)))).I
			total = float64(total - dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", nil)))
			te = pyx.SubN(pyx.I(te), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "events", nil)))).I
		}
	}

	// Bash archive expansions reverse Bash output savings, not MCP replacements.
	if v, ok := pyx.JsonObjGet(byCat, "bash_archive_reexpand"); ok && pyx.PtQTruthy(v) {
		bt := dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", nil))
		bc := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", nil))
		tt = pyx.SubN(pyx.I(tt), pyx.MulN(pyx.I(2), pyx.I(bt))).I
		total = float64(total - float64(2*bc))
		te = pyx.SubN(pyx.I(te), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "events", nil)))).I
		e := quality.JsonObjSet(v.(pyx.JsonObj), "tokens_saved", pyx.SubN(pyx.I(0), pyx.I(bt)).I)
		byCat = quality.JsonObjSet(byCat, "bash_archive_reexpand", quality.JsonObjSet(e, "cost_saved_usd", -bc))
	}

	for _, p := range [][2]string{{"tool_archive_reexpand", "tool_archive"}, {"delta_read_reread", "delta_read"}} {
		at, ac, ae := dbSvCoreNetPositiveDebit(&byCat, p[0], p[1])
		tt = pyx.AddN(pyx.I(tt), pyx.I(at)).I
		total = float64(total + ac)
		te = pyx.AddN(pyx.I(te), pyx.I(ae)).I
	}
	return dbSvCoreNet{ByCategory: byCat, TotalTokens: tt, TotalCost: total, TotalEvents: te,
		Popped: popped, Repriced: repriced}
}

// dbSvCoreNetPositiveDebit mirrors limit_units.net_positive_debit(by_category, debit, credit).
func dbSvCoreNetPositiveDebit(byCat *pyx.JsonObj, debitKey, creditKey string) (int64, float64, int64) {
	v, ok := pyx.JsonObjGet(*byCat, debitKey)
	if ok {
		*byCat = dbSvCoreDel(*byCat, debitKey)
	}
	if !ok || !pyx.PtQTruthy(v) {
		return 0, 0.0, 0
	}
	dTok := dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", int64(0)))
	dCost := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
	dEvents := dbcore.DbPricingPyInt(dbSvCoreDictGet(v, "events", int64(0)))
	cv, has := pyx.JsonObjGet(*byCat, creditKey)
	if !has {
		cv = pyx.JsonObj{{K: "events", V: int64(0)}, {K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}}
		*byCat = append(*byCat, pyx.JsonKV{K: creditKey, V: cv})
	}
	cTok := dbcore.DbPricingPyInt(dbSvCoreDictGet(cv, "tokens_saved", int64(0)))
	cCost := dbSvCoreFloatOr0(dbSvCoreDictGet(cv, "cost_saved_usd", 0.0))
	credit := quality.JsonObjSet(cv.(pyx.JsonObj), "tokens_saved", pyx.SubN(pyx.I(cTok), pyx.I(dTok)).I)
	credit = quality.JsonObjSet(credit, "cost_saved_usd", pyx.RoundN(pyx.Fl(float64(cCost-dCost)), 4).F)
	*byCat = quality.JsonObjSet(*byCat, creditKey, credit)
	return pyx.MulN(pyx.I(-2), pyx.I(dTok)).I, float64(-2 * dCost), pyx.SubN(pyx.I(0), pyx.I(dEvents)).I
}

// ---- limit_units.apply_round_trip_and_feature_net ------------------------------------------

type dbSvCoreRT struct {
	tok int64
	usd float64
}

// dbSvCoreApplyRoundTrip mirrors limit_units.apply_round_trip_and_feature_net(summary,
// counted=None, labels=_SAVINGS_CATEGORY_LABELS, conn=None) and returns the summary.
func dbSvCoreApplyRoundTrip(summary pyx.JsonObj) pyx.JsonObj {
	byCat, isObj := pyx.PtQGet(summary, "by_category", nil).(pyx.JsonObj)
	if !isObj {
		byCat = pyx.JsonObj{}
	}
	rtV, hasRT := pyx.JsonObjGet(byCat, "expand_round_trip")
	if hasRT {
		byCat = dbSvCoreDel(byCat, "expand_round_trip")
	}
	rtUnknown := int64(0)
	var rtKeys []string
	rtBy := map[string]dbSvCoreRT{}
	if hasRT && pyx.PtQTruthy(rtV) {
		rtTok := dbcore.DbPricingPyInt(dbSvCoreDictGet(rtV, "tokens_saved", nil))
		rtCost := dbSvCoreFloatOr0(dbSvCoreDictGet(rtV, "cost_saved_usd", nil))
		if rtTok > 0 {
			rtBy["tool_archive"] = dbSvCoreRT{rtTok, rtCost}
			rtKeys = append(rtKeys, "tool_archive")
		} else {
			rtUnknown = pyx.AddN(pyx.I(rtUnknown), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(rtV, "events", nil)))).I
		}
		rtEv := dbcore.DbPricingPyInt(dbSvCoreDictGet(rtV, "events", nil))
		tt := dbcore.DbPricingPyInt(pyx.PtQGet(summary, "total_tokens", nil))
		summary = quality.JsonObjSet(summary, "total_tokens", pyx.SubN(pyx.I(tt), pyx.MulN(pyx.I(2), pyx.I(rtTok))).I)
		tc := dbSvCoreFloatOr0(pyx.PtQGet(summary, "total_cost_usd", nil))
		summary = quality.JsonObjSet(summary, "total_cost_usd", pyx.RoundN(pyx.Fl(float64(tc-float64(2*rtCost))), 4).F)
		te := pyx.SubN(pyx.I(dbcore.DbPricingPyInt(pyx.PtQGet(summary, "total_events", nil))), pyx.I(rtEv))
		summary = quality.JsonObjSet(summary, "total_events", pyx.MaxN(pyx.I(0), te).I)
	}

	keys := make([]string, 0, len(byCat)+len(rtKeys))
	for _, kv := range byCat {
		keys = append(keys, kv.K)
	}
	for _, k := range rtKeys {
		if _, in := pyx.JsonObjGet(byCat, k); !in {
			keys = append(keys, k)
		}
	}
	featureNet := pyx.JsonObj{}
	rr := 0.0 // repeat-read usd: counted=None
	for _, feat := range keys {
		ev, inCat := pyx.JsonObjGet(byCat, feat)
		entry := pyx.JsonObj{}
		if pyx.PtQTruthy(ev) {
			e, isObj := ev.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("db_sv_core_entry_not_a_dict")
			}
			entry = e
		}
		fwTok := dbcore.DbPricingPyInt(pyx.PtQGet(entry, "tokens_saved", nil))
		fwUSD := dbSvCoreFloatOr0(pyx.PtQGet(entry, "cost_saved_usd", nil))
		rt := rtBy[feat]
		if rt.tok != 0 && inCat {
			entry = quality.JsonObjSet(entry, "tokens_saved", pyx.SubN(pyx.I(fwTok), pyx.I(rt.tok)).I)
			entry = quality.JsonObjSet(entry, "cost_saved_usd", pyx.RoundN(pyx.Fl(float64(fwUSD-rt.usd)), 4).F)
			byCat = quality.JsonObjSet(byCat, feat, entry)
		}
		label, known := DbSvCoreLabels[feat]
		if !known {
			label = dbSvCoreTitle(feat)
		}
		featureNet = append(featureNet, pyx.JsonKV{K: feat, V: pyx.JsonObj{
			{K: "label", V: label},
			{K: "first_write_tokens", V: fwTok},
			{K: "repeat_read_tokens", V: int64(0)},
			{K: "round_trip_tokens", V: rt.tok},
			{K: "net_tokens", V: pyx.SubN(pyx.I(fwTok), pyx.I(rt.tok)).I},
			{K: "first_write_usd", V: pyx.RoundN(pyx.Fl(fwUSD), 4).F},
			{K: "repeat_read_usd", V: pyx.RoundN(pyx.Fl(rr), 4).F},
			{K: "round_trip_usd", V: pyx.RoundN(pyx.Fl(rt.usd), 4).F},
			{K: "net_usd", V: pyx.RoundN(pyx.Fl(float64(float64(fwUSD+rr)-rt.usd)), 4).F},
		}})
	}
	summary = quality.JsonObjSet(summary, "by_category", byCat)
	summary = quality.JsonObjSet(summary, "feature_net", featureNet)
	summary = quality.JsonObjSet(summary, "round_trip_unknown", rtUnknown)
	toks := make([]pyx.Num, 0, len(rtKeys))
	usds := make([]pyx.Num, 0, len(rtKeys))
	for _, k := range rtKeys {
		toks = append(toks, pyx.I(rtBy[k].tok))
		usds = append(usds, pyx.Fl(rtBy[k].usd))
	}
	summary = quality.JsonObjSet(summary, "expand_round_trip_tokens", pyx.SumN(toks...).Value())
	return quality.JsonObjSet(summary, "expand_round_trip_usd", pyx.RoundN(pyx.SumN(usds...), 4).Value())
}

// dbSvCoreTitle is feat.replace("_", " ").title() for the label of an unknown category.
func dbSvCoreTitle(feat string) string {
	return dbCoachTitle(strings.ReplaceAll(feat, "_", " "))
}
