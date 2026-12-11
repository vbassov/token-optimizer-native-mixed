//go:build windows

package ledger

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const SsSCKey = "subagentPromptCacheTtl" // _SUBAGENT_CACHE_KEY

const ssSCMarkerName = "subagent_cache_state.json" // _SUBAGENT_CACHE_MARKER_NAME

const SsSCVerdictName = "subagent_cache_verdict.json" // _SUBAGENT_CACHE_VERDICT_NAME

const SsSCScanLockName = "subagent_cache_scan.lock" // _SUBAGENT_CACHE_SCAN_LOCK_NAME

const SsSCScanToken = "TO_SUBAGENT_CACHE_SCAN_TOKEN" // _SUBAGENT_CACHE_SCAN_TOKEN_ENV

const SsSCEnv = "TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H"

const SsSCLockStale = 300 // _SUBAGENT_CACHE_SCAN_LOCK_STALE

const SsSCVerdictAge = 86400 // _SUBAGENT_CACHE_VERDICT_MAX_AGE

const SsSCMinRequests = 200 // _SUBAGENT_CACHE_TRIPWIRE_MIN_REQUESTS

const ssSCMargin = 1.15 // _SUBAGENT_CACHE_AUTO_ENABLE_MARGIN

const SsRecsRecordName = "usage_recommendations.json" // _RECS_RECORD_NAME

// SsSCEnvWord is str(os.environ.get(ENV)).strip().lower() ("" and false when unset).
func SsSCEnvWord(c *settings.SsCtx, key string) (string, bool) {
	raw, set := c.Env.Getenv(key)
	if !set {
		return "", false
	}
	return pyx.PtQLower(pyx.StripSpace(raw)), true
}

// SsSCState is (marker or {}).get("state") as a str ("" for anything else).
func SsSCState(marker pyx.JsonObj) string {
	v, _ := pyx.JsonObjGet(marker, "state")
	s, _ := v.(string)
	return s
}

// SsSCReadMarker is _subagent_cache_read_marker() (nil: None).
func SsSCReadMarker(c *settings.SsCtx) pyx.JsonObj {
	f := platform.PtQReadJSON(filepath.Join(c.Snap, ssSCMarkerName), false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	o, _ := f.V.(pyx.JsonObj)
	return o
}

// SsSCWriteMarker is _subagent_cache_write_marker(record): json.dump to a
// mkstemp sibling, then os.replace. Never raises.
func SsSCWriteMarker(c *settings.SsCtx, rec pyx.JsonObj) {
	SsMiscWriteJSONAtomic(filepath.Join(c.Snap, ssSCMarkerName), rec, ".subagent_cache.")
}

// SsMiscWriteJSONAtomic is _subagent_cache_write_json_atomic(path, record, prefix)
// (the mkstemp prefix is Python's; the temp name is platform.WriteFileAtomic's).
func SsMiscWriteJSONAtomic(path string, rec pyx.JsonObj, prefix string) {
	_ = prefix
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, pyx.JsonDumps(rec, true, false), 0o600)
}

// SsSCJudge is _subagent_cache_judge_payoff(payoff).
func SsSCJudge(payoff pyx.JsonObj) pyx.JsonObj {
	get := func(k string) any { v, _ := pyx.JsonObjGet(payoff, k); return v }
	n := SsPyIntOr(get("subagent_requests"), 0)
	days := SsPyIntOr(get("window_days"), 30)
	if n < SsSCMinRequests {
		return pyx.JsonObj{{K: "decision", V: "not-enough-data"}, {K: "reason", V: "not enough data: " + strconv.FormatInt(n, 10) +
			" subagent requests in the last " + strconv.FormatInt(days, 10) + " days, need " + strconv.Itoa(SsSCMinRequests)}}
	}
	saved := SsPyFloatOr(get("savings_usd_est"))
	premium := SsPyFloatOr(get("extra_write_cost_usd_est"))
	if saved > 0 && saved >= ssSCMargin*premium {
		tokens := SsPyIntOr(get("missed_read_tokens"), 0) + SsPyIntOr(get("realized_read_tokens"), 0)
		return pyx.JsonObj{{K: "decision", V: "recommend"}, {K: "tokens", V: tokens}, {K: "days", V: days},
			{K: "reason", V: "pays: saved $" + SsFmt2(saved) + " vs premium $" + SsFmt2(premium)}}
	}
	return pyx.JsonObj{{K: "decision", V: "would-not-pay"},
		{K: "reason", V: "would not pay: saved $" + SsFmt2(saved) + " vs premium $" + SsFmt2(premium)}}
}

// SsRecsReadRecord is _recs_read_record() (nil: None).
func SsRecsReadRecord(c *settings.SsCtx) pyx.JsonObj {
	f := platform.PtQReadJSON(filepath.Join(c.Snap, SsRecsRecordName), false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	rec, ok := f.V.(pyx.JsonObj)
	if !ok {
		return nil
	}
	schema, _ := pyx.JsonObjGet(rec, "schema")
	items, _ := pyx.JsonObjGet(rec, "items")
	if _, isList := items.([]any); !isList || !SsPyEq(schema, int64(1)) {
		return nil
	}
	return rec
}

// SsPyIntOr is int(v or def); a ValueError / TypeError / OverflowError
// escapes the helper (dbcore.SsMiscAbort).
func SsPyIntOr(v any, def int64) int64 {
	if !pyx.PtQTruthy(v) {
		return def
	}
	switch x := v.(type) {
	case bool:
		return 1 // truthy
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				pyx.PtQFail("int outside int64")
			}
			return n
		}
		return ssPyIntOfFloat(pyx.FloatOf(x))
	case float64:
		return ssPyIntOfFloat(x)
	case int64:
		return x
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual str")
		}
		if !valid {
			SsMiscAbortNow()
		}
		return n
	}
	SsMiscAbortNow() // TypeError
	return 0
}

func ssPyIntOfFloat(f float64) int64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		SsMiscAbortNow() // ValueError / OverflowError
	}
	return pyx.TruncInt(f)
}

// SsPyFloatOr is float(v or 0.0); errors escape (dbcore.SsMiscAbort).
func SsPyFloatOr(v any) float64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		SsMiscAbortNow()
	}
	return f
}

// SsFmt2 is f"{x:.2f}".
func SsFmt2(x float64) string {
	switch {
	case math.IsNaN(x):
		return "nan"
	case math.IsInf(x, 1):
		return "inf"
	case math.IsInf(x, -1):
		return "-inf"
	}
	return strconv.FormatFloat(x, 'f', 2, 64)
}

// SsPyEq is a == b for decoded JSON scalars (numbers compare by value,
// bool counts as 0/1). Containers are not compared here.
func SsPyEq(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if sa, ok := a.(string); ok {
		sb, ok2 := b.(string)
		return ok2 && sa == sb
	}
	if _, ok := b.(string); ok {
		return false
	}
	isCont := func(v any) bool {
		switch v.(type) {
		case []any, pyx.JsonObj, map[string]any:
			return true
		}
		return false
	}
	switch ca, cb := isCont(a), isCont(b); {
	case ca && cb:
		pyx.PtQFail("== on two containers")
	case ca || cb:
		return false // a list / dict never equals a number or bool
	}
	na, oka := pyx.PtQNumOf(a)
	nb, okb := pyx.PtQNumOf(b)
	if !oka || !okb {
		pyx.PtQFail("== on an unexpected type")
	}
	if !na.IsF && !nb.IsF {
		return na.I == nb.I
	}
	return na.Float() == nb.Float()
}
