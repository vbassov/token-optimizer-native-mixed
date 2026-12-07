//go:build windows

package main

// db_sv_core_summary_windows.go: _get_savings_summary / _savings_summary_uncached,
// _net_realized_savings and limit_units' netting rules (see db_sv_core_windows.go).

import "strconv"

// dbSvCoreSum is _savings_summary_uncached(days, since) for the savings-core unit and the
// units after it.
type dbSvCoreSum struct {
	// Out is the summary dict without the estimator keys (one_time_setup, keepwarm_estimated,
	// autocompact_window_estimated, mod_fresh_estimated, mod_compaction_actions,
	// hint_followed_estimated, nudge_followed, codemap_lookup_estimated,
	// verbosity_steer_estimated, resume_lean_estimated, checkpoint_restore_estimated,
	// verbosity_output_estimated): Python puts them between period_days and
	// repriced_to_session_mix. On the except branch it is the zero summary.
	Out pyObj
	// Popped is _net_realized_savings' popped dict: name -> entry (nil for None), in pop order.
	Popped pyObj
	Cutoff string
	Failed bool // the except branch: every estimator key is None
}

// dbSvCoreSavingsSummary is _get_savings_summary(days, since), memoized per build.
func dbSvCoreSavingsSummary(c *dbCtx, days int64, since string) dbSvCoreSum {
	defer dbSvCoreGuard()
	key := "db_sv_core.summary:" + strconv.FormatInt(days, 10) + ":" + since
	s := c.Memo(key, func() any { return dbSvCoreSummaryCompute(c, days, since) }).(dbSvCoreSum)
	s.Out = dbCopy(s.Out).(pyObj)
	s.Popped = dbCopy(s.Popped).(pyObj)
	return s
}

// dbSvCoreRow is one (event_type, events, tokens_saved, cost_saved_usd) aggregate, with
// `tok or 0` and `cost or 0.0` already applied.
type dbSvCoreRow struct {
	EventType string
	Events    int64
	Tokens    int64
	Cost      pyNum
}

// dbSvCorePopNames are the entries _net_realized_savings relocates out of the realized total.
var dbSvCorePopNames = []string{
	"setup_optimization", "mcp_cap", "hint_followed", "verbosity_steer", "resume_lean",
	"checkpoint_restore", "verbosity_steer_measured", "codemap_lookup", "keepwarm_estimated",
	"autocompact_window_estimated", "nudge_followed",
}

func dbSvCoreSummaryCompute(c *dbCtx, days int64, since string) dbSvCoreSum {
	// autocompact_advice.refresh_if_allowed only runs inside dashboard-server.py.
	db := dbSvCoreDB(c)
	dbSvEstNudgeResolve(c) // nudge_followthrough.resolve(facade, conn): db_sv_est_nudge_windows.go
	cutoff := since
	if cutoff == "" {
		cutoff = dbSvCoreCutoffISO(c, days)
	}
	zero := dbSvCoreSum{Cutoff: cutoff, Failed: true, Popped: pyObj{}, Out: pyObj{
		{"total_tokens", int64(0)}, {"total_cost_usd", 0.0}, {"total_events", int64(0)},
		{"by_category", pyObj{}}, {"daily_avg_usd", 0.0}, {"period_days", days},
		{"repriced_to_session_mix", false}, {"reprice_detail", nil},
	}}
	var rows []dbSvCoreRow
	var rep dbPricingReprice
	if dbSvCoreTry(func() {
		rows = dbSvCoreSavingsRows(db, cutoff)
		rep = dbPricingSessionModelReprice(c, db, cutoff, nil, false)
	}) {
		return zero
	}
	var deltas []dbPricingRepriceDelta
	for _, d := range rep.Deltas {
		if d.EventType != "nudge_followed" && d.EventType != "autocompact_window_estimated" {
			deltas = append(deltas, d)
		}
	}
	net := dbSvCoreNetRealized(rows, deltas)

	daily := pyFl(0.0)
	if days > 0 {
		daily = pyDivN(pyFl(net.TotalCost), pyI(days))
	}
	labels := pyObj{}
	for _, kv := range net.ByCategory {
		labels = append(labels, pyKV{kv.k, dbSvCoreLabel(kv.k)})
	}
	unpriced := int64(0)
	if rep.HasUnpriced {
		unpriced = pyRound0(rep.Unpriced)
	}
	usd := make([]pyNum, len(deltas))
	for i, d := range deltas {
		usd[i] = pyFl(d.USD)
	}
	out := pyObj{
		{"total_tokens", net.TotalTokens},
		{"total_cost_usd", pyRoundN(pyFl(net.TotalCost), 4).f},
		{"total_events", net.TotalEvents},
		{"by_category", net.ByCategory},
		{"category_labels", labels},
		{"daily_avg_usd", pyRoundN(daily, 4).f},
		{"period_days", days},
		{"repriced_to_session_mix", net.Repriced},
		{"reprice_detail", pyObj{
			{"repriced_tokens", rep.Repriced},
			{"unmeasured_tokens", rep.Unmeasured},
			{"unpriced_tokens", unpriced},
			{"delta_usd", pyRoundN(pySumN(usd...), 4).value()},
			{"basis", "session_log.model_usage_json token-weighted mix"},
		}},
	}
	return dbSvCoreSum{Out: dbSvCoreApplyRoundTrip(out), Popped: net.Popped, Cutoff: cutoff}
}

// dbSvCoreNudgeCheck hands off when nudge_followthrough.resolve has pending events to
// settle: it would book nudge_followed rows (and their cost) before the summary reads them.
func dbSvCoreNudgeCheck(db *pyDB) {
	rows, err := db.query("SELECT transcript_path FROM nudge_events WHERE status='pending' AND savings_event_id IS NULL")
	if err != nil {
		return // no table yet: _schema creates it empty
	}
	for _, r := range rows {
		if dbPricingSQLTruthy(r[0]) {
			ptQFail("db_sv_core_nudge_followthrough_pending")
		}
	}
}

// dbSvCoreSavingsRows is the summary's savings_events aggregate (counted view, re-expand
// split when the table has a detail column). A sqlite3 error is thrown.
func dbSvCoreSavingsRows(db *pyDB, cutoff string) []dbSvCoreRow {
	table := colCountedTable(db, "savings_events")
	cols, err := dbPricingColumns(db, table)
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	expr := "event_type"
	if cols["detail"] {
		expr = dbPricingReexpandType("")
	}
	res, err := db.query("SELECT "+expr+", "+
		"SUM(CASE WHEN event_type = 'checkpoint_restore' AND COALESCE(tokens_saved, 0) <= 0 THEN 0 ELSE 1 END) as cnt, "+
		"SUM(tokens_saved) as tok, SUM(cost_saved_usd) as cost "+
		"FROM "+table+" WHERE timestamp >= ? GROUP BY 1 ORDER BY tok DESC", cutoff)
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	out := make([]dbSvCoreRow, 0, len(res))
	for _, r := range res {
		et, ok := dbPricingSQLText(r[0], "savings_event_type")
		if !ok {
			ptQFail("db_sv_core_event_type_null") // a None dict key: not reproduced
		}
		cnt, isInt := r[1].(int64)
		if !isInt {
			ptQFail("db_sv_core_event_count_type")
		}
		row := dbSvCoreRow{EventType: et, Events: cnt, Cost: pyFl(0.0)}
		switch x := r[2].(type) {
		case nil:
		case int64:
			row.Tokens = x
		default:
			ptQFail("db_sv_core_tokens_not_int") // REAL tokens_saved: float totals not reproduced
		}
		switch x := r[3].(type) {
		case nil:
		case int64:
			if x != 0 {
				row.Cost = pyI(x)
			}
		case float64:
			if x != 0 {
				row.Cost = pyFl(x)
			}
		default:
			ptQFail("db_sv_core_cost_type")
		}
		out = append(out, row)
	}
	return out
}

// ---- _net_realized_savings -----------------------------------------------------------------

// dbSvCoreNet is the (by_category, total_tokens, total_cost, total_events, popped,
// repriced_to_session_mix) tuple of _net_realized_savings.
type dbSvCoreNet struct {
	ByCategory  pyObj
	TotalTokens int64
	TotalCost   float64
	TotalEvents int64
	Popped      pyObj
	Repriced    bool
}

// dbSvCoreNetRealized mirrors savings._net_realized_savings(rows, reprice_deltas); deltas are
// the reprice dict's (event_type, usd) items in order (by_day off).
func dbSvCoreNetRealized(rows []dbSvCoreRow, deltas []dbPricingRepriceDelta) dbSvCoreNet {
	byCat := pyObj{}
	tt, te := int64(0), int64(0)
	tc := pyFl(0.0)
	for _, r := range rows {
		byCat = pyObjSet(byCat, r.EventType, pyObj{
			{"events", r.Events}, {"tokens_saved", r.Tokens}, {"cost_saved_usd", pyRoundN(r.Cost, 4).value()},
		})
		tt = pyAddN(pyI(tt), pyI(r.Tokens)).i
		tc = pyAddN(tc, r.Cost)
		te = pyAddN(pyI(te), pyI(r.Events)).i
	}
	total := tc.f

	repriced := false
	for _, d := range deltas {
		v, ok := pyObjGet(byCat, d.EventType)
		if !ok || !ptQTruthy(v) {
			continue
		}
		cur := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
		byCat = pyObjSet(byCat, d.EventType, pyObjSet(v.(pyObj), "cost_saved_usd", pyRoundN(pyFl(float64(cur+d.USD)), 4).f))
		total = float64(total + d.USD)
		repriced = true
	}

	popped := pyObj{}
	for _, name := range dbSvCorePopNames {
		v, ok := pyObjGet(byCat, name)
		if ok {
			byCat = dbSvCoreDel(byCat, name)
		}
		popped = append(popped, pyKV{name, v})
		if ok && ptQTruthy(v) {
			tt = pySubN(pyI(tt), pyI(dbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", nil)))).i
			total = float64(total - dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", nil)))
			te = pySubN(pyI(te), pyI(dbPricingPyInt(dbSvCoreDictGet(v, "events", nil)))).i
		}
	}

	// Bash archive expansions reverse Bash output savings, not MCP replacements.
	if v, ok := pyObjGet(byCat, "bash_archive_reexpand"); ok && ptQTruthy(v) {
		bt := dbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", nil))
		bc := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", nil))
		tt = pySubN(pyI(tt), pyMulN(pyI(2), pyI(bt))).i
		total = float64(total - float64(2*bc))
		te = pySubN(pyI(te), pyI(dbPricingPyInt(dbSvCoreDictGet(v, "events", nil)))).i
		e := pyObjSet(v.(pyObj), "tokens_saved", pySubN(pyI(0), pyI(bt)).i)
		byCat = pyObjSet(byCat, "bash_archive_reexpand", pyObjSet(e, "cost_saved_usd", -bc))
	}

	for _, p := range [][2]string{{"tool_archive_reexpand", "tool_archive"}, {"delta_read_reread", "delta_read"}} {
		at, ac, ae := dbSvCoreNetPositiveDebit(&byCat, p[0], p[1])
		tt = pyAddN(pyI(tt), pyI(at)).i
		total = float64(total + ac)
		te = pyAddN(pyI(te), pyI(ae)).i
	}
	return dbSvCoreNet{ByCategory: byCat, TotalTokens: tt, TotalCost: total, TotalEvents: te,
		Popped: popped, Repriced: repriced}
}

// dbSvCoreNetPositiveDebit mirrors limit_units.net_positive_debit(by_category, debit, credit).
func dbSvCoreNetPositiveDebit(byCat *pyObj, debitKey, creditKey string) (int64, float64, int64) {
	v, ok := pyObjGet(*byCat, debitKey)
	if ok {
		*byCat = dbSvCoreDel(*byCat, debitKey)
	}
	if !ok || !ptQTruthy(v) {
		return 0, 0.0, 0
	}
	dTok := dbPricingPyInt(dbSvCoreDictGet(v, "tokens_saved", int64(0)))
	dCost := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
	dEvents := dbPricingPyInt(dbSvCoreDictGet(v, "events", int64(0)))
	cv, has := pyObjGet(*byCat, creditKey)
	if !has {
		cv = pyObj{{"events", int64(0)}, {"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}}
		*byCat = append(*byCat, pyKV{creditKey, cv})
	}
	cTok := dbPricingPyInt(dbSvCoreDictGet(cv, "tokens_saved", int64(0)))
	cCost := dbSvCoreFloatOr0(dbSvCoreDictGet(cv, "cost_saved_usd", 0.0))
	credit := pyObjSet(cv.(pyObj), "tokens_saved", pySubN(pyI(cTok), pyI(dTok)).i)
	credit = pyObjSet(credit, "cost_saved_usd", pyRoundN(pyFl(float64(cCost-dCost)), 4).f)
	*byCat = pyObjSet(*byCat, creditKey, credit)
	return pyMulN(pyI(-2), pyI(dTok)).i, float64(-2 * dCost), pySubN(pyI(0), pyI(dEvents)).i
}

// ---- limit_units.apply_round_trip_and_feature_net ------------------------------------------

type dbSvCoreRT struct {
	tok int64
	usd float64
}

// dbSvCoreApplyRoundTrip mirrors limit_units.apply_round_trip_and_feature_net(summary,
// counted=None, labels=_SAVINGS_CATEGORY_LABELS, conn=None) and returns the summary.
func dbSvCoreApplyRoundTrip(summary pyObj) pyObj {
	byCat, isObj := ptQGet(summary, "by_category", nil).(pyObj)
	if !isObj {
		byCat = pyObj{}
	}
	rtV, hasRT := pyObjGet(byCat, "expand_round_trip")
	if hasRT {
		byCat = dbSvCoreDel(byCat, "expand_round_trip")
	}
	rtUnknown := int64(0)
	var rtKeys []string
	rtBy := map[string]dbSvCoreRT{}
	if hasRT && ptQTruthy(rtV) {
		rtTok := dbPricingPyInt(dbSvCoreDictGet(rtV, "tokens_saved", nil))
		rtCost := dbSvCoreFloatOr0(dbSvCoreDictGet(rtV, "cost_saved_usd", nil))
		if rtTok > 0 {
			rtBy["tool_archive"] = dbSvCoreRT{rtTok, rtCost}
			rtKeys = append(rtKeys, "tool_archive")
		} else {
			rtUnknown = pyAddN(pyI(rtUnknown), pyI(dbPricingPyInt(dbSvCoreDictGet(rtV, "events", nil)))).i
		}
		rtEv := dbPricingPyInt(dbSvCoreDictGet(rtV, "events", nil))
		tt := dbPricingPyInt(ptQGet(summary, "total_tokens", nil))
		summary = pyObjSet(summary, "total_tokens", pySubN(pyI(tt), pyMulN(pyI(2), pyI(rtTok))).i)
		tc := dbSvCoreFloatOr0(ptQGet(summary, "total_cost_usd", nil))
		summary = pyObjSet(summary, "total_cost_usd", pyRoundN(pyFl(float64(tc-float64(2*rtCost))), 4).f)
		te := pySubN(pyI(dbPricingPyInt(ptQGet(summary, "total_events", nil))), pyI(rtEv))
		summary = pyObjSet(summary, "total_events", pyMaxN(pyI(0), te).i)
	}

	keys := make([]string, 0, len(byCat)+len(rtKeys))
	for _, kv := range byCat {
		keys = append(keys, kv.k)
	}
	for _, k := range rtKeys {
		if _, in := pyObjGet(byCat, k); !in {
			keys = append(keys, k)
		}
	}
	featureNet := pyObj{}
	rr := 0.0 // repeat-read usd: counted=None
	for _, feat := range keys {
		ev, inCat := pyObjGet(byCat, feat)
		entry := pyObj{}
		if ptQTruthy(ev) {
			e, isObj := ev.(pyObj)
			if !isObj {
				ptQFail("db_sv_core_entry_not_a_dict")
			}
			entry = e
		}
		fwTok := dbPricingPyInt(ptQGet(entry, "tokens_saved", nil))
		fwUSD := dbSvCoreFloatOr0(ptQGet(entry, "cost_saved_usd", nil))
		rt := rtBy[feat]
		if rt.tok != 0 && inCat {
			entry = pyObjSet(entry, "tokens_saved", pySubN(pyI(fwTok), pyI(rt.tok)).i)
			entry = pyObjSet(entry, "cost_saved_usd", pyRoundN(pyFl(float64(fwUSD-rt.usd)), 4).f)
			byCat = pyObjSet(byCat, feat, entry)
		}
		label, known := dbSvCoreLabels[feat]
		if !known {
			label = dbSvCoreTitle(feat)
		}
		featureNet = append(featureNet, pyKV{feat, pyObj{
			{"label", label},
			{"first_write_tokens", fwTok},
			{"repeat_read_tokens", int64(0)},
			{"round_trip_tokens", rt.tok},
			{"net_tokens", pySubN(pyI(fwTok), pyI(rt.tok)).i},
			{"first_write_usd", pyRoundN(pyFl(fwUSD), 4).f},
			{"repeat_read_usd", pyRoundN(pyFl(rr), 4).f},
			{"round_trip_usd", pyRoundN(pyFl(rt.usd), 4).f},
			{"net_usd", pyRoundN(pyFl(float64(float64(fwUSD+rr)-rt.usd)), 4).f},
		}})
	}
	summary = pyObjSet(summary, "by_category", byCat)
	summary = pyObjSet(summary, "feature_net", featureNet)
	summary = pyObjSet(summary, "round_trip_unknown", rtUnknown)
	toks := make([]pyNum, 0, len(rtKeys))
	usds := make([]pyNum, 0, len(rtKeys))
	for _, k := range rtKeys {
		toks = append(toks, pyI(rtBy[k].tok))
		usds = append(usds, pyFl(rtBy[k].usd))
	}
	summary = pyObjSet(summary, "expand_round_trip_tokens", pySumN(toks...).value())
	return pyObjSet(summary, "expand_round_trip_usd", pyRoundN(pySumN(usds...), 4).value())
}

// dbSvCoreTitle is feat.replace("_", " ").title() for the label of an unknown category.
func dbSvCoreTitle(feat string) string {
	if !ptQASCII(feat) {
		ptQFail("db_sv_core_label_title_non_ascii")
	}
	b := []byte(feat)
	for i := range b {
		if b[i] == '_' {
			b[i] = ' '
		}
	}
	return dbCoachTitle(string(b))
}
