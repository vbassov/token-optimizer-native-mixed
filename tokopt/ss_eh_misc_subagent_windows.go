//go:build windows

package main

// ss_eh_misc_subagent_windows.go: two ensure-health blocks from
// skills/token-optimizer/scripts/_measure/cache_policy.py:
//
//	subagent_cache  _subagent_cache_session_start_lines() with
//	                subagent_cache_enable(automatic=True), _subagent_cache_auto_gate,
//	                _subagent_cache_verdict_for, _subagent_cache_judge_payoff,
//	                _subagent_cache_record_decision, _subagent_cache_spawn_scan,
//	                the marker / settings readers and the O_EXCL scan lock.
//	recs_fresh      _recs_ensure_fresh() with _recs_read_record and
//	                _recs_spawn_refresh.
//
// ADVISE-ONLY is native: the marker is read, the cached verdict judged and
// recorded, the detached scan spawned. The paths that write settings.json
// (the TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1 opt-in automation and tripwire,
// the opt-out undo of a key Token Optimizer set) are in
// ss_misc2_subagent_windows.go. settings.json is read through the shared
// ssSettingsReadForWrite (it records the snapshot the writes merge against).

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssSCKey          = "subagentPromptCacheTtl"       // _SUBAGENT_CACHE_KEY
	ssSCMarkerName   = "subagent_cache_state.json"    // _SUBAGENT_CACHE_MARKER_NAME
	ssSCVerdictName  = "subagent_cache_verdict.json"  // _SUBAGENT_CACHE_VERDICT_NAME
	ssSCScanLockName = "subagent_cache_scan.lock"     // _SUBAGENT_CACHE_SCAN_LOCK_NAME
	ssSCScanToken    = "TO_SUBAGENT_CACHE_SCAN_TOKEN" // _SUBAGENT_CACHE_SCAN_TOKEN_ENV
	ssSCEnv          = "TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H"
	ssSCLockStale    = 300   // _SUBAGENT_CACHE_SCAN_LOCK_STALE
	ssSCVerdictAge   = 86400 // _SUBAGENT_CACHE_VERDICT_MAX_AGE
	ssSCMinRequests  = 200   // _SUBAGENT_CACHE_TRIPWIRE_MIN_REQUESTS
	ssSCMargin       = 1.15  // _SUBAGENT_CACHE_AUTO_ENABLE_MARGIN

	ssRecsRecordName = "usage_recommendations.json"         // _RECS_RECORD_NAME
	ssRecsLockName   = "usage_recommendations_refresh.lock" // _RECS_LOCK_NAME
	ssRecsToken      = "TO_USAGE_RECS_REFRESH_TOKEN"        // _RECS_TOKEN_ENV
	ssRecsLockStale  = 300                                  // _RECS_LOCK_STALE
	ssRecsRefreshS   = 86400                                // _RECS_REFRESH_SECONDS
)

// ---- subagent_cache ----------------------------------------------------------------------

// ssEHSubagentCache is `for line in _subagent_cache_session_start_lines():
// print(json.dumps({"systemMessage": line}))`. With the opt-in env unset it
// never returns a line; only the force-on path (ssMisc2ForceOn) prints.
func ssEHSubagentCache(c *ssCtx) {
	ssMiscGuard(func() { ssSCEnable(c) })
}

// ssSCEnvWord is str(os.environ.get(ENV)).strip().lower() ("" and false when unset).
func ssSCEnvWord(c *ssCtx, key string) (string, bool) {
	raw, set := c.env.Getenv(key)
	if !set {
		return "", false
	}
	return pyx.PtQLower(pyx.StripSpace(raw)), true
}

// ssSCEnable is subagent_cache_enable(automatic=True) followed by the
// "1h key already in place" bookkeeping of _subagent_cache_session_start_lines.
func ssSCEnable(c *ssCtx) {
	now := ssMiscNowS()
	if w, set := ssSCEnvWord(c, ssSCEnv); set {
		switch w {
		case "1", "true", "on", "yes":
			ssMisc2ForceOn(c) // the opted-in automatic write + tripwire (ss_misc2_subagent_windows.go)
			return
		case "0", "false", "off", "no":
			marker := ssSCReadMarker(c)
			data, ok := ssSettingsReadForWrite(c)
			if ok && marker != nil && ssSCState(marker) == "set" {
				ssMisc2Undo(c, data, now, "opted-out") // removes the key from settings.json
			}
			return // opted-out
		}
	}
	marker := ssSCReadMarker(c)
	switch mstate := ssSCState(marker); mstate {
	case "user-declined", "auto-reverted", "opted-out", "removed":
		return // sticky
	case "set":
		data, ok := ssSettingsReadForWrite(c)
		if !ok {
			return // unknown-settings
		}
		val, has := pyx.JsonObjGet(data, ssSCKey)
		if s, isStr := val.(string); has && isStr && s == "1h" {
			ssSCJudgeInPlace(c)
			return
		}
		var prev any = "(absent)"
		if has && val != nil {
			prev = val
		}
		marker = quality.JsonObjSet(marker, "state", "user-declined")
		marker = quality.JsonObjSet(marker, "declined_ts", now)
		marker = quality.JsonObjSet(marker, "declined_previous", prev)
		ssSCWriteMarker(c, marker)
		return
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.env.Getenv(k); pyx.StripSpace(v) != "" {
			return // env-override
		}
	}
	if ssSCExternalHolder(c) {
		return // external-setting / unknown-settings
	}
	data, ok := ssSettingsReadForWrite(c)
	if !ok {
		return
	}
	if val, has := pyx.JsonObjGet(data, ssSCKey); has {
		ssSCWriteMarker(c, pyx.JsonObj{{K: "state", V: "user-set"}, {K: "ts", V: now}, {K: "set_by", V: "user"}})
		if s, isStr := val.(string); isStr && s == "1h" {
			ssSCJudgeInPlace(c)
		}
		return
	}
	ssSCAutoGate(c, marker, now)
}

// ssSCState is (marker or {}).get("state") as a str ("" for anything else).
func ssSCState(marker pyx.JsonObj) string {
	v, _ := pyx.JsonObjGet(marker, "state")
	s, _ := v.(string)
	return s
}

// ssSCReadMarker is _subagent_cache_read_marker() (nil: None).
func ssSCReadMarker(c *ssCtx) pyx.JsonObj {
	f := platform.PtQReadJSON(filepath.Join(c.snap, ssSCMarkerName), false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	o, _ := f.V.(pyx.JsonObj)
	return o
}

// ssSCWriteMarker is _subagent_cache_write_marker(record): json.dump to a
// mkstemp sibling, then os.replace. Never raises.
func ssSCWriteMarker(c *ssCtx, rec pyx.JsonObj) {
	ssMiscWriteJSONAtomic(filepath.Join(c.snap, ssSCMarkerName), rec, ".subagent_cache.")
}

// ssMiscWriteJSONAtomic is _subagent_cache_write_json_atomic(path, record, prefix)
// (the mkstemp prefix is Python's; the temp name is platform.WriteFileAtomic's).
func ssMiscWriteJSONAtomic(path string, rec pyx.JsonObj, prefix string) {
	_ = prefix
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, pyx.JsonDumps(rec, true, false), 0o600)
}

// ssSCExternalHolder is `_subagent_cache_external_key_holder() is not None`:
// managed-settings.json, then the project's .claude/settings.json and
// settings.local.json (read utf-8-sig).
func ssSCExternalHolder(c *ssCtx) bool {
	if c.env.Cwd == "" {
		ssMiscAbortNow() // Path.cwd() raised
	}
	base, _ := c.env.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	for _, src := range []string{
		filepath.Join(base, "ClaudeCode", "managed-settings.json"),
		filepath.Join(c.env.Cwd, ".claude", "settings.json"),
		filepath.Join(c.env.Cwd, ".claude", "settings.local.json"),
	} {
		f := platform.PtQReadJSON(src, true)
		switch f.State {
		case platform.JsonFileMissing:
			continue
		case platform.JsonFileOK:
			if o, isObj := f.V.(pyx.JsonObj); isObj {
				if _, has := pyx.JsonObjGet(o, ssSCKey); has {
					return true
				}
			}
			continue
		}
		return true // exists but unreadable: "unknown" never writes
	}
	return false
}

// ssSCJudgeInPlace is the session-start branch for a "1h" key already in
// place (TO's marker "set", or the user's own). It calls
// _subagent_cache_verdict_for(now=None, ...), whose float(None) always
// answers "missing": so it always (lock permitting) spawns the scan.
func ssSCJudgeInPlace(c *ssCtx) {
	marker := ssSCReadMarker(c)
	var since *float64
	if ssSCState(marker) == "set" {
		v, has := pyx.JsonObjGet(marker, "set_ts")
		if !has {
			ssMiscAbortNow() // marker["set_ts"]: KeyError
		}
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
			since = &f
		}
	}
	ssSCSpawnScan(c, ssMiscNowS(), since)
}

// ssSCAutoGate is _subagent_cache_auto_gate(marker, now).
func ssSCAutoGate(c *ssCtx, marker pyx.JsonObj, now float64) {
	state, rec := ssSCVerdictFor(c, now)
	var decision pyx.JsonObj
	if state == "fresh" {
		complete, _ := pyx.JsonObjGet(rec, "complete")
		payoffV, _ := pyx.JsonObjGet(rec, "payoff")
		payoff, isObj := payoffV.(pyx.JsonObj)
		if pyx.PtQTruthy(complete) && isObj {
			decision = ssSCJudge(payoff)
		} else {
			reason, _ := pyx.JsonObjGet(rec, "reason")
			r := "partial"
			if pyx.PtQTruthy(reason) {
				r = pyx.PtQStr(reason)
			}
			decision = pyx.JsonObj{{K: "decision", V: "not-enough-data"},
				{K: "reason", V: "not enough data: the last payoff scan did not finish (" + r + ")"}}
		}
		ts, _ := pyx.JsonObjGet(rec, "ts")
		decision = quality.JsonObjSet(decision, "verdict_ts", ts)
	} else {
		ssSCSpawnScan(c, now, nil)
		decision = pyx.JsonObj{{K: "decision", V: "pending"}, {K: "verdict_ts", V: nil},
			{K: "reason", V: "payoff scan runs in the background; it is judged at a later session start"}}
	}
	ssSCRecordDecision(c, marker, decision, now)
}

// ssSCVerdictFor is _subagent_cache_verdict_for(now, since_ts=None).
func ssSCVerdictFor(c *ssCtx, now float64) (string, pyx.JsonObj) {
	f := platform.PtQReadJSON(filepath.Join(c.snap, ssSCVerdictName), false)
	if f.State != platform.JsonFileOK {
		return "missing", nil
	}
	rec, ok := f.V.(pyx.JsonObj)
	if !ok {
		return "missing", nil
	}
	have, _ := pyx.JsonObjGet(rec, "since_ts")
	ts, _ := pyx.JsonObjGet(rec, "ts")
	tf, st := pyx.FloatAny(ts)
	if st != pyx.FloatOK {
		return "missing", nil
	}
	if have != nil {
		return "missing", nil // a verdict for another window
	}
	age := now - tf
	if age > ssSCVerdictAge || age < -3600 {
		return "stale", rec
	}
	return "fresh", rec
}

// ssSCJudge is _subagent_cache_judge_payoff(payoff).
func ssSCJudge(payoff pyx.JsonObj) pyx.JsonObj {
	get := func(k string) any { v, _ := pyx.JsonObjGet(payoff, k); return v }
	n := ssPyIntOr(get("subagent_requests"), 0)
	days := ssPyIntOr(get("window_days"), 30)
	if n < ssSCMinRequests {
		return pyx.JsonObj{{K: "decision", V: "not-enough-data"}, {K: "reason", V: "not enough data: " + strconv.FormatInt(n, 10) +
			" subagent requests in the last " + strconv.FormatInt(days, 10) + " days, need " + strconv.Itoa(ssSCMinRequests)}}
	}
	saved := ssPyFloatOr(get("savings_usd_est"))
	premium := ssPyFloatOr(get("extra_write_cost_usd_est"))
	if saved > 0 && saved >= ssSCMargin*premium {
		tokens := ssPyIntOr(get("missed_read_tokens"), 0) + ssPyIntOr(get("realized_read_tokens"), 0)
		return pyx.JsonObj{{K: "decision", V: "recommend"}, {K: "tokens", V: tokens}, {K: "days", V: days},
			{K: "reason", V: "pays: saved $" + ssFmt2(saved) + " vs premium $" + ssFmt2(premium)}}
	}
	return pyx.JsonObj{{K: "decision", V: "would-not-pay"},
		{K: "reason", V: "would not pay: saved $" + ssFmt2(saved) + " vs premium $" + ssFmt2(premium)}}
}

// ssSCRecordDecision is _subagent_cache_record_decision(marker, decision, now).
func ssSCRecordDecision(c *ssCtx, marker, decision pyx.JsonObj, now float64) {
	var priorV any
	if marker != nil {
		priorV, _ = pyx.JsonObjGet(marker, "auto_decision")
	}
	prior := pyx.JsonObj{}
	if pyx.PtQTruthy(priorV) {
		o, isObj := priorV.(pyx.JsonObj)
		if !isObj {
			ssMiscAbortNow() // prior.get: AttributeError
		}
		prior = o
	}
	pd, _ := pyx.JsonObjGet(prior, "decision")
	dd, _ := pyx.JsonObjGet(decision, "decision")
	if ssPyEq(pd, dd) {
		pv, _ := pyx.JsonObjGet(prior, "verdict_ts")
		dv, _ := pyx.JsonObjGet(decision, "verdict_ts")
		if ssPyEq(pv, dv) {
			pts, _ := pyx.JsonObjGet(prior, "ts")
			if f, st := pyx.FloatAny(pts); st == pyx.FloatOK && now-f < 86400 {
				return
			}
		}
	}
	rec := append(pyx.JsonObj{}, marker...)
	ad := append(pyx.JsonObj{}, decision...)
	ad = quality.JsonObjSet(ad, "ts", now)
	rec = quality.JsonObjSet(rec, "auto_decision", ad)
	ssSCWriteMarker(c, rec)
}

// ssSCSpawnScan is _subagent_cache_spawn_scan(now, since_ts): take the scan
// lock, then start `tokopt subagent-cache scan [--since X]` detached with the
// lock token in its environment.
func ssSCSpawnScan(c *ssCtx, now float64, since *float64) {
	args := []string{"subagent-cache", "scan"}
	if since != nil {
		args = append(args, "--since", pyx.FloatStr(*since))
	}
	argv := mcSelfJob(c, args...)
	lock := filepath.Join(c.snap, ssSCScanLockName)
	token, ok := ssMiscLockAcquire(lock, ssSCLockStale, now)
	if !ok {
		return
	}
	if !ssMiscSpawn(argv, ssMiscChildEnv(c, ssSCScanToken, token), "") {
		ssMiscLockRelease(lock, token)
		stLogSpawnFailure(c.snap, "subagent-cache payoff scan spawn failed")
	}
}

// ---- recs_fresh --------------------------------------------------------------------------

// ssEHRecsFresh is _recs_ensure_fresh(): spawn the detached refresh when the
// usage-recommendations record is missing or older than a day (a
// provisional one: older than the lock's stale age).
func ssEHRecsFresh(c *ssCtx) {
	ssMiscGuard(func() {
		if v, _ := c.env.Getenv("PYTEST_CURRENT_TEST"); v != "" {
			return
		}
		if rec := ssRecsReadRecord(c); rec != nil {
			limit := float64(ssRecsRefreshS)
			if p, _ := pyx.JsonObjGet(rec, "provisional"); pyx.PtQTruthy(p) {
				limit = ssRecsLockStale
			}
			mts, _ := pyx.JsonObjGet(rec, "measured_ts")
			var m any = int64(0)
			if pyx.PtQTruthy(mts) {
				m = mts
			}
			if f, st := pyx.FloatAny(m); st == pyx.FloatOK && ssMiscNowS()-f < limit {
				return
			}
		}
		argv := mcSelfJob(c, "recommendations", "refresh")
		lock := filepath.Join(c.snap, ssRecsLockName)
		token, ok := ssMiscLockAcquire(lock, ssRecsLockStale, ssMiscNowS())
		if !ok {
			return
		}
		if !ssMiscSpawn(argv, ssMiscChildEnv(c, ssRecsToken, token), "") {
			ssMiscLockRelease(lock, token)
			stLogSpawnFailure(c.snap, "usage recommendations refresh spawn failed")
		}
	})
}

// ssRecsReadRecord is _recs_read_record() (nil: None).
func ssRecsReadRecord(c *ssCtx) pyx.JsonObj {
	f := platform.PtQReadJSON(filepath.Join(c.snap, ssRecsRecordName), false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	rec, ok := f.V.(pyx.JsonObj)
	if !ok {
		return nil
	}
	schema, _ := pyx.JsonObjGet(rec, "schema")
	items, _ := pyx.JsonObjGet(rec, "items")
	if _, isList := items.([]any); !isList || !ssPyEq(schema, int64(1)) {
		return nil
	}
	return rec
}

// ---- Python value helpers ----------------------------------------------------------------

// ssPyIntOr is int(v or def); a ValueError / TypeError / OverflowError
// escapes the helper (dbcore.SsMiscAbort).
func ssPyIntOr(v any, def int64) int64 {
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
			ssMiscAbortNow()
		}
		return n
	}
	ssMiscAbortNow() // TypeError
	return 0
}

func ssPyIntOfFloat(f float64) int64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		ssMiscAbortNow() // ValueError / OverflowError
	}
	return pyx.TruncInt(f)
}

// ssPyFloatOr is float(v or 0.0); errors escape (dbcore.SsMiscAbort).
func ssPyFloatOr(v any) float64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		ssMiscAbortNow()
	}
	return f
}

// ssFmt2 is f"{x:.2f}".
func ssFmt2(x float64) string {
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

// ssPyEq is a == b for decoded JSON scalars (numbers compare by value,
// bool counts as 0/1). Containers are not compared here.
func ssPyEq(a, b any) bool {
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
