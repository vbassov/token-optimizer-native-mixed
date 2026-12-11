package collect

// col_tail_anchor.go (P5b): the two anchor steps of collect_sessions.
//   - colStepWorkloadAnchor: savings._session_weight_pool_savings(cutoff) run
//     only while workload_anchor.json is missing (sessions.py:2238). Its result
//     is discarded; the one side effect is _stable_workload_anchor writing
//     workload_anchor.json (once per install: the file then exists), priced by
//     _price_parent_window (col_tail_price.go).
//   - colStepPretoolAnchor: own_price_card.anchor_step (col_tail_pretool.go).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	colStepWorkloadAnchor = colTailWorkloadAnchor
	colStepPretoolAnchor = colTailPretoolAnchor
}

const (
	ColTailPretoolFile  = "workload_anchor_pretool.json"
	colTailBaselineVer  = 5 // measure._BASELINE_VERSION
	colTailUsageParserV = 3 // measure._USAGE_PARSER_VERSION
)

// measure._WEIGHT_POOL_FLAT_RATES
var colTailFlatRates = [4]struct {
	k string
	v float64
}{{"input", 5.0}, {"output", 25.0}, {"cache_read", 0.50}, {"cache_write", 6.25}}

// ColTailReadJSON is json.loads(path.read_text(encoding="utf-8")): ok=false
// is the OSError / ValueError (missing, unreadable, bad UTF-8, bad JSON).
func ColTailReadJSON(path string, why string) (any, bool) {
	f := platform.ReadJSONFile(path, platform.JsonFileOpts{})
	if f.State == platform.JsonFileUnsure {
		store.ColFail(why)
	}
	return f.V, f.State == platform.JsonFileOK
}

// ColTailNum is a JSON value Python sees as int or float (bool included):
// its float value. ok=false for any other type.
func ColTailNum(v any, why string) (float64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if pyx.NumberIsInt(x) && len(strings.TrimLeft(string(x), "-0")) > 300 {
			store.ColFail(why) // math.isfinite(<huge int>) raises OverflowError
		}
		return pyx.FloatOf(x), true
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

// ColTailFlatRatesEq is `v == _WEIGHT_POOL_FLAT_RATES`.
func ColTailFlatRatesEq(v any) bool {
	o, ok := v.(pyx.JsonObj)
	if !ok || len(o) != len(colTailFlatRates) {
		return false
	}
	for _, r := range colTailFlatRates {
		x, has := pyx.JsonObjGet(o, r.k)
		if !has {
			return false
		}
		f, isNum := ColTailNum(x, "flat_rates_number")
		if !isNum || f != r.v {
			return false
		}
	}
	return true
}

// strptime(s, "%Y-%m-%d") with _strptime's patterns (ASCII digits only).
var colTailYMDRX = pyx.LazyRe(`^([0-9]{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12][0-9]|0[1-9]|[1-9]| [1-9])$`)

func colTailStrptimeYMD(s string) bool {
	for _, r := range s {
		if r >= 0x80 {
			store.ColFail("tail_strptime_unicode") // \d matches Unicode digits
		}
	}
	m := colTailYMDRX().FindStringSubmatch(s)
	if m == nil {
		return false
	}
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(strings.TrimSpace(m[3]))
	if y < 1 {
		return false
	}
	return time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC).Day() == d
}

// ColTailPretoolWindow is savings._pretool_window(): ok=false is None.
func ColTailPretoolWindow(e *store.ColEnv) (start, end string, ok bool) {
	v, read := ColTailReadJSON(filepath.Join(e.SnapDir, "baseline_state.json"), "pretool_window_json")
	if !read {
		return "", "", false
	}
	data, isDict := v.(pyx.JsonObj)
	if !isDict {
		return "", "", false // AttributeError, caught
	}
	wv := ColGet(data, "window")
	w := pyx.JsonObj{}
	if store.ColTruthy(wv) {
		o, isDict := wv.(pyx.JsonObj)
		if !isDict {
			return "", "", false
		}
		w = o
	}
	part := func(k string) (string, bool) {
		x := ColGet(w, k)
		if !store.ColTruthy(x) {
			return "", true
		}
		s, scalar := pyx.StrScalar(x)
		if !scalar {
			return "", false // str(<list/dict>) never parses as a date
		}
		return ColTailRunePrefix(s, 10), true
	}
	s, ok1 := part("start")
	t, ok2 := part("end")
	if !ok1 || !ok2 || !colTailStrptimeYMD(s) || !colTailStrptimeYMD(t) || s > t {
		return "", "", false
	}
	return s, t, true
}

// ColTailMetricsUsable is the six-key finite, non-negative check plus
// sessions >= MIN, api_calls > 0, flat_usd > 0.
func ColTailMetricsUsable(e *store.ColEnv, m pyx.JsonObj) bool {
	vals := map[string]float64{}
	for _, k := range []string{"sessions", "usd", "tokens", "flat_usd", "api_calls", "messages"} {
		f, ok := ColTailNum(ColGet(m, k), "pinned_anchor_number")
		if !ok || f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308 || f < 0 {
			return false
		}
		vals[k] = f
	}
	minSessions := colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100)
	return vals["sessions"] >= float64(minSessions) && vals["api_calls"] > 0 && vals["flat_usd"] > 0
}

// ColTailPinnedAnchor is `bool(savings._pinned_workload_anchor())`.
func ColTailPinnedAnchor(e *store.ColEnv) bool {
	v, ok := ColTailReadJSON(filepath.Join(e.SnapDir, ColTailPretoolFile), "pinned_anchor_json")
	if !ok {
		return false
	}
	data, isDict := v.(pyx.JsonObj)
	if !isDict {
		return false // AttributeError, caught
	}
	m, isDict := ColGet(data, "metrics").(pyx.JsonObj)
	if !ledger.ColCtdJSONEqStr(ColGet(data, "status"), "pinned") || !ledger.ColCtdJSONEqInt(ColGet(data, "activity_basis"), 1) ||
		!isDict || !ColTailFlatRatesEq(ColGet(data, "rates")) {
		return false
	}
	if start, end, has := ColTailPretoolWindow(e); has {
		label := ""
		if lv := ColGet(data, "label"); store.ColTruthy(lv) {
			s, scalar := pyx.StrScalar(lv)
			if !scalar {
				store.ColFail("pinned_anchor_label_type")
			}
			label = s
		}
		if !strings.Contains(label, start) || !strings.Contains(label, end) {
			return false
		}
	}
	return ColTailMetricsUsable(e, m)
}

// colTailWorkloadAnchor is the write decision of _session_weight_pool_savings.
func colTailWorkloadAnchor(e *store.ColEnv) {
	db := e.DB
	if store.ColEnsureActivityView(db) != nil {
		return // sqlite3.Error: return None
	}
	rows, err := db.Query("SELECT DISTINCT substr(date, 1, 7) AS ym FROM session_activity " +
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0 ORDER BY ym")
	if err != nil {
		return
	}
	var months []string
	for _, r := range rows {
		if store.ColTruthy(r[0]) {
			months = append(months, ColTailStr(r[0], "weight_pool_month_type"))
		}
	}
	if ColTailPinnedAnchor(e) {
		return // the pinned pre-install anchor is used; nothing is written
	}
	// install_baseline.workload_anchor / has_install_anchor: a version-5
	// baseline_state.json either pins the anchor or ends the call; neither writes.
	if v, ok := ColTailReadJSON(filepath.Join(e.SnapDir, "baseline_state.json"), "weight_pool_baseline_json"); ok {
		state, isDict := v.(pyx.JsonObj)
		if !isDict {
			store.ColFail("weight_pool_baseline_state_type") // state.get raises AttributeError out of collect
		}
		if ledger.ColCtdJSONEqInt(ColGet(state, "version"), colTailBaselineVer) {
			if w := ColGet(state, "window"); store.ColTruthy(w) {
				if _, isDict := w.(pyx.JsonObj); !isDict {
					store.ColFail("weight_pool_baseline_window_type")
				}
			}
			return
		}
	}
	if len(months) < 2 {
		return
	}
	firstDay := ""
	if r, err := db.Query("SELECT MIN(date) FROM session_activity WHERE input_tokens IS NOT NULL " +
		"AND COALESCE(is_sidechain, 0) = 0"); err != nil {
		return
	} else if len(r) > 0 && store.ColTruthy(r[0][0]) {
		firstDay = ColTailRunePrefix(ColTailStr(r[0][0], "weight_pool_first_day_type"), 10)
	}
	thisMonth := ledger.ColCtdISO(colTailLocalWall(time.Now().UnixMicro()))[:7]
	anchor := ""
	for _, ym := range months {
		if ym == thisMonth {
			continue
		}
		if firstDay != "" && ym == ColTailRunePrefix(firstDay, 7) && !strings.HasSuffix(firstDay, "-01") {
			continue
		}
		anchor = ym
		break
	}
	if anchor == "" {
		return
	}
	before, ok := colTailPriceParentWindow(e, db, anchor+"%")
	if !ok || before == nil {
		return // sqlite3.Error: None; an empty window: before is None
	}
	// _stable_workload_anchor(before, anchor_month): the file is still missing
	// (the step runs only then), so only the first-capture branch applies.
	path := filepath.Join(e.SnapDir, "workload_anchor.json")
	if _, err := os.Stat(path); err == nil {
		store.ColFail("weight_pool_anchor_appeared")
	}
	sessions, _ := colTailIntOf(ColGet(before, "sessions"))
	apiCalls, _ := colTailIntOf(ColGet(before, "api_calls"))
	if sessions >= colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100) && apiCalls > 0 &&
		ColGet(before, "flat_usd").(float64) > 0 {
		_ = ColTailWriteBaselineState(path, pyx.JsonObj{{K: "month", V: anchor}, {K: "metrics", V: before},
			{K: "rates", V: ColTailFlatRatesObj()}, {K: "activity_basis", V: int64(1)}, {K: "captured_at", V: colTailNowISO()}}) // OSError: (None, month)
	}
}

// colTailPriceParentWindow is savings._price_parent_window(conn, "AND date LIKE ?",
// (like,), tier, include_sidechains=True); ok=false is a sqlite3.Error.
func colTailPriceParentWindow(e *store.ColEnv, db *platform.SqlDB, like string) (pyx.JsonObj, bool) {
	if store.ColEnsureActivityView(db) != nil {
		return nil, false
	}
	const pop = "AND (COALESCE(is_sidechain, 0) = 0 OR COALESCE(usage_parser_version, 0) >= ?) "
	const where = "AND date LIKE ?"
	args := []any{colTailUsageParserV, like}
	rows, err := db.Query("SELECT input_tokens, output_tokens, cache_create_5m_tokens, "+
		"cache_create_1h_tokens, cache_hit_rate, model_usage_json, all_model_usage_json, "+
		"COALESCE(api_calls, 0), "+ColBaselineMessagesSQL+", model_usage_breakdown_json "+
		"FROM session_activity WHERE input_tokens IS NOT NULL "+pop+where, args...)
	if err != nil {
		return nil, false
	}
	count := func(extra string) (any, bool) {
		r, err := db.Query("SELECT COUNT(DISTINCT id) FROM session_activity WHERE input_tokens IS NOT NULL "+
			"AND input_tokens+output_tokens>0 "+extra+pop+where, args...)
		if err != nil || len(r) == 0 {
			return nil, false
		}
		return r[0][0], true
	}
	unknown, ok := count("AND COALESCE(api_calls_known,0)=0 ")
	if !ok {
		return nil, false
	}
	result := ColTailPriceRows(colTailPriceCtx(e), rows, ColPyInt(unknown))
	if result == nil {
		return nil, true
	}
	n, ok := count("")
	if !ok {
		return nil, false
	}
	result = quality.JsonObjSet(result, "sessions", n)
	side, ok := count("AND COALESCE(is_sidechain, 0) != 0 ")
	if !ok {
		return nil, false
	}
	return quality.JsonObjSet(result, "sidechain_sessions", side), true
}

// colTailTokenVector is savings._session_token_vector(row) for numeric columns.
func colTailTokenVector(r []any) (fi, cw, cr, out float64) {
	num := func(v any) float64 {
		switch x := v.(type) {
		case nil:
			return 0
		case int64:
			return float64(x)
		case float64:
			return x
		}
		store.ColFail("token_vector_type") // float(<text>) is not reproduced
		return 0
	}
	inp := num(r[0])
	out = num(r[1])
	cw = max(0.0, num(r[2])+num(r[3]))
	cw = min(cw, inp)
	hit := min(1.0, max(0.0, num(r[4])))
	cr = max(0.0, inp*hit)
	out = max(0.0, out)
	freshRaw := inp*(1-hit) - cw
	fi = max(0.0, freshRaw)
	if freshRaw < 0 {
		cr = max(0.0, cr+freshRaw)
	}
	return fi, cw, cr, out
}

// colTailClassesOf is `bool(own_price_card.classes_of(metrics))`.
func colTailClassesOf(metrics any) bool {
	m, ok := metrics.(pyx.JsonObj)
	if !ok {
		return false // AttributeError, caught
	}
	classes, ok := ColGet(m, "classes").(pyx.JsonObj)
	if !ok {
		return false
	}
	sum := 0.0
	for _, k := range []string{"input", "output", "cache_read", "cache_write"} {
		v, has := pyx.JsonObjGet(classes, k)
		if !has {
			return false // KeyError
		}
		if _, isStr := v.(string); isStr {
			store.ColFail("pretool_classes_str") // float(<str>) is not reproduced
		}
		f, isNum := ColTailNum(v, "pretool_classes_number")
		if !isNum {
			return false // TypeError
		}
		if f != f || f < 0 {
			return false
		}
		sum += f
	}
	return sum > 0
}

// colTailWindowEq is `v == [start, end]`.
func colTailWindowEq(v any, start, end string) bool {
	l, ok := v.([]any)
	return ok && len(l) == 2 && ledger.ColCtdJSONEqStr(l[0], start) && ledger.ColCtdJSONEqStr(l[1], end)
}
