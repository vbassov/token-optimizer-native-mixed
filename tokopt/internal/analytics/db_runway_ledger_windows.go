//go:build windows

package analytics

// db_runway_ledger_windows.go: the 30-day ledger reads of the runway card (see
// db_runway_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	headline.input_traffic                                   dbRunwayInputTraffic
//	savings._runway_saved_tokens (include_estimated False),
//	  limit_units.net_delta_reread_tokens                    dbRunwaySavedTokens
//	runway_all_in.safe_extra_work / extra_work
//	  (estimated_only=True)                                  dbRunwaySafeExtraWork
//	limit_units.plan_limits_summary (summary=None, counted=None, default_model=None),
//	  limit_units.limit_units / model_card_ratios / _resolve_card  dbRunwayPlanLimits
//
// SQL errors and the int() / float() raises these lines reproduce are Python exceptions
// (dbcore.DbRunwayExc): the caller's except clause decides what they do.

import (
	"errors"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbRunwayTrafficBasis is input_traffic's basis.
const dbRunwayTrafficBasis = "dated input and output, including cache reads and writes"

// dbRunwayEstimatedTypes is measure._RUNWAY_ESTIMATED_EVENT_TYPES.
var dbRunwayEstimatedTypes = map[string]bool{
	"setup_optimization": true, "mcp_cap": true, "hint_followed": true, "resume_lean": true,
	"checkpoint_restore": true, "codemap_lookup": true,
}

// dbRunwayQuery is conn.execute(q, args).fetchall(); a sqlite3.Error is raised.
func dbRunwayQuery(db *platform.SqlDB, q string, args ...any) [][]any {
	rows, err := db.Query(q, args...)
	if err != nil {
		if store.ColDBErr(err) != nil {
			dbRunwayRaise("sqlite")
		}
		pyx.PtQFail("db_runway_query")
	}
	return rows
}

// dbRunwayColumns is {r[1] for r in conn.execute(f"PRAGMA table_info({table})")}.
func dbRunwayColumns(db *platform.SqlDB, table string) map[string]bool {
	cols, err := dbcore.DbPricingColumns(db, table)
	if err != nil {
		if store.ColDBErr(err) != nil {
			dbRunwayRaise("sqlite")
		}
		pyx.PtQFail("db_runway_columns")
	}
	return cols
}

// dbRunwayLoads is json.loads(v) for a SQL value; ok=false where it raises TypeError /
// ValueError (a number, None, bad JSON).
func dbRunwayLoads(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		out, err := pyx.JsonLoads(x)
		if err != nil {
			if errors.Is(err, pyx.ErrPyJSONDecode) {
				return nil, false
			}
			pyx.PtQFail("db_runway_json_unsure")
		}
		return out, true
	case []byte:
		pyx.PtQFail("db_runway_json_of_blob") // json.loads decodes bytes
	}
	return nil, false
}

// dbRunwayParentColumns are the parent usage column and the sidechain filter of
// extra_work / plan_limits_summary.
func dbRunwayParentColumns(db *platform.SqlDB) (string, string) {
	cols := dbRunwayColumns(db, "session_log")
	parent, side := "daily_usage_json", "1=1"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	if cols["is_sidechain"] {
		side = "COALESCE(is_sidechain,0)=0"
	}
	return parent, side
}

// ---- input_traffic / _runway_saved_tokens --------------------------------------------------

// dbRunwayTraffic is the part of input_traffic's dict the card reads.
type dbRunwayTraffic struct {
	tokens   int64
	complete bool
}

// dbRunwayLedger is runway_snapshot's first try block: (traffic, saved), ok=false where it
// returned None.
func dbRunwayLedger(c *dbcore.DbCtx) (tr dbRunwayTraffic, saved int64, ok bool) {
	caught := dbRunwayCatch(func() {
		db := dbSvCoreDB(c)
		cutoff := DbSvCoreCutoffISO(c, dbRunwayDays)
		today := DbSmallNaive(c).Format("2006-01-02")
		tr = dbRunwayInputTraffic(db, cutoff[:10], today)
		saved = dbRunwaySavedTokens(db, cutoff)
	})
	return tr, saved, !caught
}

// dbRunwayInputTraffic is headline.input_traffic(conn, start, end).
func dbRunwayInputTraffic(db *platform.SqlDB, start, end string) dbRunwayTraffic {
	cols := dbRunwayColumns(db, "session_log")
	parent, daily, side := "NULL", "NULL", "0"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	if cols["daily_usage_json"] {
		daily = "daily_usage_json"
	}
	if cols["is_sidechain"] {
		side = "COALESCE(is_sidechain,0)"
	}
	var total, missing, combined int64
	for _, r := range dbRunwayQuery(db, "SELECT "+parent+", "+daily+" FROM session_log WHERE "+side+"=0") {
		own, merged := r[0], r[1]
		src := own
		if own == nil {
			src = merged
			if !dbcore.DbPricingSQLTruthy(merged) {
				src = "null"
			}
		}
		v, ok := dbRunwayLoads(src)
		usage, isDict := v.(pyx.JsonObj)
		if !ok || !isDict {
			missing++
			continue
		}
		if own == nil && len(usage) > 0 {
			combined++
		}
		for _, day := range usage {
			models, isDict := day.V.(pyx.JsonObj)
			if !(start <= day.K && day.K <= end) || !isDict {
				continue
			}
			for _, b := range models {
				bucket, isDict := b.V.(pyx.JsonObj)
				if !isDict {
					continue
				}
				for _, k := range []string{"fresh_input", "cache_create", "cache_read", "output"} {
					dbCountedAdd(&total, max(0, dbSvStoryNumber(dbRunwayGet(bucket, k))))
				}
			}
		}
	}
	return dbRunwayTraffic{tokens: total, complete: missing == 0 && combined == 0}
}

// dbRunwayEventTotal is one by_event entry (key: an event_type str, or nil for NULL).
type dbRunwayEventTotal struct {
	k any
	v int64
}

// dbRunwaySavedTokens is _runway_saved_tokens(conn, cutoff).
func dbRunwaySavedTokens(db *platform.SqlDB, cutoff string) int64 {
	table := store.ColCountedTable(db, "savings_events")
	expr := dbcore.DbPricingReexpandType("")
	if !dbRunwayColumns(db, table)["detail"] {
		expr = "event_type"
	}
	var byEvent []dbRunwayEventTotal
	for _, r := range dbRunwayQuery(db, "SELECT "+expr+", COALESCE(SUM(tokens_saved),0) FROM "+table+
		" WHERE timestamp >= ? AND event_type != 'verbosity_steer' GROUP BY 1", cutoff) {
		switch k := r[0].(type) {
		case nil:
		case string:
			if dbRunwayEstimatedTypes[k] {
				continue
			}
		default:
			pyx.PtQFail("db_runway_event_type_not_text")
		}
		byEvent = append(byEvent, dbRunwayEventTotal{r[0], dbRunwayIntOr0(r[1])})
	}
	find := func(k string) int {
		for i := range byEvent {
			if byEvent[i].k == any(k) {
				return i
			}
		}
		return -1
	}
	pop := func(k string) int64 {
		i := find(k)
		if i < 0 {
			return 0
		}
		v := byEvent[i].v
		byEvent = append(byEvent[:i:i], byEvent[i+1:]...)
		return v
	}
	sub := func(k string, n int64) { // by_event[k] = by_event.get(k, 0) - n
		if i := find(k); i >= 0 {
			byEvent[i].v = pyx.SubN(pyx.I(byEvent[i].v), pyx.I(n)).I
			return
		}
		byEvent = append(byEvent, dbRunwayEventTotal{k, pyx.SubN(pyx.I(0), pyx.I(n)).I})
	}
	reexpanded := pop("tool_archive_reexpand")
	deltaReread := pop("delta_read_reread")
	if i := find("bash_archive_reexpand"); i >= 0 {
		byEvent[i].v = pyx.MulN(pyx.I(byEvent[i].v), pyx.I(-1)).I
	}
	if reexpanded != 0 {
		sub("tool_archive", reexpanded)
	}
	if deltaReread != 0 {
		sub("delta_read", deltaReread)
	}
	var saved int64
	for _, e := range byEvent {
		dbCountedAdd(&saved, e.v)
	}

	ceTable := store.ColCountedTable(db, "compression_events")
	if !dbRunwayColumns(db, ceTable)["feature"] {
		rows := dbRunwayQuery(db, "SELECT COALESCE(SUM(original_tokens-compressed_tokens),0) FROM "+ceTable+
			" WHERE timestamp >= ? AND (tier IS NULL OR tier = 'measured')", cutoff)
		if len(rows) == 0 || len(rows[0]) == 0 {
			pyx.PtQFail("db_runway_compressed_total_row")
		}
		return pyx.AddN(pyx.I(saved), pyx.I(dbRunwayIntOr0(rows[0][0]))).I
	}
	type featureTotal struct {
		k any
		v any
	}
	var compressed []featureTotal // dict(rows): GROUP BY feature gives distinct keys
	for _, r := range dbRunwayQuery(db, "SELECT feature, COALESCE(SUM(original_tokens-compressed_tokens),0) FROM "+
		ceTable+" WHERE timestamp >= ? AND (tier IS NULL OR tier = 'measured') GROUP BY feature", cutoff) {
		switch r[0].(type) {
		case nil, string, int64, float64:
		default:
			pyx.PtQFail("db_runway_feature_type")
		}
		compressed = append(compressed, featureTotal{r[0], r[1]})
	}
	// limit_units.net_delta_reread_tokens
	var debitV any = int64(0)
	for i := range compressed {
		if compressed[i].k == any("delta_read_reread") {
			debitV = compressed[i].v
			compressed = append(compressed[:i:i], compressed[i+1:]...)
			break
		}
	}
	if debit := dbRunwayIntOr0(debitV); debit != 0 {
		idx := -1
		var cur any = int64(0)
		for i := range compressed {
			if compressed[i].k == any("delta_read") {
				idx, cur = i, compressed[i].v
			}
		}
		n := pyx.AddN(pyx.I(dbRunwayIntOr0(cur)), pyx.I(debit)).I
		if idx >= 0 {
			compressed[idx].v = n
		} else {
			compressed = append(compressed, featureTotal{"delta_read", n})
		}
	}
	for _, f := range compressed {
		name, isStr := f.k.(string)
		if isStr && DbSvCoreV5[name] && find(name) < 0 {
			dbCountedAdd(&saved, dbRunwayIntOr0(f.v))
		}
	}
	return saved
}

// ---- runway_all_in.safe_extra_work ---------------------------------------------------------

// dbRunwaySafeExtraWork is safe_extra_work(facade, conn, 30): a float64, or nil for None
// (no priced usage, or any exception).
func dbRunwaySafeExtraWork(c *dbcore.DbCtx) (out any) {
	if dbRunwayCatch(func() { out = dbRunwayExtraWork(c) }) {
		return nil
	}
	return out
}

func dbRunwayExtraWork(c *dbcore.DbCtx) any {
	summary := dbRunwayMergedSummary(c)
	db := dbSvCoreDB(c)
	cutoff := dbSvCoreCutoffDate(c, dbRunwayDays)
	today := DbSmallNaive(c).Format("2006-01-02")
	parent, side := dbRunwayParentColumns(db)
	actual := 0.0
	for _, r := range dbRunwayQuery(db, "SELECT "+parent+" FROM session_log WHERE "+side) {
		src := r[0]
		if !dbcore.DbPricingSQLTruthy(src) {
			src = "{}"
		}
		v, ok := dbRunwayLoads(src)
		daily, isDict := v.(pyx.JsonObj)
		if !ok || !isDict {
			continue // TypeError / ValueError, or .items() on a non-dict (AttributeError)
		}
		actual = dbRunwayRowCost(c, daily, cutoff, today, actual)
	}
	if actual <= 0 {
		return nil
	}
	counted := DbCountedSummary(c, dbRunwayDays, true)
	DbCountedApplyOneshotPricing(summary, counted) // the estimates read no oneshot_pricing
	comps := DbSvStoryAction(summary, counted)
	var items []pyx.Num
	for _, kv := range dbSvStoryDict(dbRunwayGet(comps, "estimates_usd")) {
		if kv.K == "hint_followed" || kv.K == "resume_lean_verified" {
			continue
		}
		f, isF := kv.V.(float64)
		if !isF {
			pyx.PtQFail("db_runway_estimate_not_a_float")
		}
		items = append(items, pyx.Fl(f)) // float(value or 0) of a float is the float
	}
	pct := pyx.MulN(pyx.DivN(pyx.SumN(items...), pyx.Fl(actual)), pyx.I(100))
	return pyx.MaxN(pyx.Fl(0.0), pct).F
}

// dbRunwayRowCost adds one session row's priced usage to actual; a raise inside the row (an
// AttributeError on a non-dict, int() of a bad value) skips the rest of the row, keeping what
// it added before.
func dbRunwayRowCost(c *dbcore.DbCtx, daily pyx.JsonObj, cutoff, today string, actual float64) float64 {
	for _, day := range daily {
		if !(cutoff <= day.K && day.K <= today) {
			continue
		}
		models, isDict := day.V.(pyx.JsonObj)
		if !isDict {
			return actual
		}
		for _, mu := range models {
			if !dbcore.DbPricingIsPriced(c, mu.K, "") {
				continue
			}
			usage, isDict := mu.V.(pyx.JsonObj)
			if !isDict {
				return actual
			}
			var n [4]int64
			for i, k := range []string{"fresh_input", "output", "cache_read", "cache_create"} {
				v, ok := dbcore.DbPricingIntOrSkip(dbRunwayGet(usage, k))
				if !ok {
					return actual
				}
				n[i] = v
			}
			actual = float64(actual + dbcore.DbPricingModelCost(c, mu.K, n[0], n[1], n[2], n[3], "", nil, nil, false))
		}
	}
	return actual
}

// dbRunwayMergedSummary is _get_merged_savings(days=30) as safe_extra_work gets it, without
// the keys _dashboard_savings_data adds later: the build memo's copy of the view as first
// computed (oneshot_pricing before the counted classes, the cold-guard estimate before the
// refresh). savings.build_memo is off with either switch at "0" (the CI comparison runs so);
// the view is then computed again, after cold_guard's refresh.
func dbRunwayMergedSummary(c *dbcore.DbCtx) pyx.JsonObj {
	parts := map[string]any{}
	for _, kv := range DbSvCoreMerged(c, dbRunwayDays, "") {
		parts[kv.K] = kv.V
	}
	res, err := c.Result("savings-structural")
	if err != nil {
		pyx.PtQFail("db_runway_structural_unit_failed")
	}
	structural, _ := res.(pyx.JsonObj)
	for _, kv := range structural {
		parts[strings.TrimPrefix(kv.K, "savings.")] = kv.V
	}
	for _, kv := range DbSvEstMerged(c, dbRunwayDays, "") {
		parts[kv.K] = kv.V
	}
	for _, kv := range DbSvRouteMerged(c, dbRunwayDays, "") {
		parts[kv.K] = kv.V
	}
	if c.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") == "0" || c.Getenv("TOKEN_OPTIMIZER_BUILD_MEMO") == "0" {
		parts["cold_guard_estimated"] = DbSvEstColdRefresh(c)
	}
	var s pyx.JsonObj
	for _, k := range dbcore.DbSavingsKeys {
		if v, ok := parts[k]; ok {
			s = append(s, pyx.JsonKV{K: k, V: v})
		}
	}
	return s
}

// ---- limit_units.plan_limits_summary -------------------------------------------------------

// dbRunwayLimitUnitsLabel is limit_units.LIMIT_UNITS_LABEL.
const dbRunwayLimitUnitsLabel = "share of window, modeled at API-rate weights"

// dbRunwayLU is the part of limit_units(row) plan_limits_summary reads.
type dbRunwayLU struct {
	priced   bool
	units    float64
	unpriced int64
	byClass  [5]float64 // input, cache_write_5m, cache_write_1h, cache_read, output
}

var dbRunwayClasses = [5]string{"input", "cache_write_5m", "cache_write_1h", "cache_read", "output"}

// dbRunwayPlanLimits is plan_limits_summary(facade, conn, 30) (no try: a raise is
// runway_snapshot's).
func dbRunwayPlanLimits(c *dbcore.DbCtx) pyx.JsonObj {
	db := dbSvCoreDB(c)
	cutoff := dbSvCoreCutoffDate(c, dbRunwayDays)
	today := DbSmallNaive(c).Format("2006-01-02")
	parent, side := dbRunwayParentColumns(db)
	denom := 0.0
	var unpriced, diag int64
	var byClass [5]float64
	type weight struct {
		model string
		w     float64
	}
	var weights []weight
	for _, r := range dbRunwayQuery(db, "SELECT "+parent+" FROM session_log WHERE "+side) {
		src := r[0]
		if !dbcore.DbPricingSQLTruthy(src) {
			src = "{}"
		}
		v, ok := dbRunwayLoads(src)
		daily, isDict := v.(pyx.JsonObj)
		if !ok || !isDict {
			continue
		}
		for _, day := range daily {
			models, isDict := day.V.(pyx.JsonObj)
			if !(cutoff <= day.K && day.K <= today && isDict) {
				continue
			}
			for _, mu := range models {
				usage, isDict := mu.V.(pyx.JsonObj)
				if !isDict {
					continue
				}
				fresh := dbRunwayIntOr0(dbRunwayGet(usage, "fresh_input"))
				out := dbRunwayIntOr0(dbRunwayGet(usage, "output"))
				dbCountedAdd(&diag, pyx.AddN(pyx.I(fresh), pyx.I(out)).I)
				lu := dbRunwayLimitUnits(c, mu.K, usage)
				if !lu.priced {
					dbCountedAdd(&unpriced, lu.unpriced)
					continue
				}
				denom = float64(denom + lu.units)
				found := false
				for i := range weights {
					if weights[i].model == mu.K {
						weights[i].w = float64(weights[i].w + lu.units)
						found = true
					}
				}
				if !found {
					weights = append(weights, weight{mu.K, float64(0.0 + lu.units)})
				}
				for i := range byClass {
					byClass[i] = float64(byClass[i] + lu.byClass[i])
				}
			}
		}
	}
	var ref any
	if len(weights) > 0 {
		best := weights[0]
		for _, w := range weights[1:] {
			if w.w > best.w {
				best = w
			}
		}
		ref = best.model
	}
	var share any
	if denom > 0 {
		share = dbRunwayRound(float64(float64(0.0/denom)*100.0), 4)
	}
	guard := dbSvEstColdGuard(c, dbRunwayDays, "", nil, nil)
	estimated := pyx.JsonObj{}
	units := dbRunwayGet(guard, "limit_units_saved")
	if pyx.PtQTruthy(dbRunwayGet(guard, "events")) && units != nil {
		label, has := pyx.JsonObjGet(guard, "label")
		if !has {
			dbRunwayRaise("key")
		}
		var unitShare any
		if denom > 0 {
			n, isNum := pyx.PtQNumOf(units)
			if !isNum {
				pyx.PtQFail("db_runway_cold_guard_units_type")
			}
			unitShare = pyx.RoundN(pyx.MulN(pyx.DivN(n, pyx.Fl(denom)), pyx.Fl(100.0)), 4).Value()
		}
		estimated = pyx.JsonObj{{K: "cold_guard_estimated", V: pyx.JsonObj{{K: "label", V: label}, {K: "saved_units", V: units}, {K: "share_pct", V: unitShare}}}}
	}
	classes := make(pyx.JsonObj, len(dbRunwayClasses))
	for i, k := range dbRunwayClasses {
		classes[i] = pyx.JsonKV{K: k, V: dbRunwayRound(byClass[i], 2)}
	}
	return pyx.JsonObj{
		{K: "label", V: dbRunwayLimitUnitsLabel},
		{K: "share_pct", V: share},
		{K: "saved_units", V: 0.0},
		{K: "denominator_units", V: dbRunwayRound(denom, 2)},
		{K: "unpriced_tokens", V: unpriced},
		{K: "unpriced_estimate_events", V: int64(0)},
		{K: "diagnostic_fresh_plus_output_tokens", V: diag},
		{K: "by_class", V: classes},
		{K: "reference_model", V: ref},
		{K: "estimated_by_feature", V: estimated},
	}
}

// dbRunwayLimitUnits is limit_units({"model": model, **usage}) (tier None, per_request False).
func dbRunwayLimitUnits(c *dbcore.DbCtx, model string, usage pyx.JsonObj) dbRunwayLU {
	if _, has := pyx.JsonObjGet(usage, "model"); has {
		pyx.PtQFail("db_runway_usage_model_key") // **usage would replace the model
	}
	get := func(k string, def any) any {
		if v, ok := pyx.JsonObjGet(usage, k); ok {
			return v
		}
		return def
	}
	inp := dbRunwayIntOr0(get("input", get("fresh_input", get("input_tokens", int64(0)))))
	out := dbRunwayIntOr0(get("output", get("output_tokens", int64(0))))
	cr := dbRunwayIntOr0(get("cache_read", get("cache_read_input_tokens", int64(0))))
	cw1 := get("cache_write_1h", get("cache_create_1h", nil))
	cw5 := get("cache_write_5m", get("cache_create_5m", nil))
	cwTotal := dbRunwayIntOr0(get("cache_write", get("cache_create", get("cache_creation_input_tokens", int64(0)))))
	var w1, w5 int64
	if cw1 != nil || cw5 != nil {
		w1 = dbRunwayIntOr0(cw1)
		w5 = dbRunwayIntOr0(cw5)
		unsplit := max(0, pyx.SubN(pyx.SubN(pyx.I(cwTotal), pyx.I(w1)), pyx.I(w5)).I)
		w5 = pyx.AddN(pyx.I(w5), pyx.I(unsplit)).I
	} else {
		w5 = cwTotal
	}
	// model_card_ratios / _resolve_card: the exact card of the configured tier, else the
	// anthropic card of the same key; None for an empty model, no card, or no input rate.
	priced := false
	var crRatio, outRatio float64
	if model != "" {
		card := dbcore.DbPricingTables(c).Card(model, dbcore.DbPricingTier(c))
		if card.Kind == "claude" && len(card.Rates) > 0 {
			if inpRate := card.Rates["input"]; inpRate > 0 {
				crRatio = float64(card.Rates["cache_read"] / inpRate)
				outRatio = float64(card.Rates["output"] / inpRate)
				priced = true
			}
		}
	}
	if !priced {
		var tokens int64
		for _, n := range []int64{inp, out, cr, w5, w1} {
			dbCountedAdd(&tokens, pyx.AbsN(pyx.I(n)).I)
		}
		return dbRunwayLU{unpriced: tokens}
	}
	by := [5]float64{
		float64(float64(inp) * 1.0),
		float64(float64(w5) * 1.25),
		float64(float64(w1) * 2.0),
		float64(float64(cr) * crRatio),
		float64(float64(out) * outRatio),
	}
	items := make([]pyx.Num, len(by))
	for i, v := range by {
		items[i] = pyx.Fl(v)
	}
	return dbRunwayLU{priced: true, units: pyx.SumN(items...).F, byClass: by}
}
