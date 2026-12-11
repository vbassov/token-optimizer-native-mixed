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
// settings.SsSettingsReadForWrite (it records the snapshot the writes merge against).

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssRecsLockName  = "usage_recommendations_refresh.lock" // _RECS_LOCK_NAME
	ssRecsToken     = "TO_USAGE_RECS_REFRESH_TOKEN"        // _RECS_TOKEN_ENV
	ssRecsLockStale = 300                                  // _RECS_LOCK_STALE
	ssRecsRefreshS  = 86400                                // _RECS_REFRESH_SECONDS
)

// ---- subagent_cache ----------------------------------------------------------------------

// ssEHSubagentCache is `for line in _subagent_cache_session_start_lines():
// print(json.dumps({"systemMessage": line}))`. With the opt-in env unset it
// never returns a line; only the force-on path (ssMisc2ForceOn) prints.
func ssEHSubagentCache(c *settings.SsCtx) {
	ssMiscGuard(func() { ssSCEnable(c) })
}

// ssSCEnable is subagent_cache_enable(automatic=True) followed by the
// "1h key already in place" bookkeeping of _subagent_cache_session_start_lines.
func ssSCEnable(c *settings.SsCtx) {
	now := ssMiscNowS()
	if w, set := ledger.SsSCEnvWord(c, ledger.SsSCEnv); set {
		switch w {
		case "1", "true", "on", "yes":
			ssMisc2ForceOn(c) // the opted-in automatic write + tripwire (ss_misc2_subagent_windows.go)
			return
		case "0", "false", "off", "no":
			marker := ledger.SsSCReadMarker(c)
			data, ok := settings.SsSettingsReadForWrite(c)
			if ok && marker != nil && ledger.SsSCState(marker) == "set" {
				ssMisc2Undo(c, data, now, "opted-out") // removes the key from settings.json
			}
			return // opted-out
		}
	}
	marker := ledger.SsSCReadMarker(c)
	switch mstate := ledger.SsSCState(marker); mstate {
	case "user-declined", "auto-reverted", "opted-out", "removed":
		return // sticky
	case "set":
		data, ok := settings.SsSettingsReadForWrite(c)
		if !ok {
			return // unknown-settings
		}
		val, has := pyx.JsonObjGet(data, ledger.SsSCKey)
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
		ledger.SsSCWriteMarker(c, marker)
		return
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.Env.Getenv(k); pyx.StripSpace(v) != "" {
			return // env-override
		}
	}
	if ssSCExternalHolder(c) {
		return // external-setting / unknown-settings
	}
	data, ok := settings.SsSettingsReadForWrite(c)
	if !ok {
		return
	}
	if val, has := pyx.JsonObjGet(data, ledger.SsSCKey); has {
		ledger.SsSCWriteMarker(c, pyx.JsonObj{{K: "state", V: "user-set"}, {K: "ts", V: now}, {K: "set_by", V: "user"}})
		if s, isStr := val.(string); isStr && s == "1h" {
			ssSCJudgeInPlace(c)
		}
		return
	}
	ssSCAutoGate(c, marker, now)
}

// ssSCExternalHolder is `_subagent_cache_external_key_holder() is not None`:
// managed-settings.json, then the project's .claude/settings.json and
// settings.local.json (read utf-8-sig).
func ssSCExternalHolder(c *settings.SsCtx) bool {
	if c.Env.Cwd == "" {
		ledger.SsMiscAbortNow() // Path.cwd() raised
	}
	base, _ := c.Env.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	for _, src := range []string{
		filepath.Join(base, "ClaudeCode", "managed-settings.json"),
		filepath.Join(c.Env.Cwd, ".claude", "settings.json"),
		filepath.Join(c.Env.Cwd, ".claude", "settings.local.json"),
	} {
		f := platform.PtQReadJSON(src, true)
		switch f.State {
		case platform.JsonFileMissing:
			continue
		case platform.JsonFileOK:
			if o, isObj := f.V.(pyx.JsonObj); isObj {
				if _, has := pyx.JsonObjGet(o, ledger.SsSCKey); has {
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
func ssSCJudgeInPlace(c *settings.SsCtx) {
	marker := ledger.SsSCReadMarker(c)
	var since *float64
	if ledger.SsSCState(marker) == "set" {
		v, has := pyx.JsonObjGet(marker, "set_ts")
		if !has {
			ledger.SsMiscAbortNow() // marker["set_ts"]: KeyError
		}
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
			since = &f
		}
	}
	ssSCSpawnScan(c, ssMiscNowS(), since)
}

// ssSCAutoGate is _subagent_cache_auto_gate(marker, now).
func ssSCAutoGate(c *settings.SsCtx, marker pyx.JsonObj, now float64) {
	state, rec := ssSCVerdictFor(c, now)
	var decision pyx.JsonObj
	if state == "fresh" {
		complete, _ := pyx.JsonObjGet(rec, "complete")
		payoffV, _ := pyx.JsonObjGet(rec, "payoff")
		payoff, isObj := payoffV.(pyx.JsonObj)
		if pyx.PtQTruthy(complete) && isObj {
			decision = ledger.SsSCJudge(payoff)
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
func ssSCVerdictFor(c *settings.SsCtx, now float64) (string, pyx.JsonObj) {
	f := platform.PtQReadJSON(filepath.Join(c.Snap, ledger.SsSCVerdictName), false)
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
	if age > ledger.SsSCVerdictAge || age < -3600 {
		return "stale", rec
	}
	return "fresh", rec
}

// ssSCRecordDecision is _subagent_cache_record_decision(marker, decision, now).
func ssSCRecordDecision(c *settings.SsCtx, marker, decision pyx.JsonObj, now float64) {
	var priorV any
	if marker != nil {
		priorV, _ = pyx.JsonObjGet(marker, "auto_decision")
	}
	prior := pyx.JsonObj{}
	if pyx.PtQTruthy(priorV) {
		o, isObj := priorV.(pyx.JsonObj)
		if !isObj {
			ledger.SsMiscAbortNow() // prior.get: AttributeError
		}
		prior = o
	}
	pd, _ := pyx.JsonObjGet(prior, "decision")
	dd, _ := pyx.JsonObjGet(decision, "decision")
	if ledger.SsPyEq(pd, dd) {
		pv, _ := pyx.JsonObjGet(prior, "verdict_ts")
		dv, _ := pyx.JsonObjGet(decision, "verdict_ts")
		if ledger.SsPyEq(pv, dv) {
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
	ledger.SsSCWriteMarker(c, rec)
}

// ssSCSpawnScan is _subagent_cache_spawn_scan(now, since_ts): take the scan
// lock, then start `tokopt subagent-cache scan [--since X]` detached with the
// lock token in its environment.
func ssSCSpawnScan(c *settings.SsCtx, now float64, since *float64) {
	args := []string{"subagent-cache", "scan"}
	if since != nil {
		args = append(args, "--since", pyx.FloatStr(*since))
	}
	argv := mcSelfJob(c, args...)
	lock := filepath.Join(c.Snap, ledger.SsSCScanLockName)
	token, ok := ledger.SsMiscLockAcquire(lock, ledger.SsSCLockStale, now)
	if !ok {
		return
	}
	if !ssMiscSpawn(argv, ssMiscChildEnv(c, ledger.SsSCScanToken, token), "") {
		ledger.SsMiscLockRelease(lock, token)
		stLogSpawnFailure(c.Snap, "subagent-cache payoff scan spawn failed")
	}
}

// ---- recs_fresh --------------------------------------------------------------------------

// ssEHRecsFresh is _recs_ensure_fresh(): spawn the detached refresh when the
// usage-recommendations record is missing or older than a day (a
// provisional one: older than the lock's stale age).
func ssEHRecsFresh(c *settings.SsCtx) {
	ssMiscGuard(func() {
		if v, _ := c.Env.Getenv("PYTEST_CURRENT_TEST"); v != "" {
			return
		}
		if rec := ledger.SsRecsReadRecord(c); rec != nil {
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
		lock := filepath.Join(c.Snap, ssRecsLockName)
		token, ok := ledger.SsMiscLockAcquire(lock, ssRecsLockStale, ssMiscNowS())
		if !ok {
			return
		}
		if !ssMiscSpawn(argv, ssMiscChildEnv(c, ssRecsToken, token), "") {
			ledger.SsMiscLockRelease(lock, token)
			stLogSpawnFailure(c.Snap, "usage recommendations refresh spawn failed")
		}
	})
}

// ---- Python value helpers ----------------------------------------------------------------
