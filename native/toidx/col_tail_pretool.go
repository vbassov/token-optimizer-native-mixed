package main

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
)

// own_price_card._ZERO keys.
var colOPCZero = []string{"sessions", "usd", "tokens", "flat_usd", "api_calls", "messages", "unmessaged_tokens"}

// colMessagesBasis is own_price_card.MESSAGES_BASIS: how a baseline counts
// messages. 3: billed days only, undated multiday sessions missing. A baseline
// frozen under an older basis is re-counted from the ledger while it still
// holds the window (dbSvRouteLendMessages).
const colMessagesBasis = 3

// colTailBlank is own_price_card._blank() with the current messages_basis.
func colTailBlank() pyObj {
	return pyObj{{"sessions", int64(0)}, {"usd", 0.0}, {"tokens", 0.0}, {"flat_usd", 0.0},
		{"api_calls", int64(0)}, {"messages", int64(0)}, {"unmessaged_tokens", 0.0},
		{"classes", pyObj{{"input", 0.0}, {"output", 0.0}, {"cache_read", 0.0}, {"cache_write", 0.0}}},
		{"model_classes", pyObj{}}, {"messages_basis", int64(colMessagesBasis)}}
}

// colTailLedger is the in-memory claims ledger of a walk (progress["requests"]),
// in insertion order.
type colTailLedger struct {
	keys  []string
	known map[string]bool
	m     map[string]*colShare
}

// colTailLedgerOf is a stored ledger: {base key: _empty_share() layout}.
func colTailLedgerOf(v any) *colTailLedger {
	l := &colTailLedger{known: map[string]bool{}, m: map[string]*colShare{}}
	o, ok := v.(pyObj)
	if !ok {
		colFail("pretool_ledger_type")
	}
	for _, kv := range o {
		entry, ok := kv.v.(pyObj)
		if !ok || len(entry) != len(colShareFields)+1 {
			colFail("pretool_ledger_entry")
		}
		sh := &colShare{}
		for j, name := range colShareFields {
			n, isInt := colTailIntOf(entry[j].v)
			if entry[j].k != name || !isInt {
				colFail("pretool_ledger_entry")
			}
			sh.f[j] = n
		}
		n, isInt := colTailIntOf(entry[len(colShareFields)].v)
		if entry[len(colShareFields)].k != "n" || !isInt {
			colFail("pretool_ledger_entry")
		}
		sh.n = n
		if !l.known[kv.k] {
			l.known[kv.k] = true
			l.keys = append(l.keys, kv.k)
		}
		l.m[kv.k] = sh
	}
	return l
}

// netAndRecord is sessions._net_and_record(requests, ledger)[0].
func (l *colTailLedger) netAndRecord(requests *colReqs) *colReqs {
	net, _ := colNetAndRecord(requests, l.m)
	for _, k := range net.keys {
		if b, ok := colRequestBaseKey(k); ok && !l.known[b] {
			l.known[b] = true
			l.keys = append(l.keys, b) // ledger.setdefault(base, _empty_share())
		}
	}
	return net
}

func (l *colTailLedger) obj() pyObj {
	out := make(pyObj, 0, len(l.keys))
	for _, k := range l.keys {
		sh := l.m[k]
		entry := make(pyObj, 0, len(colShareFields)+1)
		for j, name := range colShareFields {
			entry = append(entry, pyKV{name, sh.f[j]})
		}
		out = append(out, pyKV{k, append(entry, pyKV{"n", sh.n})})
	}
	return out
}

// colTailPretoolRow is savings._pretool_session_row(filepath, start, end, ledger) (nil = None).
func colTailPretoolRow(e *colEnv, fp, start, end string, ledger *colTailLedger) []any {
	parsed := colParse(e, fp)
	if !colTruthy(parsed) {
		return nil
	}
	merged := colSessionMergedRequests(e, fp, parsed, colDepSessionSubagentFiles(e, fp))
	if merged == nil {
		return nil
	}
	window := newColReqs()
	for _, k := range merged.keys {
		u := merged.m[k]
		day := colGet(u, "day")
		if !colTruthy(day) {
			continue
		}
		s, ok := day.(string)
		if !ok {
			colFail("pretool_request_day_type") // str <= int raises TypeError
		}
		if start <= s && s <= end {
			window.set(k, u)
		}
	}
	// daily_metrics hold the parent's messages only, so only the parent's own
	// replayed replies leave them; a replayed delegated request is not a message.
	own := colReqsOf(colGet(parsed, "request_usage"))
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
	if !colTruthy(colGet(p, "api_calls")) && !colTruthy(colGet(p, "total_input_tokens")) &&
		!colTruthy(colGet(p, "total_output_tokens")) {
		return nil
	}
	return []any{colGet(p, "total_input_tokens"), colGet(p, "total_output_tokens"),
		colGet(p, "total_cache_create_5m"), colGet(p, "total_cache_create_1h"), colGet(p, "cache_hit_rate"),
		colDumps(colGet(p, "model_usage")), nil, colGet(p, "api_calls"), messages,
		colDumps(colGet(p, "model_usage_breakdown"))}
}

// colTailWalk is own_price_card._walk(facade, progress, start, end, budget, tier):
// the updated progress and whether every transcript is done.
func colTailWalk(e *colEnv, c *dbCtx, progress pyObj, start, end string, budget float64) (pyObj, bool) {
	all := colDepFindAllJSONL(e)
	files := make([]string, len(all))
	for i, f := range all {
		files[i] = f.Path
	}
	sort.Strings(files)
	seen := map[string]bool{}
	if sv := colGet(progress, "seen"); colTruthy(sv) {
		list, ok := sv.([]any)
		if !ok {
			colFail("pretool_seen_type")
		}
		for _, x := range list {
			s, ok := x.(string)
			if !ok {
				colFail("pretool_seen_item")
			}
			seen[s] = true
		}
	}
	mv, has := pyObjGet(progress, "metrics")
	metrics, isDict := mv.(pyObj)
	if !has || !isDict {
		colFail("pretool_progress_metrics")
	}
	if _, has := pyObjGet(metrics, "classes"); !has {
		metrics = append(metrics, pyKV{"classes", pyObj{{"input", 0.0}, {"output", 0.0}, {"cache_read", 0.0}, {"cache_write", 0.0}}})
	}
	if _, has := pyObjGet(metrics, "model_classes"); !has {
		metrics = append(metrics, pyKV{"model_classes", pyObj{}})
	}
	deadline := e.monotonic() + budget
	cursor := colPyInt(colGet(progress, "cursor"))
	if cursor < 0 {
		colFail("pretool_cursor_negative")
	}
	var ledger *colTailLedger
	for cursor < int64(len(files)) && e.monotonic() < deadline {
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
			if v, has := pyObjGet(progress, "requests"); has {
				ledger = colTailLedgerOf(v)
			} else {
				ledger = colTailLedgerOf(pyObj{})
			}
		}
		row := colTailPretoolRow(e, fp, start, end, ledger)
		if row == nil {
			continue
		}
		priced := colTailPriceRows(c, [][]any{row}, 0)
		for _, k := range colOPCZero {
			// (metrics.get(key) or 0) + (priced.get(key) or 0): a walk resumed from
			// before unmessaged_tokens existed starts that key at zero.
			cur, add := colGet(metrics, k), colGet(priced, k)
			if !colTruthy(cur) {
				cur = int64(0)
			}
			if !colTruthy(add) {
				add = int64(0)
			}
			metrics = pyObjSet(metrics, k, colTailNumAdd(cur, add, "pretool_metrics_add"))
		}
		classes, ok := colGet(metrics, "classes").(pyObj)
		if !ok {
			colFail("pretool_metrics_classes")
		}
		add := colGet(priced, "classes").(pyObj)
		for _, k := range colOPCClasses {
			cur, has := pyObjGet(classes, k)
			if !has {
				colFail("pretool_metrics_classes_key")
			}
			classes = pyObjSet(classes, k, colTailNumAdd(cur, colGet(add, k), "pretool_classes_add"))
		}
		metrics = pyObjSet(metrics, "classes", classes)
		into, ok := colGet(metrics, "model_classes").(pyObj)
		if !ok {
			colFail("pretool_metrics_model_classes")
		}
		metrics = pyObjSet(metrics, "model_classes", colLFLMerge(into, colGet(priced, "model_classes"), 1.0))
	}
	if ledger != nil {
		progress = pyObjSet(progress, "requests", ledger.obj())
	}
	progress = pyObjSet(progress, "metrics", metrics)
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]any, len(keys))
	for i, k := range keys {
		list[i] = k
	}
	progress = pyObjSet(progress, "cursor", cursor)
	progress = pyObjSet(progress, "seen", list)
	return progress, cursor >= int64(len(files))
}

// colTailUsable is own_price_card._usable(facade, metrics).
func colTailUsable(e *colEnv, m pyObj) bool {
	num := func(k string) float64 {
		v, has := pyObjGet(m, k)
		f, ok := colTailNum(v, "pretool_usable_number")
		if !has || !ok {
			colFail("pretool_usable")
		}
		return f
	}
	return num("sessions") >= float64(colTailIntEnv(e, "TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS", 100)) &&
		num("api_calls") > 0 && num("flat_usd") > 0
}

// colTailFillClasses is own_price_card._fill_classes(facade, state, budget, tier).
func colTailFillClasses(e *colEnv, c *dbCtx, state pyObj, budget float64) pyObj {
	w, isList := colGet(state, "window").([]any)
	if !isList || len(w) != 2 {
		return pyObjSet(state, "classes_status", "unavailable")
	}
	fill, isDict := colGet(state, "class_fill").(pyObj)
	var fm pyObj
	fmDict := false
	if isDict {
		fm, fmDict = colGet(fill, "metrics").(pyObj)
	}
	if isDict && fmDict {
		if _, has := pyObjGet(fm, "model_classes"); !has {
			isDict = false // a fill started before per-model evidence cannot be resumed
		}
	}
	if !isDict || !fmDict {
		fill = pyObj{{"cursor", int64(0)}, {"seen", []any{}}, {"metrics", colTailBlank()}}
	}
	start, ok1 := w[0].(string)
	end, ok2 := w[1].(string)
	if !ok1 || !ok2 {
		colFail("pretool_fill_window_type")
	}
	fill, done := colTailWalk(e, c, fill, start, end, budget)
	if !done {
		return pyObjSet(state, "class_fill", fill)
	}
	kept := make(pyObj, 0, len(state))
	for _, kv := range state {
		if kv.k != "class_fill" {
			kept = append(kept, kv)
		}
	}
	state = kept
	sm, ok := colGet(state, "metrics").(pyObj)
	if !ok {
		colFail("pretool_fill_state_metrics")
	}
	fm = colGet(fill, "metrics").(pyObj)
	old, ok1 := colTailNum(colGet(sm, "flat_usd"), "pretool_fill_flat")
	nw, ok2 := colTailNum(colGet(fm, "flat_usd"), "pretool_fill_flat")
	if !ok1 || !ok2 {
		colFail("pretool_fill_flat_type")
	}
	if old > 0 && nw > 0 && math.Abs(nw-old) <= 0.02*old {
		scale := old / nw
		fc, ok := colGet(fm, "classes").(pyObj)
		if !ok {
			colFail("pretool_fill_classes")
		}
		classes := make(pyObj, 0, len(colOPCClasses))
		for _, k := range colOPCClasses {
			v, has := pyObjGet(fc, k)
			f, isNum := colTailNum(v, "pretool_fill_class_number")
			if !has || !isNum {
				colFail("pretool_fill_class")
			}
			classes = append(classes, pyKV{k, f * scale})
		}
		sm = pyObjSet(sm, "classes", classes)
		sm = pyObjSet(sm, "model_classes", colLFLScale(colGet(fm, "model_classes"), scale))
		state = pyObjSet(state, "metrics", sm)
		return pyObjSet(state, "classes_filled_at", colTailNowISO())
	}
	return pyObjSet(state, "classes_status", "unavailable")
}

// colTailPretoolAnchor is own_price_card.anchor_step(facade, budget). Its
// "error" outcomes (no write) are the read failures; any other exception of
// the Python step is a hand-off.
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
	budget := 5.0
	if e.Drain == "full" {
		budget = 3600.0
	}
	c := colTailPriceCtx(e)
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
		_ = colTailWriteBaselineState(path, colTailFillClasses(e, c, state, budget)) // OSError: "error"
		return
	}
	if !hasWindow {
		return // "no_baseline"
	}
	if !colTailWindowEq(colGet(state, "window"), start, end) || !colTailFlatRatesEq(colGet(state, "rates")) {
		state = pyObj{{"status", "building"}, {"window", []any{start, end}}, {"rates", colTailFlatRatesObj()},
			{"activity_basis", int64(1)}, {"cursor", int64(0)}, {"seen", []any{}}, {"metrics", colTailBlank()}}
	}
	state, done := colTailWalk(e, c, state, start, end, budget)
	if done {
		m := colGet(state, "metrics").(pyObj)
		status := "unavailable"
		if colTailUsable(e, m) {
			status = "pinned"
		}
		state = pyObj{{"status", status}, {"window", []any{start, end}}, {"rates", colTailFlatRatesObj()},
			{"activity_basis", int64(1)}, {"metrics", m},
			{"label", "your earliest tracked month (" + start + " to " + end + ")"},
			{"pinned_at", colTailNowISO()}}
	}
	_ = colTailWriteBaselineState(path, state)
}
