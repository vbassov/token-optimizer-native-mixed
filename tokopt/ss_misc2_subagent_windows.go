//go:build windows

package main

// ss_misc2_subagent_windows.go: the settings-writing paths of the
// subagent_cache ensure-health block (skills/token-optimizer/scripts/_measure/
// cache_policy.py), called from ss_eh_misc_subagent_windows.go:
//
//	TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1   ssMisc2ForceOn: subagent_cache_enable(
//	                                      automatic=True) down its force-on branch
//	                                      (_subagent_cache_claude_code_version, the
//	                                      settings write, the "set" marker, the
//	                                      notice), then evaluate_subagent_cache_tripwire
//	                                      as _subagent_cache_session_start_lines runs it.
//	TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=0   ssMisc2Undo(.., "opted-out"): _subagent_cache_undo.
//
// Every value Python could raise on before a write is judged before the
// write; a raise inside the block stops it silently (ssMiscAbortNow), as the
// block's `except Exception: pass` does.

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ssMisc2CCFloor is _SUBAGENT_CACHE_CC_FLOOR.
var ssMisc2CCFloor = [3]int64{2, 1, 243}

const (
	ssMisc2TripMinDays = 14    // _SUBAGENT_CACHE_TRIPWIRE_MIN_DAYS
	ssMisc2TripRejudge = 86400 // _SUBAGENT_CACHE_TRIPWIRE_REJUDGE_SECONDS
)

// ssMisc2ClaudeVersion is _subagent_cache_claude_code_version(): the
// (major, minor, patch) of `claude --version`, ok=false for None. Tests
// replace it.
var ssMisc2ClaudeVersion = ssMisc2ProbeClaudeVersion

var ssMisc2SemverRe = lazyRe(`[0-9]+\.[0-9]+\.[0-9]+`)

func ssMisc2ProbeClaudeVersion(c *ssCtx) ([3]int64, bool) {
	raw := ""
	if exe, found := ssMisc2CreateProcessPath(c, ssMisc2ResolveRuntimeBin(c, "claude")); found {
		r, err := ssMisc2Exec([]string{exe, "--version"}, ssMiscBaseEnv(c), 3*time.Second)
		if err == nil && r.rc == 0 {
			out, ok := ssMisc2Text(c, r.stdout)
			if !ok {
				ssMiscAbortNow() // result.stdout is None: .strip() raises AttributeError
			}
			raw = stripSpace(out)
		}
	}
	if !ptASCII(raw) {
		ptQFail("claude --version output with non-ASCII text") // \d and int() take Unicode digits
	}
	m := ssMisc2SemverRe().FindString(raw)
	if m == "" {
		return [3]int64{}, false
	}
	var v [3]int64
	for i, part := range strings.SplitN(m, ".", 3) {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			ptQFail("claude version part outside int64")
		}
		v[i] = n
	}
	return v, true
}

// ssMisc2Less is tuple a < b.
func ssMisc2Less(a, b [3]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// ssMisc2Undo is _subagent_cache_undo(data, now, why): remove the key (only
// while it is still "1h") and record why; true when it changed settings.json.
func ssMisc2Undo(c *ssCtx, data jsonObj, now float64, why string) bool {
	val, has := jsonObjGet(data, ssSCKey)
	if !has {
		return false // key already absent
	}
	if s, isStr := val.(string); !isStr || s != "1h" {
		return false // user-changed
	}
	if !ssMisc2WriteSettingsRemoving(c, ssObjDel(data, ssSCKey), ssSCKey) {
		return false // write-refused
	}
	ssSCWriteMarker(c, jsonObj{{"state", why}, {"ts", now}, {"set_by", "token-optimizer"}})
	return true
}

// ssMisc2Notice prints one _subagent_cache_session_start_lines() line.
func ssMisc2Notice(c *ssCtx, line string) {
	c.Print(jsonDumps(jsonObj{{"systemMessage", line}}, true, false))
}

// ssMisc2ForceOn is _subagent_cache_session_start_lines() with the force-on
// env set: subagent_cache_enable(automatic=True), then (no notice) the
// tripwire. The bookkeeping of a "1h" key already in place is the advise-only
// path's; force-on skips it.
func ssMisc2ForceOn(c *ssCtx) {
	now := ssMiscNowS()
	if ssMisc2ForceOnEnable(c, now) {
		return
	}
	ssMisc2Tripwire(c, now)
}

// ssMisc2ForceOnEnable is subagent_cache_enable(now, automatic=True) with
// _subagent_cache_force_on() true; true when it printed the notice.
func ssMisc2ForceOnEnable(c *ssCtx, now float64) bool {
	marker := ssSCReadMarker(c)
	switch ssSCState(marker) {
	case "user-declined", "auto-reverted", "opted-out", "removed":
		return false // sticky
	case "set":
		data, ok := ssSettingsReadForWrite(c)
		if !ok {
			return false // unknown-settings
		}
		val, has := jsonObjGet(data, ssSCKey)
		if s, isStr := val.(string); has && isStr && s == "1h" {
			return false // set
		}
		var prev any = "(absent)"
		if has && val != nil {
			prev = val
		}
		marker = jsonObjSet(marker, "state", "user-declined")
		marker = jsonObjSet(marker, "declined_ts", now)
		marker = jsonObjSet(marker, "declined_previous", prev)
		ssSCWriteMarker(c, marker)
		return false
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.env.env(k); stripSpace(v) != "" {
			return false // env-override
		}
	}
	if ssSCExternalHolder(c) {
		return false // external-setting / unknown-settings
	}
	data, ok := ssSettingsReadForWrite(c)
	if !ok {
		return false // unknown-settings
	}
	missing := !ptQExists(ssSettingsPath(c))
	if ssObjHas(data, ssSCKey) {
		ssSCWriteMarker(c, jsonObj{{"state", "user-set"}, {"ts", now}, {"set_by", "user"}})
		return false
	}
	ver, known := ssMisc2ClaudeVersion(c)
	if !known || ssMisc2Less(ver, ssMisc2CCFloor) {
		return false // version-unsupported
	}
	what := "Token Optimizer set the subagent cache to 1 hour (was 5 minutes)."
	if missing {
		what += " Created settings.json -- it did not exist."
	}
	notice := what + " Undo: " + ssDmnMeasureCLI(c) + " subagent-cache disable"
	if !ssWriteSettingsAtomic(c, jsonObjSet(ssObjCopy(data), ssSCKey, "1h")) {
		return false // write-refused
	}
	ssSCWriteMarker(c, jsonObj{
		{"state", "set"},
		{"set_ts", now},
		{"previous", jsonObj{{"present", false}}},
		{"set_by", "token-optimizer"},
		{"auto_decision", jsonObj{{"decision", "forced-on"},
			{"reason", ssSCEnv + "=1 (always on)"}, {"ts", now}}},
	})
	ssMisc2Notice(c, notice)
	return true
}

// ssMisc2VerdictFor is _subagent_cache_verdict_for(now, since_ts) for a float window.
func ssMisc2VerdictFor(c *ssCtx, now, since float64) (string, jsonObj) {
	f := ptQReadJSON(filepath.Join(c.snap, ssSCVerdictName), false)
	if f.state != jsonFileOK {
		return "missing", nil
	}
	rec, ok := f.v.(jsonObj)
	if !ok {
		return "missing", nil
	}
	have, _ := jsonObjGet(rec, "since_ts")
	same := false
	if have != nil {
		h, st := pyFloatAny(have)
		if st != pyFloatOK {
			return "missing", nil
		}
		d := h - since
		same = d < 1e-6 && d > -1e-6
	}
	ts, _ := jsonObjGet(rec, "ts")
	tf, st := pyFloatAny(ts)
	if st != pyFloatOK {
		return "missing", nil
	}
	if !same {
		return "missing", nil
	}
	age := now - tf
	if age > ssSCVerdictAge || age < -3600 {
		return "stale", rec
	}
	return "fresh", rec
}

// ssMisc2Tripwire is evaluate_subagent_cache_tripwire(now) as the session
// start runs it (payoff=None): judge the cached post-enable verdict, undo a
// TO-set key whose net is negative.
func ssMisc2Tripwire(c *ssCtx, now float64) {
	marker := ssSCReadMarker(c)
	if len(marker) == 0 || ssSCState(marker) != "set" {
		return
	}
	setV, _ := jsonObjGet(marker, "set_ts")
	setTS, st := pyFloatAny(setV)
	if st != pyFloatOK {
		return
	}
	elapsedDays := (now - setTS) / 86400.0
	if elapsedDays < ssMisc2TripMinDays {
		return
	}
	if j, _ := jsonObjGet(marker, "judged_ts"); j != nil {
		if jf, st := pyFloatAny(j); st == pyFloatOK && now-jf < ssMisc2TripRejudge {
			return
		}
	}
	record := func() {
		ssSCWriteMarker(c, jsonObjSet(marker, "judged_ts", now))
	}
	vstate, rec := ssMisc2VerdictFor(c, now, setTS)
	if vstate != "fresh" {
		since := setTS
		ssSCSpawnScan(c, now, &since)
		return
	}
	complete, _ := jsonObjGet(rec, "complete")
	payoffV, _ := jsonObjGet(rec, "payoff")
	payoff, isObj := payoffV.(jsonObj)
	if !ptQTruthy(complete) || !isObj {
		record()
		return
	}
	var sample any = int64(0)
	if v, _ := jsonObjGet(payoff, "subagent_requests"); ptQTruthy(v) {
		sample = v
	}
	sn, isNum := ptQNumOf(sample)
	if !isNum {
		ssMiscAbortNow() // str / list / dict < int: TypeError
	}
	if sn.float() < ssSCMinRequests {
		record()
		return
	}
	netV, _ := jsonObjGet(payoff, "net_usd_est")
	net, isNum := ptQNumOf(netV)
	if !isNum || !(net.float() < 0 || net.float() != net.float()) {
		record() // judged and kept (NaN >= 0 is False: it goes on to the revert)
		return
	}
	nf := net.float()
	if nf < 0 {
		nf = -nf
	}
	notice := "Token Optimizer removed the subagent 1-hour cache setting: the " +
		"estimated net over the last " + strconv.FormatInt(pyTruncInt(elapsedDays), 10) + " days was " +
		"-$" + ssFmt2(nf) + " (the 1-hour write premium outweighed the " +
		"5-minute rewrites it avoided). Set again: " + ssDmnMeasureCLI(c) + " subagent-cache enable"
	data, ok := ssSettingsReadForWrite(c)
	if !ok {
		return
	}
	if ssMisc2Undo(c, data, now, "auto-reverted") {
		ssMisc2Notice(c, notice)
	}
}
