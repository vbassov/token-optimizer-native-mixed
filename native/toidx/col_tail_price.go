package main

// col_tail_price.go: the pricing the two anchor steps write into
// workload_anchor.json and workload_anchor_pretool.json.
//   - own_price_card.price_rows (savings._price_parent_rows)
//   - like_for_like: model_key, empty_classes, add_parts, merge_model_classes,
//     scale_model_classes, total_tokens, _class_vector_from_row,
//     rows_to_model_classes
//   - savings._write_baseline_state
// Prices go through the dashboard's pricing layer (db_pricing_core.go), which
// wraps the collect price table; its hand-offs are ptQFail.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// own_price_card.CLASSES and like_for_like._CLASSES.
var (
	colOPCClasses = []string{"input", "output", "cache_read", "cache_write"}
	colLFLClasses = []string{"fresh_input", "cache_read", "cache_create_5m", "cache_create_1h", "output", "unsplit"}
)

// colTailPriceCtx is the pricing context of this collect (the facade's
// environment, the configured tier).
func colTailPriceCtx(e *colEnv) *dbCtx {
	return &dbCtx{Home: e.Home, ClaudeDir: e.claudeDir, SnapshotDir: e.SnapDir, RuntimeDir: e.claudeDir,
		TrendsDB: e.TrendsPath, Env: e.ptQEnv, Now: time.Now, Loc: time.Local,
		Getenv: func(k string) string { v, _ := e.getenv(k); return v }, Warn: e.warn}
}

// colTailFlatRatesObj is measure._WEIGHT_POOL_FLAT_RATES as a dict.
func colTailFlatRatesObj() pyObj {
	o := make(pyObj, 0, len(colTailFlatRates))
	for _, r := range colTailFlatRates {
		o = append(o, pyKV{r.k, r.v})
	}
	return o
}

// colTailNowISO is datetime.now().isoformat() (local, naive).
func colTailNowISO() string { return colCtdISO(colTailLocalWall(time.Now().UnixMicro())) }

// ---- like_for_like ---------------------------------------------------------------------

// colLFLNum is like_for_like._num(value): float(value or 0.0), 0.0 on a TypeError / ValueError.
func colLFLNum(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		if x == "" {
			return 0
		}
		colFail("like_for_like_num_of_str") // float(<str>) is not reproduced
	case pyObj, []any:
		return 0 // {} / [] are falsy; a non-empty container raises TypeError
	case map[string]any:
		colFail("like_for_like_num_of_map")
	}
	f, ok := colTailNum(v, "like_for_like_num")
	if !ok {
		colFail("like_for_like_num_type")
	}
	return f
}

// colLFLModelKey is like_for_like.model_key(facade, model) ("" = None).
func colLFLModelKey(model string) string {
	if pyStrip(model) == "" {
		return ""
	}
	key, ok := colNormalizeModelName(model)
	if key == "sonnet_legacy" {
		key = "sonnet"
	}
	if ok && key != "" {
		return key
	}
	s := pyStrip(model)
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			colFail("like_for_like_model_key_lower") // str.lower() of non-ASCII
		}
	}
	return strings.ToLower(s)
}

func colLFLEmpty() pyObj {
	o := make(pyObj, len(colLFLClasses))
	for i, k := range colLFLClasses {
		o[i] = pyKV{k, 0.0}
	}
	return o
}

// colLFLAdd is classes[key] += x for a dict this port built (float values).
func colLFLAdd(o pyObj, key string, x float64) {
	for i := range o {
		if o[i].k == key {
			o[i].v = o[i].v.(float64) + x
			return
		}
	}
	panic("colLFLAdd: missing class " + key)
}

// colLFLAddParts is add_parts(classes, parts) (multiplier 1.0).
func colLFLAddParts(classes pyObj, parts pyObj) {
	cc := colLFLNum(colGet(parts, "cache_create"))
	write1 := colLFLNum(colGet(parts, "cache_create_1h"))
	write5 := colLFLNum(colGet(parts, "cache_create_5m"))
	write5 += max(0.0, cc-write1-write5)
	colLFLAdd(classes, "fresh_input", (colLFLNum(colGet(parts, "fresh_input"))+colLFLNum(colGet(parts, "input")))*1.0)
	colLFLAdd(classes, "cache_read", colLFLNum(colGet(parts, "cache_read"))*1.0)
	colLFLAdd(classes, "cache_create_5m", write5*1.0)
	colLFLAdd(classes, "cache_create_1h", write1*1.0)
	colLFLAdd(classes, "output", colLFLNum(colGet(parts, "output"))*1.0)
	colLFLAdd(classes, "unsplit", colLFLNum(colGet(parts, "unsplit"))*1.0)
}

// colLFLTotal is total_tokens(classes) for one class bucket.
func colLFLTotal(classes pyObj) float64 {
	for _, kv := range classes {
		if _, isDict := kv.v.(pyObj); isDict {
			colFail("like_for_like_total_nested")
		}
	}
	items := make([]pyNum, len(colLFLClasses))
	for i, k := range colLFLClasses {
		items[i] = pyFl(colLFLNum(colGet(classes, k)))
	}
	return pySumN(items...).float() // CPython 3.12+ sum(): compensated
}

// colLFLMerge is merge_model_classes(into, extra, scale) -> into.
func colLFLMerge(into pyObj, extra any, scale float64) pyObj {
	ex, ok := extra.(pyObj)
	if !ok {
		if _, isMap := extra.(map[string]any); isMap {
			colFail("like_for_like_merge_map")
		}
		return into
	}
	for _, kv := range ex {
		parts, ok := kv.v.(pyObj)
		if !ok {
			continue
		}
		var target pyObj
		if v, has := pyObjGet(into, kv.k); has {
			t, isDict := v.(pyObj)
			if !isDict {
				colFail("like_for_like_merge_target") // target.get raises AttributeError
			}
			target = t
		} else {
			target = colLFLEmpty()
		}
		for _, key := range colLFLClasses {
			cur := 0.0
			if v, has := pyObjGet(target, key); has {
				f, isNum := colTailNum(v, "like_for_like_merge_number")
				if !isNum {
					colFail("like_for_like_merge_value") // None/str + float raises TypeError
				}
				cur = f
			}
			target = pyObjSet(target, key, cur+colLFLNum(colGet(parts, key))*scale)
		}
		into = pyObjSet(into, kv.k, target)
	}
	return into
}

// colLFLScale is scale_model_classes(classes, scale).
func colLFLScale(classes any, scale float64) pyObj { return colLFLMerge(pyObj{}, classes, scale) }

// colLFLLoadsDict is `json.loads(raw) if raw else {}` with `except Exception: {}`:
// the decoded dict, or nil for anything else.
func colLFLLoadsDict(raw any) pyObj {
	if !colTruthy(raw) {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		if _, isBlob := raw.([]byte); isBlob {
			colFail("like_for_like_json_blob")
		}
		return nil // json.loads(<number>) raises TypeError
	}
	v, err := pyJSONLoads(s)
	if err != nil {
		if errors.Is(err, errPyJSONUnsure) {
			colFail("like_for_like_json")
		}
		return nil
	}
	if _, isMap := v.(map[string]any); isMap {
		colFail("like_for_like_json_map")
	}
	o, _ := v.(pyObj)
	return o
}

// colLFLClassVector is _class_vector_from_row(facade, row).
func colLFLClassVector(row []any) pyObj {
	fresh, write, read, output := colTailTokenVector(row[:5])
	classes := colLFLEmpty()
	classes = pyObjSet(classes, "fresh_input", fresh)
	write5, write1 := colLFLNum(row[2]), colLFLNum(row[3])
	recorded := write5 + write1
	if write > 0 && recorded > 0 {
		classes = pyObjSet(classes, "cache_create_5m", write*max(0.0, write5)/recorded)
		classes = pyObjSet(classes, "cache_create_1h", write*max(0.0, write1)/recorded)
	} else {
		classes = pyObjSet(classes, "cache_create_5m", write)
	}
	classes = pyObjSet(classes, "cache_read", read)
	return pyObjSet(classes, "output", output)
}

// colLFLRowsToModelClasses is rows_to_model_classes(facade, rows).
func colLFLRowsToModelClasses(rows [][]any) pyObj {
	out := pyObj{}
	for _, row := range rows {
		detailed := false
		if bd := colLFLLoadsDict(row[9]); len(bd) > 0 {
			for _, kv := range bd {
				key := colLFLModelKey(kv.k)
				parts, isDict := kv.v.(pyObj)
				if key == "" || !isDict {
					continue
				}
				prior, _ := colGet(out, key).(pyObj)
				before := colLFLTotal(prior)
				target, has := colGet(out, key).(pyObj)
				if !has {
					target = colLFLEmpty()
					out = pyObjSet(out, key, target)
				}
				colLFLAddParts(target, parts)
				detailed = detailed || colLFLTotal(target) > before
			}
		}
		if detailed {
			continue
		}
		var weights pyObj
		for _, idx := range []int{5, 6} {
			raw := colLFLLoadsDict(row[idx])
			if len(raw) == 0 {
				continue
			}
			w := pyObj{}
			for _, kv := range raw {
				if k := colLFLModelKey(kv.k); k != "" {
					w = pyObjSet(w, k, colLFLNum(kv.v))
				}
			}
			weights = pyObj{}
			for _, kv := range w {
				if kv.v.(float64) > 0 {
					weights = append(weights, kv)
				}
			}
			if len(weights) > 0 {
				break
			}
		}
		vector := colLFLClassVector(row)
		if len(weights) == 0 {
			fallback := colLFLModelKey(dbPricingDefaultModel())
			if fallback == "" {
				fallback = "unknown"
			}
			weights = pyObj{{fallback, 1.0}}
		}
		items := make([]pyNum, len(weights))
		for i, kv := range weights {
			items[i] = pyFl(kv.v.(float64))
		}
		total := pySumN(items...).float() // sum(weights.values()): compensated
		if total == 0 {
			total = 1.0
		}
		for _, kv := range weights {
			target, has := colGet(out, kv.k).(pyObj)
			if !has {
				target = colLFLEmpty()
				out = pyObjSet(out, kv.k, target)
			}
			share := kv.v.(float64) / total
			for _, key := range colLFLClasses {
				colLFLAdd(target, key, colGet(vector, key).(float64)*share)
			}
		}
	}
	return out
}

// ---- own_price_card.price_rows --------------------------------------------------------

// colTailPriceRows is price_rows(facade, rows, tier, api_calls_unknown) with the
// configured tier (nil = None for no rows).
func colTailPriceRows(c *dbCtx, rows [][]any, apiCallsUnknown int64) pyObj {
	if len(rows) == 0 {
		return nil
	}
	def := dbPricingDefaultModel()
	var usd, flat, tokens, unmessaged float64
	var apiCalls, messages, billed int64
	classes := pyObj{{"input", 0.0}, {"output", 0.0}, {"cache_read", 0.0}, {"cache_write", 0.0}}
	for _, r := range rows {
		fi, cw, cr, out := colTailTokenVector(r[:5])
		if fi+cw+cr+out <= 0 {
			// No usage on this day: usually a resume, fork or teleport copy whose
			// requests another transcript already counted, but it can also be a
			// real prompt with no billed reply. Its dollars are absent, so its
			// messages and calls stay out of the ratio too.
			continue
		}
		billed++
		if !colTruthy(r[8]) {
			unmessaged += fi + cw + cr + out
		}
		tokens += fi + cw + cr + out
		colLFLAdd(classes, "input", fi)
		colLFLAdd(classes, "output", out)
		colLFLAdd(classes, "cache_read", cr)
		colLFLAdd(classes, "cache_write", cw)
		flat += (fi*5.0 + out*25.0 + cr*0.50 + cw*6.25) / 1_000_000
		apiCalls += colPyInt(r[7])
		if colTruthy(r[8]) {
			messages += colPyInt(r[8])
		}
		usage := colSafeJSONDict(r[5])
		if len(usage) == 0 {
			usage = colSafeJSONDict(r[6])
		}
		var grand int64
		for _, kv := range usage {
			if colTruthy(kv.v) {
				grand += colTailPriceInt(kv.v)
			}
		}
		ifi, iout, icr, icw := pyTruncInt(fi), pyTruncInt(out), pyTruncInt(cr), pyTruncInt(cw)
		var cost float64
		if bd := colSafeJSONDict(r[9]); len(bd) > 0 {
			cost = dbPricingCostFromBreakdown(c, bd, "", nil, nil)
		} else if grand > 0 {
			cost = 0.0
			for _, kv := range usage {
				share := float64(colTailPriceInt(kv.v)) / float64(grand)
				if share <= 0 {
					continue
				}
				model := def
				if dbPricingIsPriced(c, kv.k, "") {
					model = kv.k
				}
				cost += share * dbPricingModelCost(c, model, ifi, iout, icr, icw, "", nil, nil, false)
			}
		} else {
			cost = dbPricingModelCost(c, def, ifi, iout, icr, icw, "", nil, nil, false)
		}
		usd += cost
	}
	return pyObj{{"sessions", billed}, {"usd", usd}, {"tokens", tokens}, {"flat_usd", flat},
		{"api_calls", apiCalls}, {"messages", messages}, {"classes", classes},
		{"unmessaged_tokens", unmessaged},
		{"model_classes", colLFLRowsToModelClasses(rows)}, {"api_calls_unknown", apiCallsUnknown}}
}

// colMessagesComplete is own_price_card.messages_complete(arm): message counts
// can carry a before/after figure when every session has at least one and at
// most 5% of the arm's tokens sit on days with none recorded.
func colMessagesComplete(arm pyObj) bool {
	num := func(k string) float64 {
		f, _ := colTailNum(colGet(arm, k), "messages_complete_number")
		return f
	}
	messages := num("messages")
	return messages > 0 && messages >= num("sessions") && num("unmessaged_tokens") <= 0.05*num("tokens")
}

// colTailPriceInt is int(v or 0) for a usage share (int("<digits>") is not reproduced).
func colTailPriceInt(v any) int64 {
	if _, isStr := v.(string); isStr && v != "" {
		colFail("price_rows_int_of_str")
	}
	if !colTruthy(v) {
		return 0
	}
	return colPyInt(v)
}

// ---- savings._write_baseline_state ------------------------------------------------------

// colTailWriteBaselineState is _write_baseline_state(path, data): json.dump(indent=2)
// through a text-mode file (newlines become CRLF), mkstemp in the same folder, then
// os.replace. An error is the OSError the callers catch.
func colTailWriteBaselineState(path string, data pyObj) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".baseline_state-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	text := strings.ReplaceAll(pyDumpsIndent(data, true), "\n", "\r\n")
	_, werr := f.WriteString(text)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// colTailNumAdd is `a + b` for two JSON numbers (int + int stays int).
func colTailNumAdd(a, b any, why string) any {
	ai, aInt := colTailIntOf(a)
	bi, bInt := colTailIntOf(b)
	if aInt && bInt {
		return ai + bi
	}
	af, ok1 := colTailNum(a, why)
	bf, ok2 := colTailNum(b, why)
	if !ok1 || !ok2 {
		colFail(why) // TypeError: the step ends in "error"
	}
	return af + bf
}

// colTailIntOf is v as a Python int (bool excluded); ok=false for anything else.
func colTailIntOf(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		if pyNumberIsInt(x) {
			return colPyInt(x), true
		}
	}
	return 0, false
}
