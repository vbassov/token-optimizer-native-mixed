package collect

// col_parse.go (P2): sessions._parse_session_jsonl(path) for `tokopt collect`,
// in process: the native "session" projection + transcript.ComputeSession
// (compute.go / session.go) with the context of col_ctx.go, the
// need_models rounds of native_compute._prepare_specs (_MODEL_ROUNDS_MAX),
// and the topic step of native_compute.session (native_compute.py:415-435)
// done natively: sessions._extract_topic (286-331), quality_archive.
// _task_user_text / _command_task_text (146-220), runtime._strip_ansi
// (566-574) and credential_patterns.redact_credentials (redact.go).
//
// Also the request-usage helpers P3 merges with: _empty_model_buckets (455),
// _net_request_is_empty (461), _request_local_day (444),
// _aggregate_request_usage (469-531), _daily_usage_from_merged (1786-1803)
// and trends._compute_call_gap_stats (as session.go's gapStats).

import (
	"encoding/json"
	"math"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- topic ---------------------------------------------------------------------------

// ---- request usage -----------------------------------------------------------------

var colBucketFields = []string{"inp", "out", "cr", "cc", "cc_1h", "cc_5m"}

// colEmptyModelBuckets is _empty_model_buckets().
func colEmptyModelBuckets() pyx.JsonObj {
	return pyx.JsonObj{{K: "fresh_input", V: int64(0)}, {K: "cache_read", V: int64(0)}, {K: "cache_create", V: int64(0)},
		{K: "cache_create_1h", V: int64(0)}, {K: "cache_create_5m", V: int64(0)}, {K: "output", V: int64(0)}}
}

// ColPyInt is int(v or 0) for a decoded or Go-built number.
func ColPyInt(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) >= 1<<63 {
			store.ColFail("usage_int_of_float")
		}
		return int64(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				store.ColFail("usage_int_overflow")
			}
			return n
		}
		return ColPyInt(pyx.FloatOf(x))
	}
	store.ColFail("usage_int_of_type")
	return 0
}

// colNetRequestIsEmpty is _net_request_is_empty(u).
func colNetRequestIsEmpty(u pyx.JsonObj) bool {
	if pyx.PtQTruthy(pyx.PtQGet(u, "n", int64(1))) {
		return false
	}
	for _, f := range colBucketFields {
		if ColPyInt(pyx.PtQGet(u, f, nil)) != 0 {
			return false
		}
	}
	return true
}

// colAddBuckets adds a request's usage to a model bucket (ordered dict).
func colAddBuckets(b pyx.JsonObj, inp, cr, cc, cc1h, cc5m, out int64) {
	for i, d := range []int64{inp, cr, cc, cc1h, cc5m, out} {
		b[i].V = b[i].V.(int64) + d
	}
}

// colGetOrAdd is d.setdefault(k, make()).
func colGetOrAdd(d *pyx.JsonObj, k string, mk func() any) any {
	for _, kv := range *d {
		if kv.K == k {
			return kv.V
		}
	}
	v := mk()
	*d = append(*d, pyx.JsonKV{K: k, V: v})
	return v
}

// colPyObjRef is a pyx.JsonObj that can grow in place inside another pyx.JsonObj.
type colPyObjRef struct{ o pyx.JsonObj }

// colDailyUsageFromMerged is _daily_usage_from_merged(merged).
func colDailyUsageFromMerged(merged pyx.JsonObj) pyx.JsonObj {
	combined := pyx.JsonObj{}
	refs := map[string]*colPyObjRef{}
	for _, kv := range merged {
		u, ok := kv.V.(pyx.JsonObj)
		if !ok {
			store.ColFail("request_usage_not_dict")
		}
		if colNetRequestIsEmpty(u) {
			continue
		}
		day := "undated" // UNDATED_USAGE_KEY
		if dv := pyx.PtQGet(u, "day", nil); pyx.PtQTruthy(dv) {
			s, isStr := dv.(string)
			if !isStr {
				store.ColFail("request_day_not_str")
			}
			day = s
		}
		model := "unknown"
		if mv := pyx.PtQGet(u, "model", nil); pyx.PtQTruthy(mv) {
			s, isStr := mv.(string)
			if !isStr {
				store.ColFail("request_model_not_str")
			}
			model = s
		}
		ref, ok := refs[day]
		if !ok {
			ref = &colPyObjRef{}
			refs[day] = ref
			combined = append(combined, pyx.JsonKV{K: day, V: nil})
		}
		b := colGetOrAdd(&ref.o, model, func() any { return colEmptyModelBuckets() }).(pyx.JsonObj)
		colAddBuckets(b, ColPyInt(pyx.PtQGet(u, "inp", nil)), ColPyInt(pyx.PtQGet(u, "cr", nil)), ColPyInt(pyx.PtQGet(u, "cc", nil)),
			ColPyInt(pyx.PtQGet(u, "cc_1h", nil)), ColPyInt(pyx.PtQGet(u, "cc_5m", nil)), ColPyInt(pyx.PtQGet(u, "out", nil)))
	}
	for i := range combined {
		combined[i].V = refs[combined[i].K].o
	}
	return combined
}
