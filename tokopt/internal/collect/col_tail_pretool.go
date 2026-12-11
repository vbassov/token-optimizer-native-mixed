package collect

// col_tail_pretool.go: own_price_card.anchor_step (own_price_card.py:173-295:
// _blank, _walk, _usable, _fill_classes, anchor_step) with
// savings._pretool_session_row (savings.py:4465-4483). The pre-install anchor
// is priced a few transcripts per collect (5 s; 3600 s on the upgrade drain)
// and banked in workload_anchor_pretool.json until its window is done.

import (
	"math"
	"os"
	"path/filepath"
	"sort"

	ledgerpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// own_price_card._ZERO keys.
var colOPCZero = []string{"sessions", "usd", "tokens", "flat_usd", "api_calls", "messages", "unmessaged_tokens"}

// ColMessagesBasis is own_price_card.MESSAGES_BASIS: how a baseline counts
// messages. 3: billed days only, undated multiday sessions missing. A baseline
// frozen under an older basis is re-counted from the ledger while it still
// holds the window (dbSvRouteLendMessages).
const ColMessagesBasis = 3

// colTailBlank is own_price_card._blank() with the current messages_basis.
func colTailBlank() pyx.JsonObj {
	return pyx.JsonObj{{K: "sessions", V: int64(0)}, {K: "usd", V: 0.0}, {K: "tokens", V: 0.0}, {K: "flat_usd", V: 0.0},
		{K: "api_calls", V: int64(0)}, {K: "messages", V: int64(0)}, {K: "unmessaged_tokens", V: 0.0},
		{K: "classes", V: pyx.JsonObj{{K: "input", V: 0.0}, {K: "output", V: 0.0}, {K: "cache_read", V: 0.0}, {K: "cache_write", V: 0.0}}},
		{K: "model_classes", V: pyx.JsonObj{}}, {K: "messages_basis", V: int64(ColMessagesBasis)}}
}

// colTailLedger is the in-memory claims ledger of a walk (progress["requests"]),
// in insertion order.
type colTailLedger struct {
	keys  []string
	known map[string]bool
	m     map[string]*ColShare
}

// colTailLedgerOf is a stored ledger: {base key: _empty_share() layout}.
func colTailLedgerOf(v any) *colTailLedger {
	l := &colTailLedger{known: map[string]bool{}, m: map[string]*ColShare{}}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		store.ColFail("pretool_ledger_type")
	}
	for _, kv := range o {
		entry, ok := kv.V.(pyx.JsonObj)
		if !ok || len(entry) != len(colShareFields)+1 {
			store.ColFail("pretool_ledger_entry")
		}
		sh := &ColShare{}
		for j, name := range colShareFields {
			n, isInt := colTailIntOf(entry[j].V)
			if entry[j].K != name || !isInt {
				store.ColFail("pretool_ledger_entry")
			}
			sh.f[j] = n
		}
		n, isInt := colTailIntOf(entry[len(colShareFields)].V)
		if entry[len(colShareFields)].K != "n" || !isInt {
			store.ColFail("pretool_ledger_entry")
		}
		sh.n = n
		if !l.known[kv.K] {
			l.known[kv.K] = true
			l.keys = append(l.keys, kv.K)
		}
		l.m[kv.K] = sh
	}
	return l
}

// netAndRecord is sessions._net_and_record(requests, ledger)[0].
func (l *colTailLedger) netAndRecord(requests *colReqs) *colReqs {
	net, _ := ColNetAndRecord(requests, l.m)
	for _, k := range net.keys {
		if b, ok := colRequestBaseKey(k); ok && !l.known[b] {
			l.known[b] = true
			l.keys = append(l.keys, b) // ledger.setdefault(base, _empty_share())
		}
	}
	return net
}

func (l *colTailLedger) obj() pyx.JsonObj {
	out := make(pyx.JsonObj, 0, len(l.keys))
	for _, k := range l.keys {
		sh := l.m[k]
		entry := make(pyx.JsonObj, 0, len(colShareFields)+1)
		for j, name := range colShareFields {
			entry = append(entry, pyx.JsonKV{K: name, V: sh.f[j]})
		}
		out = append(out, pyx.JsonKV{K: k, V: append(entry, pyx.JsonKV{K: "n", V: sh.n})})
	}
	return out
}

// colTailPretoolRow is savings._pretool_session_row(filepath, start, end, ledger) (nil = None).
func colTailPretoolRow(e *store.ColEnv, fp, start, end string, ledger *colTailLedger) []any {
	parsed := ColParse(e, fp)
	if !store.ColTruthy(parsed) {
		return nil
	}
	merged := ColSessionMergedRequests(e, fp, parsed, ColDepSessionSubagentFiles(e, fp))
	if merged == nil {
		return nil
	}
	window := newColReqs()
	for _, k := range merged.keys {
		u := merged.m[k]
		day := ColGet(u, "day")
		if !store.ColTruthy(day) {
			continue
		}
		s, ok := day.(string)
		if !ok {
			store.ColFail("pretool_request_day_type") // str <= int raises TypeError
		}
		if start <= s && s <= end {
			window.set(k, u)
		}
	}
	// daily_metrics hold the parent's messages only, so only the parent's own
	// replayed replies leave them; a replayed delegated request is not a message.
	own := ColReqsOf(ColGet(parsed, "request_usage"))
	raw := newColReqs()
	for _, k := range window.keys {
		if own == nil {
			break
		}
		if _, mine := own.get(k); mine {
			raw.set(k, window.m[k])
		}
	}
	net := ledger.netAndRecord(window)
	// Messages on billed days of the window, the rule the current period uses;
	// nil (missing) for an undated multiday count.
	var messages any
	if n, ok := colWindowMessages(parsed, raw, net, start, end); ok {
		messages = n
	}
	p := colParsedWithRequests(parsed, net)
	if !store.ColTruthy(ColGet(p, "api_calls")) && !store.ColTruthy(ColGet(p, "total_input_tokens")) &&
		!store.ColTruthy(ColGet(p, "total_output_tokens")) {
		return nil
	}
	return []any{ColGet(p, "total_input_tokens"), ColGet(p, "total_output_tokens"),
		ColGet(p, "total_cache_create_5m"), ColGet(p, "total_cache_create_1h"), ColGet(p, "cache_hit_rate"),
		ledgerpkg.ColDumps(ColGet(p, "model_usage")), nil, ColGet(p, "api_calls"), messages,
		ledgerpkg.ColDumps(ColGet(p, "model_usage_breakdown"))}
}

// colTailWalk is own_price_card._walk(facade, progress, start, end, budget, tier):
// the updated progress and whether every transcript is done.
func colTailWalk(e *store.ColEnv, c *dbcore.DbCtx, progress pyx.JsonObj, start, end string, budget float64) (pyx.JsonObj, bool) {
	all := ColDepFindAllJSONL(e)
	files := make([]string, len(all))
	for i, f := range all {
		files[i] = f.Path
	}
	sort.Strings(files)
	seen := map[string]bool{}
	if sv := ColGet(progress, "seen"); store.ColTruthy(sv) {
		list, ok := sv.([]any)
		if !ok {
			store.ColFail("pretool_seen_type")
		}
		for _, x := range list {
			s, ok := x.(string)
			if !ok {
				store.ColFail("pretool_seen_item")
			}
			seen[s] = true
		}
	}
	mv, has := pyx.JsonObjGet(progress, "metrics")
	metrics, isDict := mv.(pyx.JsonObj)
	if !has || !isDict {
		store.ColFail("pretool_progress_metrics")
	}
	if _, has := pyx.JsonObjGet(metrics, "classes"); !has {
		metrics = append(metrics, pyx.JsonKV{K: "classes", V: pyx.JsonObj{{K: "input", V: 0.0}, {K: "output", V: 0.0}, {K: "cache_read", V: 0.0}, {K: "cache_write", V: 0.0}}})
	}
	if _, has := pyx.JsonObjGet(metrics, "model_classes"); !has {
		metrics = append(metrics, pyx.JsonKV{K: "model_classes", V: pyx.JsonObj{}})
	}
	deadline := ledgerpkg.Monotonic(e) + budget
	cursor := ColPyInt(ColGet(progress, "cursor"))
	if cursor < 0 {
		store.ColFail("pretool_cursor_negative")
	}
	var ledger *colTailLedger
	for cursor < int64(len(files)) && ledgerpkg.Monotonic(e) < deadline {
		fp := files[cursor]
		cursor++
		uuid := colCanonicalSessionUUID(fp)
		if uuid == "" {
			uuid = fp
		}
		if seen[uuid] {
			continue // another copy of a session already priced
		}
		seen[uuid] = true
		if ledger == nil {
			if v, has := pyx.JsonObjGet(progress, "requests"); has {
				ledger = colTailLedgerOf(v)
			} else {
				ledger = colTailLedgerOf(pyx.JsonObj{})
			}
		}
		row := colTailPretoolRow(e, fp, start, end, ledger)
		if row == nil {
			continue
		}
		priced := ColTailPriceRows(c, [][]any{row}, 0)
		for _, k := range colOPCZero {
			// (metrics.get(key) or 0) + (priced.get(key) or 0): a walk resumed from
			// before unmessaged_tokens existed starts that key at zero.
			cur, add := ColGet(metrics, k), ColGet(priced, k)
			if !store.ColTruthy(cur) {
				cur = int64(0)
			}
			if !store.ColTruthy(add) {
				add = int64(0)
			}
			metrics = quality.JsonObjSet(metrics, k, colTailNumAdd(cur, add, "pretool_metrics_add"))
		}
		classes, ok := ColGet(metrics, "classes").(pyx.JsonObj)
		if !ok {
			store.ColFail("pretool_metrics_classes")
		}
		add := ColGet(priced, "classes").(pyx.JsonObj)
		for _, k := range ColOPCClasses {
			cur, has := pyx.JsonObjGet(classes, k)
			if !has {
				store.ColFail("pretool_metrics_classes_key")
			}
			classes = quality.JsonObjSet(classes, k, colTailNumAdd(cur, ColGet(add, k), "pretool_classes_add"))
		}
		metrics = quality.JsonObjSet(metrics, "classes", classes)
		into, ok := ColGet(metrics, "model_classes").(pyx.JsonObj)
		if !ok {
			store.ColFail("pretool_metrics_model_classes")
		}
		metrics = quality.JsonObjSet(metrics, "model_classes", colLFLMerge(into, ColGet(priced, "model_classes"), 1.0))
	}
	if ledger != nil {
		progress = quality.JsonObjSet(progress, "requests", ledger.obj())
	}
	progress = quality.JsonObjSet(progress, "metrics", metrics)
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]any, len(keys))
	for i, k := range keys {
		list[i] = k
	}
	progress = quality.JsonObjSet(progress, "cursor", cursor)
	progress = quality.JsonObjSet(progress, "seen", list)
	return progress, cursor >= int64(len(files))
}

// colTailUsable is own_price_card._usable(facade, metrics).
func colTailUsable(e *store.ColEnv, m pyx.JsonObj) bool {
	num := func(k string) float64 {
		v, has := pyx.JsonObjGet(m, k)
		f, ok := ColTailNum(v, "pretool_usable_number")
		if !has || !ok {
			store.ColFail("pretool_usable")
		}
		return f
	}
	return num("sessions") >= float64(colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100)) &&
		num("api_calls") > 0 && num("flat_usd") > 0
}

// colTailFillClasses is own_price_card._fill_classes(facade, state, budget, tier).
func colTailFillClasses(e *store.ColEnv, c *dbcore.DbCtx, state pyx.JsonObj, budget float64) pyx.JsonObj {
	w, isList := ColGet(state, "window").([]any)
	if !isList || len(w) != 2 {
		return quality.JsonObjSet(state, "classes_status", "unavailable")
	}
	fill, isDict := ColGet(state, "class_fill").(pyx.JsonObj)
	var fm pyx.JsonObj
	fmDict := false
	if isDict {
		fm, fmDict = ColGet(fill, "metrics").(pyx.JsonObj)
	}
	if isDict && fmDict {
		if _, has := pyx.JsonObjGet(fm, "model_classes"); !has {
			isDict = false // a fill started before per-model evidence cannot be resumed
		}
	}
	if !isDict || !fmDict {
		fill = pyx.JsonObj{{K: "cursor", V: int64(0)}, {K: "seen", V: []any{}}, {K: "metrics", V: colTailBlank()}}
	}
	start, ok1 := w[0].(string)
	end, ok2 := w[1].(string)
	if !ok1 || !ok2 {
		store.ColFail("pretool_fill_window_type")
	}
	fill, done := colTailWalk(e, c, fill, start, end, budget)
	if !done {
		return quality.JsonObjSet(state, "class_fill", fill)
	}
	kept := make(pyx.JsonObj, 0, len(state))
	for _, kv := range state {
		if kv.K != "class_fill" {
			kept = append(kept, kv)
		}
	}
	state = kept
	sm, ok := ColGet(state, "metrics").(pyx.JsonObj)
	if !ok {
		store.ColFail("pretool_fill_state_metrics")
	}
	fm = ColGet(fill, "metrics").(pyx.JsonObj)
	old, ok1 := ColTailNum(ColGet(sm, "flat_usd"), "pretool_fill_flat")
	nw, ok2 := ColTailNum(ColGet(fm, "flat_usd"), "pretool_fill_flat")
	if !ok1 || !ok2 {
		store.ColFail("pretool_fill_flat_type")
	}
	if old > 0 && nw > 0 && math.Abs(nw-old) <= 0.02*old {
		scale := old / nw
		fc, ok := ColGet(fm, "classes").(pyx.JsonObj)
		if !ok {
			store.ColFail("pretool_fill_classes")
		}
		classes := make(pyx.JsonObj, 0, len(ColOPCClasses))
		for _, k := range ColOPCClasses {
			v, has := pyx.JsonObjGet(fc, k)
			f, isNum := ColTailNum(v, "pretool_fill_class_number")
			if !has || !isNum {
				store.ColFail("pretool_fill_class")
			}
			classes = append(classes, pyx.JsonKV{K: k, V: f * scale})
		}
		sm = quality.JsonObjSet(sm, "classes", classes)
		sm = quality.JsonObjSet(sm, "model_classes", ColLFLScale(ColGet(fm, "model_classes"), scale))
		state = quality.JsonObjSet(state, "metrics", sm)
		return quality.JsonObjSet(state, "classes_filled_at", colTailNowISO())
	}
	return quality.JsonObjSet(state, "classes_status", "unavailable")
}

// colTailPretoolAnchor is own_price_card.anchor_step(facade, budget). Its
// "error" outcomes (no write) are the read failures; any other exception of
// the Python step is a hand-off.
func colTailPretoolAnchor(e *store.ColEnv) {
	path := filepath.Join(e.SnapDir, ColTailPretoolFile)
	state := pyx.JsonObj{}
	if _, err := os.Stat(path); err == nil {
		v, ok := ColTailReadJSON(path, "pretool_anchor_json")
		if !ok {
			return // except Exception: "error"
		}
		if o, isDict := v.(pyx.JsonObj); isDict && ledgerpkg.ColCtdJSONEqInt(ColGet(o, "activity_basis"), 1) {
			state = o
		}
	}
	start, end, hasWindow := ColTailPretoolWindow(e)
	if hasWindow && !colTailWindowEq(ColGet(state, "window"), start, end) {
		state = pyx.JsonObj{}
	}
	if ledgerpkg.ColCtdJSONEqStr(ColGet(state, "status"), "building") {
		if m, isDict := ColGet(state, "metrics").(pyx.JsonObj); isDict {
			if _, has := pyx.JsonObjGet(m, "model_classes"); !has {
				state = pyx.JsonObj{}
			}
		}
	}
	if ledgerpkg.ColCtdJSONEqStr(ColGet(state, "status"), "unavailable") {
		return
	}
	budget := 5.0
	if e.Drain == "full" {
		budget = 3600.0
	}
	c := colTailPriceCtx(e)
	if ledgerpkg.ColCtdJSONEqStr(ColGet(state, "status"), "pinned") {
		metrics := ColGet(state, "metrics")
		if !store.ColTruthy(metrics) {
			metrics = pyx.JsonObj{}
		}
		if colTailClassesOf(metrics) && store.ColTruthy(ColGet(metrics.(pyx.JsonObj), "model_classes")) {
			return
		}
		if ledgerpkg.ColCtdJSONEqStr(ColGet(state, "classes_status"), "unavailable") {
			return
		}
		_ = ColTailWriteBaselineState(path, colTailFillClasses(e, c, state, budget)) // OSError: "error"
		return
	}
	if !hasWindow {
		return // "no_baseline"
	}
	if !colTailWindowEq(ColGet(state, "window"), start, end) || !ColTailFlatRatesEq(ColGet(state, "rates")) {
		state = pyx.JsonObj{{K: "status", V: "building"}, {K: "window", V: []any{start, end}}, {K: "rates", V: ColTailFlatRatesObj()},
			{K: "activity_basis", V: int64(1)}, {K: "cursor", V: int64(0)}, {K: "seen", V: []any{}}, {K: "metrics", V: colTailBlank()}}
	}
	state, done := colTailWalk(e, c, state, start, end, budget)
	if done {
		m := ColGet(state, "metrics").(pyx.JsonObj)
		status := "unavailable"
		if colTailUsable(e, m) {
			status = "pinned"
		}
		state = pyx.JsonObj{{K: "status", V: status}, {K: "window", V: []any{start, end}}, {K: "rates", V: ColTailFlatRatesObj()},
			{K: "activity_basis", V: int64(1)}, {K: "metrics", V: m},
			{K: "label", V: "your earliest tracked month (" + start + " to " + end + ")"},
			{K: "pinned_at", V: colTailNowISO()}}
	}
	_ = ColTailWriteBaselineState(path, state)
}
