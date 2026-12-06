package main

// col_tail_anchor.go (P5b): the two anchor steps of collect_sessions.
//   - colStepWorkloadAnchor: savings._session_weight_pool_savings(cutoff) run
//     only while workload_anchor.json is missing (sessions.py:2238). Its result
//     is discarded; the one side effect is _stable_workload_anchor writing
//     workload_anchor.json. Native decides whether that write happens and hands
//     off only when it does (once per install: the file then exists).
//   - colStepPretoolAnchor: own_price_card.anchor_step(facade, budget)
//     (own_price_card.py:243-295). Native for the settled states (no window,
//     unavailable, pinned with classes); building or filling hands off.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func init() {
	colStepWorkloadAnchor = colTailWorkloadAnchor
	colStepPretoolAnchor = colTailPretoolAnchor
}

const (
	colTailPretoolFile  = "workload_anchor_pretool.json"
	colTailBaselineVer  = 5 // measure._BASELINE_VERSION
	colTailUsageParserV = 3 // measure._USAGE_PARSER_VERSION
)

// measure._WEIGHT_POOL_FLAT_RATES
var colTailFlatRates = [4]struct {
	k string
	v float64
}{{"input", 5.0}, {"output", 25.0}, {"cache_read", 0.50}, {"cache_write", 6.25}}

// colTailReadJSON is json.loads(path.read_text(encoding="utf-8")): ok=false
// is the OSError / ValueError (missing, unreadable, bad UTF-8, bad JSON).
func colTailReadJSON(path string, why string) (any, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return nil, false
	}
	v, jerr := pyJSONLoads(string(raw))
	if jerr != nil {
		if errors.Is(jerr, errPyJSONUnsure) {
			colFail(why)
		}
		return nil, false
	}
	return v, true
}

// colTailNum is a JSON value Python sees as int or float (bool included):
// its float value. ok=false for any other type.
func colTailNum(v any, why string) (float64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if pyNumberIsInt(x) && len(strings.TrimLeft(string(x), "-0")) > 300 {
			colFail(why) // math.isfinite(<huge int>) raises OverflowError
		}
		return pyFloatOf(x), true
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

// colTailFlatRatesEq is `v == _WEIGHT_POOL_FLAT_RATES`.
func colTailFlatRatesEq(v any) bool {
	o, ok := v.(pyObj)
	if !ok || len(o) != len(colTailFlatRates) {
		return false
	}
	for _, r := range colTailFlatRates {
		x, has := pyObjGet(o, r.k)
		if !has {
			return false
		}
		f, isNum := colTailNum(x, "flat_rates_number")
		if !isNum || f != r.v {
			return false
		}
	}
	return true
}

// strptime(s, "%Y-%m-%d") with _strptime's patterns (ASCII digits only).
var colTailYMDRX = regexp.MustCompile(`^([0-9]{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12][0-9]|0[1-9]|[1-9]| [1-9])$`)

func colTailStrptimeYMD(s string) bool {
	for _, r := range s {
		if r >= 0x80 {
			colFail("tail_strptime_unicode") // \d matches Unicode digits
		}
	}
	m := colTailYMDRX.FindStringSubmatch(s)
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

// colTailPretoolWindow is savings._pretool_window(): ok=false is None.
func colTailPretoolWindow(e *colEnv) (start, end string, ok bool) {
	v, read := colTailReadJSON(filepath.Join(e.SnapDir, "baseline_state.json"), "pretool_window_json")
	if !read {
		return "", "", false
	}
	data, isDict := v.(pyObj)
	if !isDict {
		return "", "", false // AttributeError, caught
	}
	wv := colGet(data, "window")
	w := pyObj{}
	if colTruthy(wv) {
		o, isDict := wv.(pyObj)
		if !isDict {
			return "", "", false
		}
		w = o
	}
	part := func(k string) (string, bool) {
		x := colGet(w, k)
		if !colTruthy(x) {
			return "", true
		}
		s, scalar := pyStrScalar(x)
		if !scalar {
			return "", false // str(<list/dict>) never parses as a date
		}
		return colTailRunePrefix(s, 10), true
	}
	s, ok1 := part("start")
	t, ok2 := part("end")
	if !ok1 || !ok2 || !colTailStrptimeYMD(s) || !colTailStrptimeYMD(t) || s > t {
		return "", "", false
	}
	return s, t, true
}

// colTailMetricsUsable is the six-key finite, non-negative check plus
// sessions >= MIN, api_calls > 0, flat_usd > 0.
func colTailMetricsUsable(e *colEnv, m pyObj) bool {
	vals := map[string]float64{}
	for _, k := range []string{"sessions", "usd", "tokens", "flat_usd", "api_calls", "messages"} {
		f, ok := colTailNum(colGet(m, k), "pinned_anchor_number")
		if !ok || f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308 || f < 0 {
			return false
		}
		vals[k] = f
	}
	minSessions := colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100)
	return vals["sessions"] >= float64(minSessions) && vals["api_calls"] > 0 && vals["flat_usd"] > 0
}

// colTailPinnedAnchor is `bool(savings._pinned_workload_anchor())`.
func colTailPinnedAnchor(e *colEnv) bool {
	v, ok := colTailReadJSON(filepath.Join(e.SnapDir, colTailPretoolFile), "pinned_anchor_json")
	if !ok {
		return false
	}
	data, isDict := v.(pyObj)
	if !isDict {
		return false // AttributeError, caught
	}
	m, isDict := colGet(data, "metrics").(pyObj)
	if !colCtdJSONEqStr(colGet(data, "status"), "pinned") || !colCtdJSONEqInt(colGet(data, "activity_basis"), 1) ||
		!isDict || !colTailFlatRatesEq(colGet(data, "rates")) {
		return false
	}
	if start, end, has := colTailPretoolWindow(e); has {
		label := ""
		if lv := colGet(data, "label"); colTruthy(lv) {
			s, scalar := pyStrScalar(lv)
			if !scalar {
				colFail("pinned_anchor_label_type")
			}
			label = s
		}
		if !strings.Contains(label, start) || !strings.Contains(label, end) {
			return false
		}
	}
	return colTailMetricsUsable(e, m)
}

// colTailWorkloadAnchor is the write decision of _session_weight_pool_savings.
func colTailWorkloadAnchor(e *colEnv) {
	db := e.DB
	if colEnsureActivityView(db) != nil {
		return // sqlite3.Error: return None
	}
	rows, err := db.query("SELECT DISTINCT substr(date, 1, 7) AS ym FROM session_activity " +
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0 ORDER BY ym")
	if err != nil {
		return
	}
	var months []string
	for _, r := range rows {
		if colTruthy(r[0]) {
			months = append(months, colTailStr(r[0], "weight_pool_month_type"))
		}
	}
	if colTailPinnedAnchor(e) {
		return // the pinned pre-install anchor is used; nothing is written
	}
	// install_baseline.workload_anchor / has_install_anchor: a version-5
	// baseline_state.json either pins the anchor or ends the call; neither writes.
	if v, ok := colTailReadJSON(filepath.Join(e.SnapDir, "baseline_state.json"), "weight_pool_baseline_json"); ok {
		state, isDict := v.(pyObj)
		if !isDict {
			colFail("weight_pool_baseline_state_type") // state.get raises AttributeError out of collect
		}
		if colCtdJSONEqInt(colGet(state, "version"), colTailBaselineVer) {
			if w := colGet(state, "window"); colTruthy(w) {
				if _, isDict := w.(pyObj); !isDict {
					colFail("weight_pool_baseline_window_type")
				}
			}
			return
		}
	}
	if len(months) < 2 {
		return
	}
	firstDay := ""
	if r, err := db.query("SELECT MIN(date) FROM session_activity WHERE input_tokens IS NOT NULL " +
		"AND COALESCE(is_sidechain, 0) = 0"); err != nil {
		return
	} else if len(r) > 0 && colTruthy(r[0][0]) {
		firstDay = colTailRunePrefix(colTailStr(r[0][0], "weight_pool_first_day_type"), 10)
	}
	thisMonth := colCtdISO(colTailLocalWall(time.Now().UnixMicro()))[:7]
	anchor := ""
	for _, ym := range months {
		if ym == thisMonth {
			continue
		}
		if firstDay != "" && ym == colTailRunePrefix(firstDay, 7) && !strings.HasSuffix(firstDay, "-01") {
			continue
		}
		anchor = ym
		break
	}
	if anchor == "" {
		return
	}
	population := "AND (COALESCE(is_sidechain, 0) = 0 OR COALESCE(usage_parser_version, 0) >= ?) "
	priced, err := db.query("SELECT input_tokens, output_tokens, cache_create_5m_tokens, cache_create_1h_tokens, "+
		"cache_hit_rate, COALESCE(api_calls, 0) FROM session_activity WHERE input_tokens IS NOT NULL "+
		population+"AND date LIKE ?", colTailUsageParserV, anchor+"%")
	if err != nil || len(priced) == 0 {
		return // _price_parent_window: None
	}
	count, err := db.query("SELECT COUNT(DISTINCT id) FROM session_activity WHERE input_tokens IS NOT NULL "+
		population+"AND date LIKE ?", colTailUsageParserV, anchor+"%")
	if err != nil || len(count) == 0 {
		return
	}
	sessions, ok := count[0][0].(int64)
	if !ok {
		return
	}
	var apiCalls int64
	flat := 0.0
	for _, r := range priced {
		fi, cw, cr, out := colTailTokenVector(r[:5])
		flat += (fi*5.0 + out*25.0 + cr*0.50 + cw*6.25) / 1_000_000
		switch x := r[5].(type) {
		case int64:
			apiCalls += x
		case float64:
			apiCalls += int64(x)
		case nil:
		default:
			colFail("weight_pool_api_calls_type")
		}
	}
	if sessions >= colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100) && apiCalls > 0 && flat > 0 {
		colFail("weight_pool_anchor_write") // _stable_workload_anchor writes workload_anchor.json
	}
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
		colFail("token_vector_type") // float(<text>) is not reproduced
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
	m, ok := metrics.(pyObj)
	if !ok {
		return false // AttributeError, caught
	}
	classes, ok := colGet(m, "classes").(pyObj)
	if !ok {
		return false
	}
	sum := 0.0
	for _, k := range []string{"input", "output", "cache_read", "cache_write"} {
		v, has := pyObjGet(classes, k)
		if !has {
			return false // KeyError
		}
		if _, isStr := v.(string); isStr {
			colFail("pretool_classes_str") // float(<str>) is not reproduced
		}
		f, isNum := colTailNum(v, "pretool_classes_number")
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

// colTailPretoolAnchor is own_price_card.anchor_step: settled states only.
func colTailPretoolAnchor(e *colEnv) {
	path := filepath.Join(e.SnapDir, colTailPretoolFile)
	state := pyObj{}
	if _, err := os.Stat(path); err == nil {
		v, ok := colTailReadJSON(path, "pretool_anchor_json")
		if !ok {
			return // except Exception: "error"
		}
		if o, isDict := v.(pyObj); isDict && colCtdJSONEqInt(colGet(o, "activity_basis"), 1) {
			state = o
		}
	}
	start, end, hasWindow := colTailPretoolWindow(e)
	if hasWindow && !colTailWindowEq(colGet(state, "window"), start, end) {
		state = pyObj{}
	}
	if colCtdJSONEqStr(colGet(state, "status"), "building") {
		if m, isDict := colGet(state, "metrics").(pyObj); isDict {
			if _, has := pyObjGet(m, "model_classes"); !has {
				state = pyObj{}
			}
		}
	}
	if colCtdJSONEqStr(colGet(state, "status"), "unavailable") {
		return
	}
	if colCtdJSONEqStr(colGet(state, "status"), "pinned") {
		metrics := colGet(state, "metrics")
		if !colTruthy(metrics) {
			metrics = pyObj{}
		}
		if colTailClassesOf(metrics) && colTruthy(colGet(metrics.(pyObj), "model_classes")) {
			return
		}
		if colCtdJSONEqStr(colGet(state, "classes_status"), "unavailable") {
			return
		}
		colFail("pretool_anchor_fill_classes") // _fill_classes walks transcripts or rewrites the state
	}
	if !hasWindow {
		return // "no_baseline"
	}
	colFail("pretool_anchor_build") // _walk prices transcripts, then the state is written
}

// colTailWindowEq is `v == [start, end]`.
func colTailWindowEq(v any, start, end string) bool {
	l, ok := v.([]any)
	return ok && len(l) == 2 && colCtdJSONEqStr(l[0], start) && colCtdJSONEqStr(l[1], end)
}
