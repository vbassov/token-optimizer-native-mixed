package collect

// col_tail_price.go: the pricing the two anchor steps write into
// workload_anchor.json and workload_anchor_pretool.json.
//   - own_price_card.price_rows (savings._price_parent_rows)
//   - like_for_like: model_key, empty_classes, add_parts, merge_model_classes,
//     scale_model_classes, total_tokens, _class_vector_from_row,
//     rows_to_model_classes
//   - savings._write_baseline_state
// Prices go through the dashboard's pricing layer (db_pricing_core.go), which
// wraps the collect price table; its hand-offs are pyx.Fail.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// own_price_card.CLASSES and like_for_like._CLASSES.
var (
	OPCClasses    = []string{"input", "output", "cache_read", "cache_write"}
	ColLFLClasses = []string{"fresh_input", "cache_read", "cache_create_5m", "cache_create_1h", "output", "unsplit"}
)

// colTailPriceCtx is the pricing context of this collect (the facade's
// environment, the configured tier).
func colTailPriceCtx(e *store.ColEnv) *dbcore.Ctx {
	return &dbcore.Ctx{Home: e.Home, ClaudeDir: e.ClaudeDir, SnapshotDir: e.SnapDir, RuntimeDir: e.ClaudeDir,
		TrendsDB: e.TrendsPath, Env: e.Env, Now: time.Now, Loc: time.Local,
		Getenv: func(k string) string { v, _ := e.LookupEnv(k); return v }, Warn: e.Warning}
}

// TailFlatRatesObj is measure._WEIGHT_POOL_FLAT_RATES as a dict.
func TailFlatRatesObj() pyx.Dict {
	o := make(pyx.Dict, 0, len(colTailFlatRates))
	for _, r := range colTailFlatRates {
		o = append(o, pyx.DictItem{K: r.k, V: r.v})
	}
	return o
}

// colTailNowISO is datetime.now().isoformat() (local, naive).
func colTailNowISO() string { return ledger.ColCtdISO(colTailLocalWall(time.Now().UnixMicro())) }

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
		store.ColFail("like_for_like_num_of_str") // float(<str>) is not reproduced
	case pyx.Dict, []any:
		return 0 // {} / [] are falsy; a non-empty container raises TypeError
	case map[string]any:
		store.ColFail("like_for_like_num_of_map")
	}
	f, ok := TailNum(v, "like_for_like_num")
	if !ok {
		store.ColFail("like_for_like_num_type")
	}
	return f
}

// colLFLModelKey is like_for_like.model_key(facade, model) ("" = None).
func colLFLModelKey(model string) string {
	if pyx.StripSpace(model) == "" {
		return ""
	}
	key, ok := prices.ColNormalizeModelName(model)
	if key == "sonnet_legacy" {
		key = "sonnet"
	}
	if ok && key != "" {
		return key
	}
	s := pyx.StripSpace(model)
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			store.ColFail("like_for_like_model_key_lower") // str.lower() of non-ASCII
		}
	}
	return strings.ToLower(s)
}

func colLFLEmpty() pyx.Dict {
	o := make(pyx.Dict, len(ColLFLClasses))
	for i, k := range ColLFLClasses {
		o[i] = pyx.DictItem{K: k, V: 0.0}
	}
	return o
}

// colLFLAdd is classes[key] += x for a dict this port built (float values).
func colLFLAdd(o pyx.Dict, key string, x float64) {
	for i := range o {
		if o[i].K == key {
			o[i].V = o[i].V.(float64) + x
			return
		}
	}
	panic("colLFLAdd: missing class " + key)
}

// colLFLAddParts is add_parts(classes, parts) (multiplier 1.0).
func colLFLAddParts(classes pyx.Dict, parts pyx.Dict) {
	cc := colLFLNum(ColGet(parts, "cache_create"))
	write1 := colLFLNum(ColGet(parts, "cache_create_1h"))
	write5 := colLFLNum(ColGet(parts, "cache_create_5m"))
	write5 += max(0.0, cc-write1-write5)
	colLFLAdd(classes, "fresh_input", (colLFLNum(ColGet(parts, "fresh_input"))+colLFLNum(ColGet(parts, "input")))*1.0)
	colLFLAdd(classes, "cache_read", colLFLNum(ColGet(parts, "cache_read"))*1.0)
	colLFLAdd(classes, "cache_create_5m", write5*1.0)
	colLFLAdd(classes, "cache_create_1h", write1*1.0)
	colLFLAdd(classes, "output", colLFLNum(ColGet(parts, "output"))*1.0)
	colLFLAdd(classes, "unsplit", colLFLNum(ColGet(parts, "unsplit"))*1.0)
}

// colLFLTotal is total_tokens(classes) for one class bucket.
func colLFLTotal(classes pyx.Dict) float64 {
	for _, kv := range classes {
		if _, isDict := kv.V.(pyx.Dict); isDict {
			store.ColFail("like_for_like_total_nested")
		}
	}
	items := make([]pyx.Num, len(ColLFLClasses))
	for i, k := range ColLFLClasses {
		items[i] = pyx.Fl(colLFLNum(ColGet(classes, k)))
	}
	return pyx.SumN(items...).Float() // CPython 3.12+ sum(): compensated
}

// colLFLMerge is merge_model_classes(into, extra, scale) -> into.
func colLFLMerge(into pyx.Dict, extra any, scale float64) pyx.Dict {
	ex, ok := extra.(pyx.Dict)
	if !ok {
		if _, isMap := extra.(map[string]any); isMap {
			store.ColFail("like_for_like_merge_map")
		}
		return into
	}
	for _, kv := range ex {
		parts, ok := kv.V.(pyx.Dict)
		if !ok {
			continue
		}
		var target pyx.Dict
		if v, has := pyx.DictGet(into, kv.K); has {
			t, isDict := v.(pyx.Dict)
			if !isDict {
				store.ColFail("like_for_like_merge_target") // target.get raises AttributeError
			}
			target = t
		} else {
			target = colLFLEmpty()
		}
		for _, key := range ColLFLClasses {
			cur := 0.0
			if v, has := pyx.DictGet(target, key); has {
				f, isNum := TailNum(v, "like_for_like_merge_number")
				if !isNum {
					store.ColFail("like_for_like_merge_value") // None/str + float raises TypeError
				}
				cur = f
			}
			target = quality.JsonObjSet(target, key, cur+colLFLNum(ColGet(parts, key))*scale)
		}
		into = quality.JsonObjSet(into, kv.K, target)
	}
	return into
}

// LFLScale is scale_model_classes(classes, scale).
func LFLScale(classes any, scale float64) pyx.Dict {
	return colLFLMerge(pyx.Dict{}, classes, scale)
}

// colLFLLoadsDict is `json.loads(raw) if raw else {}` with `except Exception: {}`:
// the decoded dict, or nil for anything else.
func colLFLLoadsDict(raw any) pyx.Dict {
	if !store.ColTruthy(raw) {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		if _, isBlob := raw.([]byte); isBlob {
			store.ColFail("like_for_like_json_blob")
		}
		return nil // json.loads(<number>) raises TypeError
	}
	v, err := pyx.Loads(s)
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			store.ColFail("like_for_like_json")
		}
		return nil
	}
	if _, isMap := v.(map[string]any); isMap {
		store.ColFail("like_for_like_json_map")
	}
	o, _ := v.(pyx.Dict)
	return o
}

// colLFLClassVector is _class_vector_from_row(facade, row).
func colLFLClassVector(row []any) pyx.Dict {
	fresh, write, read, output := colTailTokenVector(row[:5])
	classes := colLFLEmpty()
	classes = quality.JsonObjSet(classes, "fresh_input", fresh)
	write5, write1 := colLFLNum(row[2]), colLFLNum(row[3])
	recorded := write5 + write1
	if write > 0 && recorded > 0 {
		classes = quality.JsonObjSet(classes, "cache_create_5m", write*max(0.0, write5)/recorded)
		classes = quality.JsonObjSet(classes, "cache_create_1h", write*max(0.0, write1)/recorded)
	} else {
		classes = quality.JsonObjSet(classes, "cache_create_5m", write)
	}
	classes = quality.JsonObjSet(classes, "cache_read", read)
	return quality.JsonObjSet(classes, "output", output)
}

// colLFLRowsToModelClasses is rows_to_model_classes(facade, rows).
func colLFLRowsToModelClasses(rows [][]any) pyx.Dict {
	out := pyx.Dict{}
	for _, row := range rows {
		detailed := false
		if bd := colLFLLoadsDict(row[9]); len(bd) > 0 {
			for _, kv := range bd {
				key := colLFLModelKey(kv.K)
				parts, isDict := kv.V.(pyx.Dict)
				if key == "" || !isDict {
					continue
				}
				prior, _ := ColGet(out, key).(pyx.Dict)
				before := colLFLTotal(prior)
				target, has := ColGet(out, key).(pyx.Dict)
				if !has {
					target = colLFLEmpty()
					out = quality.JsonObjSet(out, key, target)
				}
				colLFLAddParts(target, parts)
				detailed = detailed || colLFLTotal(target) > before
			}
		}
		if detailed {
			continue
		}
		var weights pyx.Dict
		for _, idx := range []int{5, 6} {
			raw := colLFLLoadsDict(row[idx])
			if len(raw) == 0 {
				continue
			}
			w := pyx.Dict{}
			for _, kv := range raw {
				if k := colLFLModelKey(kv.K); k != "" {
					w = quality.JsonObjSet(w, k, colLFLNum(kv.V))
				}
			}
			weights = pyx.Dict{}
			for _, kv := range w {
				if kv.V.(float64) > 0 {
					weights = append(weights, kv)
				}
			}
			if len(weights) > 0 {
				break
			}
		}
		vector := colLFLClassVector(row)
		if len(weights) == 0 {
			fallback := colLFLModelKey(dbcore.PricingDefaultModel())
			if fallback == "" {
				fallback = "unknown"
			}
			weights = pyx.Dict{{K: fallback, V: 1.0}}
		}
		items := make([]pyx.Num, len(weights))
		for i, kv := range weights {
			items[i] = pyx.Fl(kv.V.(float64))
		}
		total := pyx.SumN(items...).Float() // sum(weights.values()): compensated
		if total == 0 {
			total = 1.0
		}
		for _, kv := range weights {
			target, has := ColGet(out, kv.K).(pyx.Dict)
			if !has {
				target = colLFLEmpty()
				out = quality.JsonObjSet(out, kv.K, target)
			}
			share := kv.V.(float64) / total
			for _, key := range ColLFLClasses {
				colLFLAdd(target, key, ColGet(vector, key).(float64)*share)
			}
		}
	}
	return out
}

// ---- own_price_card.price_rows --------------------------------------------------------

// TailPriceRows is price_rows(facade, rows, tier, api_calls_unknown) with the
// configured tier (nil = None for no rows).
func TailPriceRows(c *dbcore.Ctx, rows [][]any, apiCallsUnknown int64) pyx.Dict {
	if len(rows) == 0 {
		return nil
	}
	def := dbcore.PricingDefaultModel()
	var usd, flat, tokens, unmessaged float64
	var apiCalls, messages, billed int64
	classes := pyx.Dict{{K: "input", V: 0.0}, {K: "output", V: 0.0}, {K: "cache_read", V: 0.0}, {K: "cache_write", V: 0.0}}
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
		if !store.ColTruthy(r[8]) {
			unmessaged += fi + cw + cr + out
		}
		tokens += fi + cw + cr + out
		colLFLAdd(classes, "input", fi)
		colLFLAdd(classes, "output", out)
		colLFLAdd(classes, "cache_read", cr)
		colLFLAdd(classes, "cache_write", cw)
		flat += (fi*5.0 + out*25.0 + cr*0.50 + cw*6.25) / 1_000_000
		apiCalls += PyInt(r[7])
		if store.ColTruthy(r[8]) {
			messages += PyInt(r[8])
		}
		usage := store.ColSafeJSONDict(r[5])
		if len(usage) == 0 {
			usage = store.ColSafeJSONDict(r[6])
		}
		var grand int64
		for _, kv := range usage {
			if store.ColTruthy(kv.V) {
				grand += colTailPriceInt(kv.V)
			}
		}
		ifi, iout, icr, icw := pyx.TruncInt(fi), pyx.TruncInt(out), pyx.TruncInt(cr), pyx.TruncInt(cw)
		var cost float64
		if bd := store.ColSafeJSONDict(r[9]); len(bd) > 0 {
			cost = dbcore.PricingCostFromBreakdown(c, bd, "", nil, nil)
		} else if grand > 0 {
			cost = 0.0
			for _, kv := range usage {
				share := float64(colTailPriceInt(kv.V)) / float64(grand)
				if share <= 0 {
					continue
				}
				model := def
				if dbcore.PricingIsPriced(c, kv.K, "") {
					model = kv.K
				}
				cost += share * dbcore.PricingModelCost(c, model, ifi, iout, icr, icw, "", nil, nil, false)
			}
		} else {
			cost = dbcore.PricingModelCost(c, def, ifi, iout, icr, icw, "", nil, nil, false)
		}
		usd += cost
	}
	return pyx.Dict{{K: "sessions", V: billed}, {K: "usd", V: usd}, {K: "tokens", V: tokens}, {K: "flat_usd", V: flat},
		{K: "api_calls", V: apiCalls}, {K: "messages", V: messages}, {K: "classes", V: classes},
		{K: "unmessaged_tokens", V: unmessaged},
		{K: "model_classes", V: colLFLRowsToModelClasses(rows)}, {K: "api_calls_unknown", V: apiCallsUnknown}}
}

// MessagesComplete is own_price_card.messages_complete(arm): message counts
// can carry a before/after figure when every session has at least one and at
// most 5% of the arm's tokens sit on days with none recorded.
func MessagesComplete(arm pyx.Dict) bool {
	num := func(k string) float64 {
		f, _ := TailNum(ColGet(arm, k), "messages_complete_number")
		return f
	}
	messages := num("messages")
	return messages > 0 && messages >= num("sessions") && num("unmessaged_tokens") <= 0.05*num("tokens")
}

// colTailPriceInt is int(v or 0) for a usage share (int("<digits>") is not reproduced).
func colTailPriceInt(v any) int64 {
	if _, isStr := v.(string); isStr && v != "" {
		store.ColFail("price_rows_int_of_str")
	}
	if !store.ColTruthy(v) {
		return 0
	}
	return PyInt(v)
}

// ---- savings._write_baseline_state ------------------------------------------------------

// TailWriteBaselineState is _write_baseline_state(path, data): json.dump(indent=2)
// through a text-mode file (newlines become CRLF), mkstemp in the same folder, then
// os.replace. An error is the OSError the callers catch.
func TailWriteBaselineState(path string, data pyx.Dict) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return platform.WriteStringAtomic(path, strings.ReplaceAll(quality.JsonDumpsIndent(data, true), "\n", "\r\n"), 0o600)
}

// colTailNumAdd is `a + b` for two JSON numbers (int + int stays int).
func colTailNumAdd(a, b any, why string) any {
	ai, aInt := colTailIntOf(a)
	bi, bInt := colTailIntOf(b)
	if aInt && bInt {
		return ai + bi
	}
	af, ok1 := TailNum(a, why)
	bf, ok2 := TailNum(b, why)
	if !ok1 || !ok2 {
		store.ColFail(why) // TypeError: the step ends in "error"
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
		if pyx.NumberIsInt(x) {
			return PyInt(x), true
		}
	}
	return 0, false
}
