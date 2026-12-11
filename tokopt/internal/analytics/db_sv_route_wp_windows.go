//go:build windows

package analytics

// db_sv_route_wp_windows.go: the work-unit (session-weight) pool of the savings-routing unit and
// of the runway's weekly signal.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings._session_weight_pool_savings, _price_parent_window (include_sidechains=True),
//	  _pinned_workload_anchor, _stable_workload_anchor, _crosscheck_agrees /
//	  _crosscheck_verdict / _crosscheck_flat, _weight_pool_payload            below
//	install_baseline.workload_anchor                                         dbSvRouteWorkloadAnchor
//	own_price_card.classes_of / lend_classes / card / apply                  below
//	like_for_like.value_model_classes / usable_value / price_arms /
//	  price_basis_label / pool_price_disclosures / method_disclosures       below
//	weekly_activity.price (the activity window)                              db_sv_route_wact_windows.go
//
// Reused: own_price_card.price_rows and like_for_like's class helpers (col_tail_price.go),
// _pretool_window and the pinned-anchor checks (col_tail_anchor.go), _write_baseline_state
// (collect.ColTailWriteBaselineState).
//
// Writes, as Python does: workload_anchor.json, through _stable_workload_anchor only: the first
// capture of the anchor month (when the file is missing or no longer usable) and the class split
// lent to a frozen month that lacks it. Nothing else here writes.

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbSvRouteFlatBand   = 0.05 // measure._TRANSFORMATION_FLAT_BAND
	dbSvRouteRebuildTol = 0.02 // own_price_card._REBUILD_TOLERANCE
	dbSvRouteMinCover   = 0.80 // like_for_like.usable_value's minimum_coverage
)

func dbSvRouteMinAnchor(c *dbcore.DbCtx) int64 {
	return dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100)
}

func dbSvRouteAfterMin(c *dbcore.DbCtx) int64 {
	return dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS", 10)
}

// dbSvRouteKeyNum is d[k] for a number Python does arithmetic or comparisons on (KeyError,
// TypeError raised).
func dbSvRouteKeyNum(d pyx.JsonObj, k string) pyx.Num {
	v, ok := pyx.JsonObjGet(d, k)
	if !ok {
		dbSvRouteThrow("key")
	}
	return dbSvRouteNum(v)
}

// dbSvRouteDiv is a / b (ZeroDivisionError raised).
func dbSvRouteDiv(a, b pyx.Num) pyx.Num {
	if b.Float() == 0 {
		dbSvRouteThrow("zerodiv")
	}
	return pyx.DivN(a, b)
}

// dbSvRouteStr is str(v) for a scalar (a container's repr is not reproduced).
func dbSvRouteStr(v any, why string) string {
	s, ok := pyx.StrScalar(v)
	if !ok {
		pyx.PtQFail(why)
	}
	return s
}

// ---- _price_parent_window --------------------------------------------------------------------

// dbSvRoutePriceWindow is _price_parent_window(conn, where, params, tier, include_sidechains=True,
// baseline) with the configured tier: nil for an empty window; a database error raises
// ("sqlite"). baseline marks a window before install, where stored message counts stand
// (col_msgs.go); the current side counts an unstamped row as having no messages. Only billed
// row-days count as sessions.
func dbSvRoutePriceWindow(c *dbcore.DbCtx, db *platform.SqlDB, baseline bool, where string, params ...any) pyx.JsonObj {
	if store.ColEnsureActivityView(db) != nil {
		dbSvRouteThrow("sqlite")
	}
	messages := collect.ColMessagesSQL
	if baseline {
		messages = collect.ColBaselineMessagesSQL
	}
	const pop = "AND (COALESCE(is_sidechain, 0) = 0 OR COALESCE(usage_parser_version, 0) >= ?) "
	const billed = "AND input_tokens+output_tokens>0 "
	args := append([]any{int64(dbcore.DbPricingUsageParserVer)}, params...)
	rows := dbSvRouteQuery(db, "SELECT input_tokens, output_tokens, cache_create_5m_tokens, "+
		"cache_create_1h_tokens, cache_hit_rate, model_usage_json, all_model_usage_json, "+
		"COALESCE(api_calls, 0), "+messages+", model_usage_breakdown_json "+
		"FROM session_activity WHERE input_tokens IS NOT NULL "+pop+where, args...)
	count := func(extra string) any {
		r := dbSvRouteQuery(db, "SELECT COUNT(DISTINCT id) FROM session_activity WHERE input_tokens IS NOT NULL "+
			billed+extra+pop+where, args...)
		return r[0][0]
	}
	unknown := count("AND COALESCE(api_calls_known,0)=0 ")
	result := collect.ColTailPriceRows(c, rows, collect.ColPyInt(unknown))
	if result == nil {
		return nil
	}
	result = quality.JsonObjSet(result, "sessions", count(""))
	return quality.JsonObjSet(result, "sidechain_sessions", count("AND COALESCE(is_sidechain, 0) != 0 "))
}

// ---- anchors -----------------------------------------------------------------------------------

// dbSvRoutePinned is savings._pinned_workload_anchor(): its metrics and label, ok=false for None.
func dbSvRoutePinned(c *dbcore.DbCtx) (pyx.JsonObj, string, bool) {
	if !collect.ColTailPinnedAnchor(dbDetectColEnv(c)) {
		return nil, "", false
	}
	v, _ := collect.ColTailReadJSON(filepath.Join(c.SnapshotDir, collect.ColTailPretoolFile), "db_sv_route_pinned_json")
	data := v.(pyx.JsonObj)
	m := collect.ColGet(data, "metrics").(pyx.JsonObj)
	label := "your earliest tracked month"
	if lv := collect.ColGet(data, "label"); store.ColTruthy(lv) {
		label = dbSvRouteStr(lv, "db_sv_route_pinned_label_type")
	}
	return m, strings.ReplaceAll(label, "your pre-install baseline", "your earliest tracked month"), true
}

// dbSvRouteWorkloadAnchor is install_baseline.workload_anchor(f, conn, tier): the frozen window
// priced, ok=false for None. Its except (OSError, ValueError, TypeError) gives None, and so does
// the pool after it (has_install_anchor is then true), so a raise inside is left to the pool.
func dbSvRouteWorkloadAnchor(c *dbcore.DbCtx, db *platform.SqlDB) (pyx.JsonObj, string, bool) {
	v, ok := collect.ColTailReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"), "db_sv_route_anchor_json")
	if !ok {
		return nil, "", false
	}
	state, isDict := v.(pyx.JsonObj)
	if !isDict {
		dbSvRouteThrow("attribute") // state.get: not caught there, nor by the pool
	}
	if !ledger.ColCtdJSONEqInt(pyx.PtQGet(state, "version", nil), dbSvRouteBaselineVersion) {
		return nil, "", false
	}
	window := dbSvRouteDict(pyx.PtQGet(state, "window", nil))
	start, end := pyx.PtQGet(window, "start", nil), pyx.PtQGet(window, "end", nil)
	if !pyx.PtQTruthy(start) || !pyx.PtQTruthy(end) {
		return nil, "", false
	}
	s, okS := start.(string)
	e, okE := end.(string)
	if !okS || !okE {
		pyx.PtQFail("db_sv_route_anchor_window_type")
	}
	metrics := dbSvRoutePriceWindow(c, db, true, "AND date >= ? AND date <= ?", s, e)
	if len(metrics) == 0 {
		return nil, "", false
	}
	return metrics, "baseline (" + s + " to " + e + ")", true
}

// dbSvRouteStableAnchor is savings._stable_workload_anchor(before, month) -> (metrics, month)
// (nil metrics = None).
func dbSvRouteStableAnchor(c *dbcore.DbCtx, before pyx.JsonObj, month string) (out pyx.JsonObj, label string) {
	if dbSvRouteCatch(func() { out, label = dbSvRouteStableAnchorTry(c, before, month) }, "os", "value", "type") {
		return nil, month
	}
	return out, label
}

func dbSvRouteStableAnchorTry(c *dbcore.DbCtx, before pyx.JsonObj, month string) (pyx.JsonObj, string) {
	path := filepath.Join(c.SnapshotDir, "workload_anchor.json")
	env := dbDetectColEnv(c)
	if _, err := os.Stat(path); err == nil {
		v, ok := collect.ColTailReadJSON(path, "db_sv_route_workload_anchor_json")
		if !ok {
			dbSvRouteThrow("value") // read_text / json.loads: OSError or ValueError, caught
		}
		frozen, isDict := v.(pyx.JsonObj)
		var metrics pyx.JsonObj
		hasMetrics := false
		if isDict {
			metrics, hasMetrics = collect.ColGet(frozen, "metrics").(pyx.JsonObj)
		}
		if hasMetrics {
			fm := ""
			if mv := collect.ColGet(frozen, "month"); store.ColTruthy(mv) {
				fm = dbSvRouteStr(mv, "db_sv_route_workload_anchor_month_type")
			}
			if fm <= month && collect.ColTailFlatRatesEq(collect.ColGet(frozen, "rates")) &&
				ledger.ColCtdJSONEqInt(collect.ColGet(frozen, "activity_basis"), 1) && collect.ColTailMetricsUsable(env, metrics) {
				raw, has := pyx.JsonObjGet(frozen, "month")
				if !has {
					dbSvRouteThrow("key") // frozen["month"]: KeyError, not caught there
				}
				frozenMonth := dbSvRouteStr(raw, "db_sv_route_workload_anchor_month_type")
				var fresh pyx.JsonObj
				if frozenMonth == month {
					fresh = before
				}
				if lent, changed := dbSvRouteLendClasses(metrics, fresh); changed {
					metrics = lent
					frozen = quality.JsonObjSet(frozen, "metrics", metrics)
					if collect.ColTailWriteBaselineState(path, frozen) != nil {
						dbSvRouteThrow("os")
					}
				}
				return metrics, frozenMonth
			}
		}
	}
	if len(before) > 0 && pyx.GE(dbSvRouteKeyNum(before, "sessions"), pyx.I(dbSvRouteMinAnchor(c))) &&
		pyx.GT(dbSvRouteKeyNum(before, "api_calls"), pyx.I(0)) && pyx.GT(dbSvRouteKeyNum(before, "flat_usd"), pyx.I(0)) {
		if collect.ColTailWriteBaselineState(path, pyx.JsonObj{{K: "month", V: month}, {K: "metrics", V: before},
			{K: "rates", V: collect.ColTailFlatRatesObj()}, {K: "activity_basis", V: int64(1)},
			{K: "captured_at", V: dbSmallISO(DbSmallNaive(c))}}) != nil {
			dbSvRouteThrow("os")
		}
	}
	return before, month
}

// ---- own_price_card ------------------------------------------------------------------------------

// dbSvRouteClassesOf is own_price_card.classes_of(metrics) (nil = None).
func dbSvRouteClassesOf(metrics pyx.JsonObj) []float64 {
	classes, isDict := collect.ColGet(metrics, "classes").(pyx.JsonObj)
	if !isDict {
		return nil
	}
	out := make([]float64, len(collect.ColOPCClasses))
	sum := make([]pyx.Num, len(collect.ColOPCClasses))
	for i, k := range collect.ColOPCClasses {
		v, has := pyx.JsonObjGet(classes, k)
		if !has {
			return nil // KeyError
		}
		f, st := pyx.FloatAny(v)
		if st != pyx.FloatOK {
			return nil
		}
		if !(f == f && f >= 0) {
			return nil
		}
		out[i], sum[i] = f, pyx.Fl(f)
	}
	if !(pyx.SumN(sum...).F > 0) {
		return nil
	}
	return out
}

// dbSvRouteLendClasses is own_price_card.lend_classes(frozen, fresh): the changed metrics and
// whether they changed (Python changes frozen in place).
func dbSvRouteLendClasses(frozen, fresh pyx.JsonObj) (pyx.JsonObj, bool) {
	hasClasses := dbSvRouteClassesOf(frozen) != nil
	hasModels := pyx.PtQTruthy(collect.ColGet(frozen, "model_classes"))
	if (hasClasses && hasModels) || len(fresh) == 0 {
		return frozen, false
	}
	split := dbSvRouteClassesOf(fresh)
	num := func(d pyx.JsonObj, k string) (float64, bool) {
		v, has := pyx.JsonObjGet(d, k)
		if !has {
			return 0, false // KeyError
		}
		f, st := pyx.FloatAny(v)
		return f, st == pyx.FloatOK // TypeError / ValueError
	}
	old, ok1 := num(frozen, "flat_usd")
	if !ok1 {
		return frozen, false
	}
	nw, ok2 := num(fresh, "flat_usd")
	if !ok2 {
		return frozen, false
	}
	if split == nil || !(old > 0 && nw > 0) || math.Abs(float64(nw-old)) > float64(dbSvRouteRebuildTol*old) {
		return frozen, false
	}
	changed := false
	if !hasClasses {
		classes := make(pyx.JsonObj, len(collect.ColOPCClasses))
		for i, k := range collect.ColOPCClasses {
			classes[i] = pyx.JsonKV{K: k, V: float64(split[i]*old) / nw}
		}
		frozen = quality.JsonObjSet(frozen, "classes", classes)
		changed = true
	}
	if mc := collect.ColGet(fresh, "model_classes"); pyx.PtQTruthy(mc) && !hasModels {
		frozen = quality.JsonObjSet(frozen, "model_classes", collect.ColLFLScale(mc, old/nw))
		changed = true
	}
	return frozen, changed
}

// dbSvRouteOwnCard is own_price_card.card(facade, days) (nil = None).
func dbSvRouteOwnCard(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	usage := dbcore.DbPricingRoutingUsageByModel(c, int(days), "", "")
	spent := make([]float64, len(collect.ColOPCClasses))
	used := make([]float64, len(collect.ColOPCClasses))
	split := [][][2]string{
		{{"fresh_input", "fresh_input"}},
		{{"output", "output"}},
		{{"cache_read", "cache_read"}},
		{{"cache_create_5m", "cache_create_5m"}, {"cache_create_1h", "cache_create_1h"}},
	}
	type weight struct {
		total float64
		rates []float64
	}
	var weights []weight
	for _, kv := range usage {
		rates := dbcore.DbPricingClassRates(c, kv.K)
		if len(rates) == 0 {
			continue
		}
		parts, _ := kv.V.(pyx.JsonObj)
		total := 0.0
		for i, pairs := range split {
			for _, p := range pairs {
				tokens := dbSvStoryLFLNum(pyx.PtQGet(parts, p[0], nil))
				if tokens > 0 {
					spent[i] = float64(spent[i] + float64(tokens*rates[p[1]]))
					used[i] = float64(used[i] + tokens)
					total = float64(total + tokens)
				}
			}
		}
		if total > 0 {
			weights = append(weights, weight{total, []float64{rates["fresh_input"], rates["output"],
				rates["cache_read"], rates["cache_create_5m"]}})
		}
	}
	ws := make([]pyx.Num, len(weights))
	for i, w := range weights {
		ws[i] = pyx.Fl(w.total)
	}
	whole := pyx.SumN(ws...).Float()
	if whole <= 0 {
		return nil
	}
	out := make(pyx.JsonObj, 0, len(collect.ColOPCClasses))
	for i, name := range collect.ColOPCClasses {
		var rate float64
		if used[i] > 0 {
			rate = spent[i] / used[i]
		} else {
			terms := make([]pyx.Num, len(weights))
			for j, w := range weights {
				terms[j] = pyx.Fl(float64(w.total * w.rates[i]))
			}
			rate = pyx.SumN(terms...).Float() / whole
		}
		if !(rate == rate && rate > 0) {
			return nil
		}
		out = append(out, pyx.JsonKV{K: name, V: pyx.RoundN(pyx.Fl(rate), 6).F})
	}
	return out
}

// dbSvRouteOwnApply is own_price_card.apply(facade, before, now, days) (nil = None).
func dbSvRouteOwnApply(c *dbcore.DbCtx, before, now pyx.JsonObj, days int64) pyx.JsonObj {
	b, n := dbSvRouteClassesOf(before), dbSvRouteClassesOf(now)
	if b == nil || n == nil {
		return nil
	}
	rates := dbSvRouteOwnCard(c, days)
	if rates == nil {
		return nil
	}
	value := func(classes []float64) float64 {
		terms := make([]pyx.Num, len(collect.ColOPCClasses))
		for i := range collect.ColOPCClasses {
			terms[i] = pyx.Fl(float64(classes[i] * rates[i].V.(float64)))
		}
		return pyx.SumN(terms...).Float() / 1_000_000
	}
	bu, nu := value(b), value(n)
	if !(bu > 0 && nu > 0) {
		return nil
	}
	return pyx.JsonObj{{K: "basis", V: "own_prices"}, {K: "rates", V: rates}, {K: "before_usd", V: bu}, {K: "now_usd", V: nu}}
}

// ---- like_for_like ------------------------------------------------------------------------------

// dbSvRouteLFLValue is like_for_like.value_model_classes(facade, model_classes) (nil = None).
func dbSvRouteLFLValue(c *dbcore.DbCtx, modelClasses any) pyx.JsonObj {
	var classes pyx.JsonObj
	if pyx.PtQTruthy(modelClasses) {
		d, isDict := modelClasses.(pyx.JsonObj)
		if !isDict {
			dbSvRouteThrow("attribute") // (model_classes or {}).items()
		}
		classes = d
	}
	var usd, priced, all, unsplit, unpriced float64
	unpricedModels := map[string]bool{}
	refs := pyx.JsonObj{}
	for _, kv := range classes {
		parts, isDict := kv.V.(pyx.JsonObj)
		if !isDict {
			continue
		}
		num := func(k string) float64 { return dbSvStoryLFLNum(pyx.PtQGet(parts, k, nil)) }
		vol := make([]pyx.Num, len(collect.ColLFLClasses))
		for i, k := range collect.ColLFLClasses {
			vol[i] = pyx.Fl(num(k))
		}
		volume := pyx.SumN(vol...).Float()
		if volume <= 0 {
			continue
		}
		all = float64(all + volume)
		ref := dbcore.DbPricingRoutingReferenceModel(c, kv.K)
		if ref == "" {
			ref = kv.K
		}
		rates := dbcore.DbPricingClassRates(c, ref)
		refs = quality.JsonObjSet(refs, kv.K, ref)
		if len(rates) == 0 {
			unpriced = float64(unpriced + volume)
			unpricedModels[kv.K] = true
			continue
		}
		mul := func(k, r string) float64 { return float64(num(k) * rates[r]) }
		cost := float64(mul("fresh_input", "fresh_input") + mul("output", "output"))
		cost = float64(cost + mul("cache_read", "cache_read"))
		cost = float64(cost + mul("cache_create_5m", "cache_create_5m"))
		cost = float64(cost + mul("cache_create_1h", "cache_create_1h"))
		cost = float64(cost + mul("unsplit", "fresh_input"))
		cost = cost / 1_000_000.0
		unsplit = float64(unsplit + num("unsplit"))
		usd = float64(usd + cost)
		priced = float64(priced + volume)
	}
	if all <= 0 {
		return nil
	}
	names := make([]string, 0, len(unpricedModels))
	for k := range unpricedModels {
		names = append(names, k)
	}
	sort.Strings(names) // code-point order, as sorted() of str
	models := make([]any, len(names))
	for i, k := range names {
		models[i] = k
	}
	return pyx.JsonObj{{K: "usd", V: usd}, {K: "coverage", V: priced / all}, {K: "priced_tokens", V: priced},
		{K: "total_tokens", V: all}, {K: "unpriced_tokens", V: unpriced}, {K: "unpriced_models", V: models},
		{K: "unsplit_tokens", V: unsplit}, {K: "reference_models", V: refs}}
}

// dbSvRouteUsableValue is like_for_like.usable_value(facade, metrics) (nil = None).
func dbSvRouteUsableValue(c *dbcore.DbCtx, metrics pyx.JsonObj) pyx.JsonObj {
	v := dbSvRouteLFLValue(c, collect.ColGet(metrics, "model_classes"))
	if v != nil && collect.ColGet(v, "coverage").(float64) >= dbSvRouteMinCover {
		return v
	}
	return nil
}

// dbSvRoutePriceArms is like_for_like.price_arms(facade, before, now, own) -> (before_usd,
// now_usd, basis, detail) with own a lazy own_price_card.apply; ownV is what it evaluated to
// (nil: None, or never evaluated).
func dbSvRoutePriceArms(c *dbcore.DbCtx, before, now pyx.JsonObj, days int64) (b, n pyx.Num, basis string, detail, ownV pyx.JsonObj) {
	b, n = dbSvRouteKeyNum(before, "flat_usd"), dbSvRouteKeyNum(now, "flat_usd")
	likeB := dbSvRouteUsableValue(c, before)
	likeN := dbSvRouteUsableValue(c, now)
	if likeB != nil && likeN != nil {
		return pyx.Fl(collect.ColGet(likeB, "usd").(float64)), pyx.Fl(collect.ColGet(likeN, "usd").(float64)),
			"current_model_reference", pyx.JsonObj{{K: "before", V: likeB}, {K: "now", V: likeN}}, nil
	}
	if days == 0 {
		days = 30 // days or 30
	}
	own := dbSvRouteOwnApply(c, before, now, days)
	if own != nil {
		return pyx.Fl(collect.ColGet(own, "before_usd").(float64)), pyx.Fl(collect.ColGet(own, "now_usd").(float64)),
			"own_prices", nil, own
	}
	return b, n, "fixed_card", nil, nil
}

// dbSvRoutePriceBasisLabel is like_for_like.price_basis_label(basis).
func dbSvRoutePriceBasisLabel(basis string) string {
	switch basis {
	case "current_model_reference":
		return "the same current model-family reference prices"
	case "own_prices":
		return "your current average prices"
	}
	return "one fixed fallback price card"
}

// ---- the pool ---------------------------------------------------------------------------------

// DbSvRoutePool is the dict _session_weight_pool_savings returns.
type DbSvRoutePool struct {
	anchorMonth, Unit                  string
	bUnits, nUnits, bN, nN             pyx.Num
	beforeRate, nowRate                float64
	beforeCPS, nowCPS, beforeTPS, nTPS float64
	sidechain                          int64
	actual, cf, Transformation         float64
	Cross                              *DbSvRouteCross
	otherUnits                         []any  // other_units: the same arms per every other unit
	comparedFrom                       string // "" = None: the current arm starts after the baseline
	coverage                           any
	engineT, engineActual, drift       float64
	priceCard, priceDetail             pyx.JsonObj // nil = None
	priceBasis, capacity               string
	unknownAnchor, unknownNow          int64
}

// DbSvRouteCross is the pool's crosscheck dict (its stored verdict is recomputed by readers).
type DbSvRouteCross struct {
	Unit string
	T    float64
}

// dbSvRouteActWin is the pool's activity_window: (start, end) as aware UTC datetimes.
type dbSvRouteActWin struct{ startUS, endUS int64 }

// dbSvRouteWeightPool is _session_weight_pool_savings(cutoff, days, tier, activity_window) with
// the configured tier (nil = None). A KeyError or AttributeError escapes to the caller.
func dbSvRouteWeightPool(c *dbcore.DbCtx, cutoff string, days int64, win *dbSvRouteActWin) (pool *DbSvRoutePool) {
	if !settings.SsStructExists(c.TrendsDB) {
		return nil
	}
	if dbSvRouteCatch(func() { pool = dbSvRouteWeightPoolTry(c, cutoff, days, win) },
		"sqlite", "os", "value", "type", "zerodiv") {
		return nil
	}
	return pool
}

func dbSvRouteWeightPoolTry(c *dbcore.DbCtx, cutoff string, days int64, win *dbSvRouteActWin) *DbSvRoutePool {
	db := dbSvRouteActivityDB(c)
	var months []string
	for _, r := range dbSvRouteQuery(db, "SELECT DISTINCT substr(date, 1, 7) AS ym FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0 ORDER BY ym") {
		if len(r) > 0 && dbcore.DbPricingSQLTruthy(r[0]) {
			months = append(months, dbcore.DbPricingSQLStr(r[0]))
		}
	}
	metrics, label, pinned := dbSvRoutePinned(c)
	if pinned {
		if s, e, ok := collect.ColTailPretoolWindow(dbDetectColEnv(c)); ok {
			if !pyx.PtQTruthy(collect.ColGet(metrics, "model_classes")) {
				// An anchor pinned before per-model evidence: lend the classes in memory (no write).
				fresh := dbSvRoutePriceWindow(c, db, true, "AND date BETWEEN ? AND ?", s, e)
				metrics, _ = dbSvRouteLendClasses(metrics, fresh)
			}
			metrics = dbSvRouteLendMessages(db, metrics, s, e)
		}
	}
	if !pinned {
		metrics, label, pinned = dbSvRouteWorkloadAnchor(c, db)
	}
	if !pinned && (len(months) < 2 || dbSvRouteHasInstallAnchor(c)) {
		return nil
	}
	row, err := db.QueryRow("SELECT MIN(date) FROM session_activity WHERE input_tokens IS NOT NULL " +
		"AND COALESCE(is_sidechain, 0) = 0")
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	firstDay := ""
	if len(row) > 0 && dbcore.DbPricingSQLTruthy(row[0]) {
		firstDay = pyx.RuneHead(dbcore.DbPricingSQLStr(row[0]), 10)
	}
	thisMonth := DbSmallNaive(c).Format("2006-01")
	anchorMonth := ""
	if !pinned {
		for _, ym := range months {
			if ym == thisMonth {
				continue // the current month is still accruing
			}
			if firstDay != "" && ym == pyx.RuneHead(firstDay, 7) && !strings.HasSuffix(firstDay, "-01") {
				continue // a first month the ledger only partly covers
			}
			anchorMonth = ym
			break
		}
	}
	var before pyx.JsonObj
	if pinned {
		before, anchorMonth = metrics, label
	} else {
		if anchorMonth == "" {
			return nil
		}
		before = dbSvRoutePriceWindow(c, db, true, "AND date LIKE ?", anchorMonth+"%")
		before, anchorMonth = dbSvRouteStableAnchor(c, before, anchorMonth)
	}
	// A baseline that reaches into the current window would be compared with itself:
	// the current arm starts the day after the baseline ends.
	opens := cutoff
	if win != nil {
		opens = time.UnixMicro(win.startUS).In(dbSvRouteLoc(c)).Format("2006-01-02")
	}
	comparedFrom := dbSvRouteStartAfterBaseline(anchorMonth, opens)
	if comparedFrom != "" {
		cutoff = comparedFrom
		if win != nil {
			clipped, ok := dbSvRouteClipWindow(c, *win, comparedFrom)
			if !ok {
				return nil
			}
			win = &clipped
		}
	}
	var now pyx.JsonObj
	if win != nil {
		now = dbSvRouteActivityPrice(c, db, win)
	} else {
		now = dbSvRoutePriceWindow(c, db, false, "AND date >= ?", cutoff)
	}
	if len(before) == 0 || len(now) == 0 {
		return nil
	}
	pool := dbSvRoutePoolOf(c, before, now, anchorMonth, days)
	if pool != nil {
		pool.comparedFrom = comparedFrom
	}
	return pool
}

// dbSvRouteStartAfterBaseline is baseline_provenance.start_after_baseline(label, cutoff): the
// first day after the baseline when it reaches into the window opening on firstDay (a local
// YYYY-MM-DD), else "". label is YYYY-MM or ends with "(start to end)".
func dbSvRouteStartAfterBaseline(label, firstDay string) string {
	end := ""
	if t, err := time.Parse("2006-01", label); err == nil && len(label) == 7 {
		end = t.AddDate(0, 1, -1).Format("2006-01-02")
	} else if m := dbSvRouteSpanEndRe().FindStringSubmatch(label); m != nil {
		end = m[1]
	}
	if end == "" || pyx.RuneHead(firstDay, 10) > end {
		return ""
	}
	t, err := time.Parse("2006-01-02", end)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 0, 1).Format("2006-01-02")
}

var dbSvRouteSpanEndRe = pyx.LazyRe(`to (\d{4}-\d{2}-\d{2})\)$`)

// dbSvRouteClipWindow is baseline_provenance.clip_window(window, first_day): the window
// starting no earlier than local midnight of firstDay; ok=false when nothing is left.
func dbSvRouteClipWindow(c *dbcore.DbCtx, w dbSvRouteActWin, firstDay string) (dbSvRouteActWin, bool) {
	day, err := time.ParseInLocation("2006-01-02", firstDay, dbSvRouteLoc(c))
	if err != nil {
		return w, true
	}
	w.startUS = max(w.startUS, day.UnixMicro())
	return w, w.startUS < w.endUS
}

// dbSvRouteLoc is the user's own calendar, the one activity rows are dated by.
func dbSvRouteLoc(c *dbcore.DbCtx) *time.Location {
	if c.Loc != nil {
		return c.Loc
	}
	return time.Local
}

// dbSvRouteLendMessages is own_price_card.lend_messages(frozen, conn, window, parser_version):
// a pinned anchor counted whole sessions, not their in-window billed days. While the ledger
// still holds the same window (tokens agree within 2%), its message count is used instead, the
// rule the current arm uses. In memory, no rescan. An aged-out window keeps its larger count,
// which can only understate a saving, and a complete baseline is never traded for one that
// is not.
func dbSvRouteLendMessages(db *platform.SqlDB, frozen pyx.JsonObj, start, end string) pyx.JsonObj {
	if ledger.ColCtdJSONEqInt(collect.ColGet(frozen, "messages_basis"), collect.ColMessagesBasis) {
		return frozen
	}
	if store.ColEnsureActivityView(db) != nil {
		return frozen
	}
	sql := collect.ColBaselineMessagesSQL
	row, err := db.QueryRow("SELECT SUM("+sql+"), SUM(input_tokens+output_tokens), "+
		"SUM(CASE WHEN ("+sql+")=0 THEN input_tokens+output_tokens ELSE 0 END) "+
		"FROM session_activity WHERE input_tokens IS NOT NULL AND date BETWEEN ? AND ? "+
		"AND (COALESCE(is_sidechain,0)=0 OR COALESCE(usage_parser_version,0)>=?) "+
		"AND input_tokens+output_tokens>0", start, end, int64(dbcore.DbPricingUsageParserVer))
	if err != nil || row == nil {
		return frozen
	}
	messages, _ := platform.SqlColInt(row[0])
	tokens, _ := pyx.FloatAny(row[1])
	unmessaged, _ := pyx.FloatAny(row[2])
	old, ok := collect.ColTailNum(collect.ColGet(frozen, "tokens"), "lend_messages_tokens")
	if !ok || messages <= 0 || old <= 0 || math.Abs(tokens-old) > dbSvRouteRebuildTol*old {
		return frozen
	}
	lent := quality.JsonObjSet(quality.JsonObjSet(ledger.ColCopyObj(frozen), "messages", messages), "unmessaged_tokens", unmessaged)
	if _, has := pyx.JsonObjGet(frozen, "sessions"); has && collect.ColMessagesComplete(frozen) && !collect.ColMessagesComplete(lent) {
		return frozen
	}
	return lent
}

// dbSvRoutePoolOf is the pricing half of _session_weight_pool_savings (after the connection
// closed): nil for None.
func dbSvRoutePoolOf(c *dbcore.DbCtx, before, now pyx.JsonObj, anchorMonth string, days int64) *DbSvRoutePool {
	bN, bUSD, bTok := dbSvRouteKeyNum(before, "sessions"), dbSvRouteKeyNum(before, "usd"), dbSvRouteKeyNum(before, "tokens")
	nN, nUSD, nTok := dbSvRouteKeyNum(now, "sessions"), dbSvRouteKeyNum(now, "usd"), dbSvRouteKeyNum(now, "tokens")
	bFlat, nFlat, basis, detail, own := dbSvRoutePriceArms(c, before, now, days)
	if pyx.LT(bN, pyx.I(dbSvRouteMinAnchor(c))) || pyx.LT(nN, pyx.I(dbSvRouteAfterMin(c))) ||
		pyx.LE(bUSD, pyx.I(0)) || pyx.LE(bFlat, pyx.I(0)) {
		return nil
	}
	beforeCPS := dbSvRouteDiv(bUSD, bN).F
	nowCPS := dbSvRouteDiv(nUSD, nN).F
	if !dbSvRouteFinite(beforeCPS) || !dbSvRouteFinite(nowCPS) || beforeCPS <= 0 {
		return nil
	}
	bCalls, nCalls := dbSvRouteKeyNum(before, "api_calls"), dbSvRouteKeyNum(now, "api_calls")
	bMsgs, nMsgs := dbSvRouteKeyNum(before, "messages"), dbSvRouteKeyNum(now, "messages")
	// API calls need dated per-day call evidence for every session; older rows are
	// only a lower bound. Messages need a count for every session and at most 5% of
	// the tokens on days with none (collect.ColMessagesComplete).
	complete := !pyx.PtQTruthy(collect.ColGet(before, "api_calls_unknown")) && !pyx.PtQTruthy(collect.ColGet(now, "api_calls_unknown"))
	msgsComplete := collect.ColMessagesComplete(before) && collect.ColMessagesComplete(now)
	zero := pyx.I(0)
	var unit string
	var bUnits, nUnits pyx.Num
	switch {
	// Messages lead when both eras recorded them; calls per message move with the
	// share of delegated calls (workflow), so the API-call figure checks it.
	case msgsComplete:
		unit, bUnits, nUnits = "message", bMsgs, nMsgs
	// API calls lead otherwise; with no covered second unit to check them against,
	// nothing is headlined (verdict).
	case pyx.GT(bCalls, zero) && pyx.GT(nCalls, zero) && complete:
		unit, bUnits, nUnits = "api_call", bCalls, nCalls
	default:
		return nil // no partitioning-invariant unit for one era
	}
	beforeRate := dbSvRouteDiv(bFlat, bUnits).F
	nowRate := dbSvRouteDiv(nFlat, nUnits).F
	if !dbSvRouteFinite(beforeRate) || !dbSvRouteFinite(nowRate) || beforeRate <= 0 {
		return nil
	}
	nu := nUnits.Float()
	transformation := float64(float64(beforeRate-nowRate) * nu)
	counterfactual := float64(beforeRate * nu)
	var cross *DbSvRouteCross
	perUnit := func(b, n pyx.Num) float64 {
		return float64(float64(dbSvRouteDiv(bFlat, b).F-dbSvRouteDiv(nFlat, n).F) * n.Float())
	}
	// The second unit needs the same coverage the leading one would. Under an API-call
	// lead the messages are incomplete by construction, so there is no cross-check.
	if unit == "message" && pyx.GT(bCalls, zero) && pyx.GT(nCalls, zero) && complete {
		cross = &DbSvRouteCross{"api_call", perUnit(bCalls, nCalls)}
	}
	engine := float64(float64(dbSvRouteDiv(bUSD, bUnits).F-dbSvRouteDiv(nUSD, nUnits).F) * nu)
	drift := float64(engine - transformation)
	unitLabel, unitSingular := "messages", "message"
	if unit == "api_call" {
		unitLabel, unitSingular = "API calls", "API call"
	}
	capacity := "Work-normalized: your " + dbSvRouteCommaNum(nUnits) + " " + unitLabel + " this period priced at the " +
		anchorMonth + " anchor's cost per " + unitSingular + ", at " + dbSvRoutePriceBasisLabel(basis) + ". " +
		"Sessions are not a stable unit of work (you ran " + dbSvRouteCommaNum(nN) + " this period vs " +
		dbSvRouteCommaNum(bN) + " in the baseline), so they are not in the headline. " +
		"Generation and vendor price drift worth about " +
		"$" + dbSvRouteComma0f(drift) + " this period is excluded: it would have happened without Token " +
		"Optimizer. Movement between model families stays in the comparison because " +
		"routing work is a real behavior change."
	tps := func(tok, n pyx.Num) float64 {
		if !n.Truthy() {
			return 0.0
		}
		return dbSvRouteDiv(tok, n).F
	}
	return &DbSvRoutePool{
		anchorMonth: anchorMonth, Unit: unit, bUnits: bUnits, nUnits: nUnits, bN: bN, nN: nN,
		beforeRate: beforeRate, nowRate: nowRate, beforeCPS: beforeCPS, nowCPS: nowCPS,
		beforeTPS: tps(bTok, bN), nTPS: tps(nTok, nN),
		sidechain: dbSvRouteInt(collect.ColGet(now, "sidechain_sessions")),
		actual:    nFlat.Float(), cf: counterfactual, Transformation: transformation,
		Cross: cross, otherUnits: dbSvRouteOtherUnits(unit, before, now, bFlat.Float(), nFlat.Float(), msgsComplete, complete),
		coverage: collect.ColGet(now, "coverage"),
		engineT:  engine, engineActual: nUSD.Float(), drift: drift,
		priceCard: own, priceBasis: basis, priceDetail: detail, capacity: capacity,
		unknownAnchor: dbSvRouteInt(collect.ColGet(before, "api_calls_unknown")),
		unknownNow:    dbSvRouteInt(collect.ColGet(now, "api_calls_unknown")),
	}
}

// dbSvRouteCommaNum is format(n, ",") of an int or a float.
func dbSvRouteCommaNum(n pyx.Num) string {
	if !n.IsF {
		return dbSvRouteGroup(strconv.FormatInt(n.I, 10))
	}
	s := pyx.FloatStr(n.F)
	if strings.ContainsAny(s, "eian") {
		pyx.PtQFail("db_sv_route_comma_float_form")
	}
	whole, frac, _ := strings.Cut(s, ".")
	return dbSvRouteGroup(whole) + "." + frac
}

// dbSvRouteComma0f is format(f, ",.0f").
func dbSvRouteComma0f(f float64) string {
	if !dbSvRouteFinite(f) {
		pyx.PtQFail("db_sv_route_comma0f_non_finite")
	}
	return dbSvRouteGroup(strconv.FormatFloat(f, 'f', 0, 64))
}

// dbSvRouteGroup puts thousands separators into a signed run of digits.
func dbSvRouteGroup(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return sign + b.String()
}

// ---- readers of the pool ----------------------------------------------------------------------

// DbSvRouteAgrees is _crosscheck_agrees(a, b) for two floats: (agrees, gap_pct or nil).
func DbSvRouteAgrees(a, b float64) (bool, any) {
	if !dbSvRouteFinite(a) || !dbSvRouteFinite(b) {
		return false, nil
	}
	denom := pyx.MaxN(pyx.Fl(math.Abs(a)), pyx.Fl(math.Abs(b))).F
	gap := 0.0
	if denom > 0 {
		gap = math.Abs(float64(a-b)) / denom
	}
	same := (a >= 0) == (b >= 0)
	return same && gap <= 0.10, pyx.RoundN(pyx.Fl(float64(gap*100)), 1).F
}

// verdict is _crosscheck_verdict(pool): a before/after direction (saving or regression) is
// claimed only when both units of work have complete coverage and agree: finite, the same
// sign and within 10% of the larger. No pool, or no covered second unit, is no verdict.
func (p *DbSvRoutePool) verdict() bool {
	if p == nil || p.Cross == nil {
		return false
	}
	ok, _ := DbSvRouteAgrees(p.Transformation, p.Cross.T)
	return ok
}

// DbSvRouteVerdictState is the before/after state the agreement rule leaves: "" when a
// direction may be claimed, "methods_disagree" when both units are covered but do not agree,
// "insufficient_coverage" when only one unit (or no work-unit pool at all) is covered.
func DbSvRouteVerdictState(p *DbSvRoutePool) string {
	switch {
	case p.verdict():
		return ""
	case p != nil && p.Cross != nil:
		return "methods_disagree"
	}
	return "insufficient_coverage"
}

// dbSvRouteOtherUnits is own_price_card.other_units(unit, before, now, before_usd, now_usd):
// the same two arms per every unit the headline does not use, for disclosure only. The
// API-call row is listed even when its data is missing, so a gap is never hidden.
func dbSvRouteOtherUnits(unit string, before, now pyx.JsonObj, beforeUSD, nowUSD float64, msgsOK, callsOK bool) []any {
	num := func(m pyx.JsonObj, k string) float64 {
		f, _ := collect.ColTailNum(collect.ColGet(m, k), "other_units_number")
		return f
	}
	output := func(m pyx.JsonObj) float64 {
		if cl := dbSvRouteClassesOf(m); cl != nil {
			return cl[1] // collect.ColOPCClasses order: input, output, cache_read, cache_write
		}
		return 0
	}
	out := []any{}
	for _, cand := range []struct {
		name   string
		b, n   float64
		usable bool
	}{
		{"message", num(before, "messages"), num(now, "messages"), msgsOK},
		{"api_call", num(before, "api_calls"), num(now, "api_calls"), callsOK},
		{"output_token", output(before), output(now), true},
	} {
		counted := cand.b > 0 && cand.n > 0 && beforeUSD > 0 && nowUSD > 0
		if cand.name == unit || !(cand.usable && counted || cand.name == "api_call") {
			continue
		}
		if !counted {
			out = append(out, pyx.JsonObj{{K: "unit", V: cand.name}, {K: "capacity_pct", V: nil}, {K: "missing", V: true}})
			continue
		}
		pct := pyx.RoundN(pyx.Fl(((beforeUSD/cand.b)/(nowUSD/cand.n)-1)*100), 1).F
		row := pyx.JsonObj{{K: "unit", V: cand.name}, {K: "capacity_pct", V: pct}}
		if !cand.usable {
			row = append(row, pyx.JsonKV{K: "partial", V: true})
		}
		out = append(out, row)
	}
	return out
}

// flat is _crosscheck_flat(pool, counterfactual_usd).
func (p *DbSvRoutePool) flat(cf float64) bool {
	if p.Cross == nil {
		return false // float(None): TypeError
	}
	a, b := p.Transformation, p.Cross.T
	if !dbSvRouteFinite(cf) || !dbSvRouteFinite(a) || !dbSvRouteFinite(b) || cf <= 0 {
		return false
	}
	band := float64(dbSvRouteFlatBand * cf)
	return math.Abs(a) <= band && math.Abs(b) <= band
}

// otherUnitsList is a deep copy of other_units (callers may change their payload).
func (p *DbSvRoutePool) otherUnitsList() []any {
	out := make([]any, len(p.otherUnits))
	for i, o := range p.otherUnits {
		out[i] = dbcore.DbCopy(o)
	}
	return out
}

// dbSvRouteNoneIfEmpty is s, or None for "".
func dbSvRouteNoneIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// payload is _weight_pool_payload(pool).
func (p *DbSvRoutePool) payload() pyx.JsonObj {
	r := func(f float64, nd int) float64 { return pyx.RoundN(pyx.Fl(f), nd).F }
	var cross any
	if p.Cross != nil {
		agrees, gap := DbSvRouteAgrees(p.Transformation, p.Cross.T)
		cross = pyx.JsonObj{{K: "unit", V: p.Cross.Unit}, {K: "transformation_usd", V: r(p.Cross.T, 2)},
			{K: "agrees", V: agrees}, {K: "gap_pct", V: gap}}
	}
	out := pyx.JsonObj{
		{K: "anchor_month", V: p.anchorMonth},
		{K: "work_unit", V: p.Unit},
		{K: "before_units", V: p.bUnits.Value()},
		{K: "now_units", V: p.nUnits.Value()},
		{K: "before_cost_per_unit", V: r(p.beforeRate, 6)},
		{K: "after_cost_per_unit", V: r(p.nowRate, 6)},
		{K: "before_cost_per_session", V: r(p.beforeCPS, 4)},
		{K: "after_cost_per_session", V: r(p.nowCPS, 4)},
		{K: "before_tokens_per_session", V: pyx.TruncInt(p.beforeTPS)},
		{K: "after_tokens_per_session", V: pyx.TruncInt(p.nTPS)},
		{K: "before_sessions", V: p.bN.Value()},
		{K: "sessions", V: p.nN.Value()},
		{K: "compared_from", V: dbSvRouteNoneIfEmpty(p.comparedFrom)},
		{K: "sidechain_sessions", V: p.sidechain},
		{K: "actual_usd", V: r(p.actual, 2)},
		{K: "counterfactual_usd", V: r(p.cf, 2)},
		{K: "transformation_usd", V: r(p.Transformation, 2)},
		{K: "crosscheck", V: cross},
		{K: "other_units", V: p.otherUnitsList()},
		{K: "engine_priced_transformation_usd", V: r(p.engineT, 2)},
		{K: "engine_priced_actual_usd", V: r(p.engineActual, 2)},
		{K: "price_mix_drift_usd", V: r(p.drift, 2)},
		{K: "price_basis", V: p.priceBasis},
	}
	// like_for_like.pool_price_disclosures(pool)
	before, now := pyx.JsonObj{}, pyx.JsonObj{}
	if p.priceDetail != nil {
		before = collect.ColGet(p.priceDetail, "before").(pyx.JsonObj)
		now = collect.ColGet(p.priceDetail, "now").(pyx.JsonObj)
	}
	round0 := func(v any) int64 {
		f, _ := v.(float64) // the valued figures are floats; absent is 0.0
		return pyx.Round0(pyx.Fl(f))
	}
	out = append(out,
		pyx.JsonKV{K: "price_coverage", V: collect.ColGet(now, "coverage")},
		pyx.JsonKV{K: "before_price_coverage", V: collect.ColGet(before, "coverage")},
		pyx.JsonKV{K: "unpriced_tokens", V: round0(collect.ColGet(now, "unpriced_tokens"))},
		pyx.JsonKV{K: "unpriced_models", V: collect.ColGet(now, "unpriced_models")},
		pyx.JsonKV{K: "unsplit_tokens_priced_at_input", V: round0(collect.ColGet(now, "unsplit_tokens"))},
		pyx.JsonKV{K: "reference_models", V: collect.ColGet(now, "reference_models")},
		pyx.JsonKV{K: "capacity_assumption", V: p.capacity},
	)
	if p.priceBasis != "current_model_reference" {
		rates := collect.ColTailFlatRatesObj()
		if p.priceCard != nil {
			rates = dbcore.DbCopy(collect.ColGet(p.priceCard, "rates")).(pyx.JsonObj)
		}
		out = append(out, pyx.JsonKV{K: "flat_rates", V: rates})
	}
	return out
}

// dbSvRouteMethodDisclosures is like_for_like.method_disclosures(weight_pool, subagent_window)
// for a pool (None gives {}).
func dbSvRouteMethodDisclosures(p *DbSvRoutePool, subActual, subCF, subDelta float64) pyx.JsonObj {
	if p == nil {
		return pyx.JsonObj{}
	}
	r2 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 2).F }
	reason := "Both cards now use the same current per-model-family reference prices, " +
		"but the transformation cross-check can use API calls while the trend uses " +
		"messages. A change in messages per API call can move them differently."
	if p.Unit == "api_call" {
		reason = "Both cards now use the same current per-model-family reference prices, " +
			"but the trend is cost per message while the transformation is cost per " +
			p.Unit + ". A change in messages per API call can move the two indices " +
			"differently even when their price basis is identical."
	}
	return pyx.JsonObj{
		{K: "subagent_accounting", V: pyx.JsonObj{
			{K: "included_in_session_weight_pool", V: true},
			{K: "counted_when_to_caused", V: true},
			{K: "counting_method", V: "inside the work-normalized pool: nested delegated usage/calls are " +
				"combined into parent rows, and standalone sidechain rows are " +
				"included only when request-claim parser evidence makes them disjoint"},
			{K: "separate_delta_added", V: false},
			{K: "diagnostic_actual_usd", V: r2(subActual)},
			{K: "diagnostic_counterfactual_usd", V: r2(subCF)},
			{K: "diagnostic_transformation_usd", V: r2(subDelta)},
			{K: "reason", V: "Nested subagent tokens/calls are already combined into parent rows; " +
				"standalone sidechain rows are included only when request-claim parser " +
				"evidence makes them disjoint. A TO-caused reduction is therefore counted " +
				"in the pool itself. The raw subagent scan overlaps those rows, so its " +
				"delta is drill-down evidence only; adding it would double count."},
		}},
		{K: "cost_per_message_comparison", V: pyx.JsonObj{
			{K: "same_price_basis", V: p.priceBasis == "current_model_reference"},
			{K: "trend_price_basis", V: "current_model_reference"},
			{K: "transformation_price_basis", V: p.priceBasis},
			{K: "trend_unit", V: "message"},
			{K: "transformation_unit", V: p.Unit},
			{K: "difference_reason", V: reason},
		}},
	}
}

// DbSvRouteUnitWord is the reader's word for a work unit: "message", "API call", "output
// token", or def for anything else.
func DbSvRouteUnitWord(unit, def string) string {
	switch unit {
	case "message":
		return "message"
	case "api_call":
		return "API call"
	case "output_token":
		return "output token"
	}
	return def
}

// dbSvRouteWeightPoolCaveat is baseline_provenance.weight_pool_caveat(anchor_label, provenance,
// unit).
func dbSvRouteWeightPoolCaveat(anchor string, provenance any, unit string) string {
	text := "Work-normalized comparison: every " + DbSvRouteUnitWord(unit, "unit of work") +
		" this period, priced at the baseline's cost per unit (" +
		anchor + "), at ONE constant rate card both eras -- so only how much " +
		"context each unit carries (and how often the cache serves it) moves " +
		"the number; model-price and mix changes between eras are excluded and " +
		"disclosed separately, not claimed. Sessions are not used as the unit " +
		"because the lighter workflow itself splits the same work into more, " +
		"smaller sessions, which would count capacity gained as money saved. " +
		"The delta is a difference between two periods, not attributed to Token " +
		"Optimizer. Whatever it does is inside that difference, so " +
		"the metered and estimated pools are not added on top -- they would " +
		"double-count; the directly-metered floor still shows in its own card. " +
		"Delegated (subagent) spend is included. The per-unit delta " +
		"cannot separate Token Optimizer's effect from your own behaviour " +
		"drift -- the metered floor is the part we can prove action by action."
	prov, _ := provenance.(pyx.JsonObj)
	if note, _ := collect.ColGet(prov, "note").(string); note != "" {
		return text + " " + note
	}
	return text
}

// ---- baseline_provenance.transformation's work-unit anchor --------------------------------------

var (
	dbSvRouteMonthRe = pyx.LazyPy(`(\d{4})-(\d{2})`, 0)
	dbSvRouteDateRe  = pyx.LazyPy(`\d{4}-\d{2}-\d{2}`, 0)
)

// dbSvRoutePoolAnchor is the `if weight_pool:` block of baseline_provenance.transformation:
// (anchor, start, end, pending); ok=false where it raises (datetime() of a bad month).
func dbSvRoutePoolAnchor(c *dbcore.DbCtx, p *DbSvRoutePool, start, end any) (string, any, any, any, bool) {
	label := p.anchorMonth
	if m, _ := pyx.PyreFullmatchRunes(dbSvRouteMonthRe(), []rune(label)); m != nil {
		ys, _ := pyx.PtQGroup(m, 1)
		ms, _ := pyx.PtQGroup(m, 2)
		if !pyx.PtQASCII(ys + ms) {
			pyx.PtQFail("db_sv_route_anchor_month_digits") // int() of Unicode digits
		}
		y, _ := strconv.Atoi(ys)
		mo, _ := strconv.Atoi(ms)
		if y < 1 || mo < 1 || mo > 12 {
			return "", nil, nil, nil, false // datetime(): ValueError
		}
		first := time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.UTC)
		last := time.Date(y, time.Month(mo)+1, 0, 0, 0, 0, 0, time.UTC)
		var pending any
		state := dbSvRouteReadJSON(filepath.Join(c.SnapshotDir, collect.ColTailPretoolFile))
		if ledger.ColCtdJSONEqStr(pyx.PtQGet(state, "status", nil), "building") {
			pending = "building"
		}
		return "calendar_month", DbSvRouteISO(first), DbSvRouteISO(last), pending, true
	}
	if dates := pyx.ReFindAll(dbSvRouteDateRe(), label); len(dates) == 2 {
		start, end = dates[0].String(), dates[1].String()
	}
	return "pinned_window", start, end, nil, true
}
