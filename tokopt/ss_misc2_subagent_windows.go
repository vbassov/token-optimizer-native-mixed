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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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

var ssMisc2SemverRe = pyx.LazyRe(`[0-9]+\.[0-9]+\.[0-9]+`)

func ssMisc2ProbeClaudeVersion(c *ssCtx) ([3]int64, bool) {
	raw := ""
	if exe, found := ssMisc2CreateProcessPath(c, ssMisc2ResolveRuntimeBin(c, "claude")); found {
		r, err := ssMisc2Exec([]string{exe, "--version"}, ssMiscBaseEnv(c), 3*time.Second)
		if err == nil && r.rc == 0 {
			out, ok := ssMisc2Text(c, r.stdout)
			if !ok {
				ssMiscAbortNow() // result.stdout is None: .strip() raises AttributeError
			}
			raw = pyx.StripSpace(out)
		}
	}
	if !pyx.PtASCII(raw) {
		pyx.PtQFail("claude --version output with non-ASCII text") // \d and int() take Unicode digits
	}
	m := ssMisc2SemverRe().FindString(raw)
	if m == "" {
		return [3]int64{}, false
	}
	var v [3]int64
	for i, part := range strings.SplitN(m, ".", 3) {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			pyx.PtQFail("claude version part outside int64")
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
func ssMisc2Undo(c *ssCtx, data pyx.JsonObj, now float64, why string) bool {
	val, has := pyx.JsonObjGet(data, ssSCKey)
	if !has {
		return false // key already absent
	}
	if s, isStr := val.(string); !isStr || s != "1h" {
		return false // user-changed
	}
	if !ssMisc2WriteSettingsRemoving(c, ssObjDel(data, ssSCKey), ssSCKey) {
		return false // write-refused
	}
	ssSCWriteMarker(c, pyx.JsonObj{{K: "state", V: why}, {K: "ts", V: now}, {K: "set_by", V: "token-optimizer"}})
	return true
}

// ssMisc2Notice prints one _subagent_cache_session_start_lines() line.
func ssMisc2Notice(c *ssCtx, line string) {
	c.Print(pyx.JsonDumps(pyx.JsonObj{{K: "systemMessage", V: line}}, true, false))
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
		val, has := pyx.JsonObjGet(data, ssSCKey)
		if s, isStr := val.(string); has && isStr && s == "1h" {
			return false // set
		}
		var prev any = "(absent)"
		if has && val != nil {
			prev = val
		}
		marker = quality.JsonObjSet(marker, "state", "user-declined")
		marker = quality.JsonObjSet(marker, "declined_ts", now)
		marker = quality.JsonObjSet(marker, "declined_previous", prev)
		ssSCWriteMarker(c, marker)
		return false
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.env.Getenv(k); pyx.StripSpace(v) != "" {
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
	missing := !quality.PtQExists(ssSettingsPath(c))
	if ssObjHas(data, ssSCKey) {
		ssSCWriteMarker(c, pyx.JsonObj{{K: "state", V: "user-set"}, {K: "ts", V: now}, {K: "set_by", V: "user"}})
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
	if !ssWriteSettingsAtomic(c, quality.JsonObjSet(ssObjCopy(data), ssSCKey, "1h")) {
		return false // write-refused
	}
	ssSCWriteMarker(c, pyx.JsonObj{
		{K: "state", V: "set"},
		{K: "set_ts", V: now},
		{K: "previous", V: pyx.JsonObj{{K: "present", V: false}}},
		{K: "set_by", V: "token-optimizer"},
		{K: "auto_decision", V: pyx.JsonObj{{K: "decision", V: "forced-on"},
			{K: "reason", V: ssSCEnv + "=1 (always on)"}, {K: "ts", V: now}}},
	})
	ssMisc2Notice(c, notice)
	return true
}

// ssMisc2VerdictFor is _subagent_cache_verdict_for(now, since_ts) for a float window.
func ssMisc2VerdictFor(c *ssCtx, now, since float64) (string, pyx.JsonObj) {
	f := platform.PtQReadJSON(filepath.Join(c.snap, ssSCVerdictName), false)
	if f.State != platform.JsonFileOK {
		return "missing", nil
	}
	rec, ok := f.V.(pyx.JsonObj)
	if !ok {
		return "missing", nil
	}
	have, _ := pyx.JsonObjGet(rec, "since_ts")
	same := false
	if have != nil {
		h, st := pyx.FloatAny(have)
		if st != pyx.FloatOK {
			return "missing", nil
		}
		d := h - since
		same = d < 1e-6 && d > -1e-6
	}
	ts, _ := pyx.JsonObjGet(rec, "ts")
	tf, st := pyx.FloatAny(ts)
	if st != pyx.FloatOK {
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
	setV, _ := pyx.JsonObjGet(marker, "set_ts")
	setTS, st := pyx.FloatAny(setV)
	if st != pyx.FloatOK {
		return
	}
	elapsedDays := (now - setTS) / 86400.0
	if elapsedDays < ssMisc2TripMinDays {
		return
	}
	if j, _ := pyx.JsonObjGet(marker, "judged_ts"); j != nil {
		if jf, st := pyx.FloatAny(j); st == pyx.FloatOK && now-jf < ssMisc2TripRejudge {
			return
		}
	}
	record := func() {
		ssSCWriteMarker(c, quality.JsonObjSet(marker, "judged_ts", now))
	}
	vstate, rec := ssMisc2VerdictFor(c, now, setTS)
	if vstate != "fresh" {
		since := setTS
		ssSCSpawnScan(c, now, &since)
		return
	}
	complete, _ := pyx.JsonObjGet(rec, "complete")
	payoffV, _ := pyx.JsonObjGet(rec, "payoff")
	payoff, isObj := payoffV.(pyx.JsonObj)
	if !pyx.PtQTruthy(complete) || !isObj {
		record()
		return
	}
	var sample any = int64(0)
	if v, _ := pyx.JsonObjGet(payoff, "subagent_requests"); pyx.PtQTruthy(v) {
		sample = v
	}
	sn, isNum := pyx.PtQNumOf(sample)
	if !isNum {
		ssMiscAbortNow() // str / list / dict < int: TypeError
	}
	if sn.Float() < ssSCMinRequests {
		record()
		return
	}
	netV, _ := pyx.JsonObjGet(payoff, "net_usd_est")
	net, isNum := pyx.PtQNumOf(netV)
	if !isNum || !(net.Float() < 0 || net.Float() != net.Float()) {
		record() // judged and kept (NaN >= 0 is False: it goes on to the revert)
		return
	}
	nf := net.Float()
	if nf < 0 {
		nf = -nf
	}
	notice := "Token Optimizer removed the subagent 1-hour cache setting: the " +
		"estimated net over the last " + strconv.FormatInt(pyx.TruncInt(elapsedDays), 10) + " days was " +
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
