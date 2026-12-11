//go:build windows

package main

// mc_sc_core_windows.go: `tokopt subagent-cache status|enable|disable|scan
// [--since X] [--json]`, the port of `measure.py subagent-cache`
// (skills/token-optimizer/scripts/_measure/cache_policy.py):
//
//	_subagent_cache_cli                 mcScCLI
//	subagent_cache_enable(automatic=False) mcScEnable
//	subagent_cache_disable              mcScDisable
//	_subagent_cache_undo                mcScUndo
//	subagent_cache_status               mcScStatus
//	_subagent_cache_status_decision     mcScStatusDecision
//	_subagent_cache_recommendation      mcScRecommendation
//	_subagent_cache_payoff_lines        mcScPayoffLines
//	_subagent_cache_verdict_for         mcScVerdictFor
//	_subagent_cache_external_key_holder mcScHolder
//
// The SessionStart side (the automatic path, the opt-in writer, the scan
// spawn) is ss_eh_misc_subagent_windows.go / ss_misc2_subagent_windows.go;
// their helpers are reused here. Exit 75 (dmExitHandoff) with nothing
// printed or written where the port cannot be sure to match Python: a
// Cowork / remote host, a value a ptQFail names, a settings write refused
// with an OSError (Python words the exception differently).

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// mcScEnv is what the subagent-cache and recommendations commands share.
type mcScEnv struct {
	c  *ssCtx
	e  *colEnv
	dk *dkModCtx

	// verdict, when set, is the verdict file as the pending scan will leave
	// it (the recommendations refresh judges before it writes).
	verdict     jsonObj
	haveVerdict bool
}

// mcScExc is a Python exception (its class name) escaping subagent_cache_status.
type mcScExc struct{ class string }

func (e mcScExc) Error() string { return e.class }

// mcScStatusFailed is the status command's traceback line for exc.
func mcScStatusFailed(exc mcScExc) string {
	return "subagent-cache status failed (" + exc.class + " on a malformed marker or verdict value)"
}

func (x *mcScEnv) line(s string) { x.c.out.WriteString(s + "\n") }

// mcScWith runs fn with the command context; every panic is a hand-off.
// Output is buffered and written only when fn returns.
func mcScWith(args []string, fn func(x *mcScEnv, rest []string) int) (code int) {
	if !ptLocalHost() {
		return avNoPort(avWhyRemoteHost) // _subagent_cache_claude_only() is False
	}
	root, rest := dmCLIFlags(args)
	c, ok := dmCLIContext(root)
	if !ok {
		return avNoPort("a Claude home, snapshot directory or plugin root that does not resolve")
	}
	e, ok := newColEnvLive(time.Now())
	if !ok {
		return avNoPort("a home directory that does not resolve")
	}
	e.Warn = func(s string) { c.Warn(s) }
	e.Out = nil
	x := &mcScEnv{c: c, e: e, dk: &dkModCtx{e: e, snap: e.SnapDir}}
	defer func() {
		if r := recover(); r != nil {
			switch v := r.(type) {
			case mcBroken:
				_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String()+"[Token Optimizer] error: "+v.why+"\n")
				code = 1
			default:
				code = avNoPort(mcPanicWhy(r))
			}
		}
	}()
	code = fn(x, rest)
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	return code
}

// mcScNow is time.time().
func mcScNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func mcScIs1h(v any) bool {
	s, ok := v.(string)
	return ok && s == "1h"
}

// mcScNone is a dict or None (a nil jsonObj would dump as {}).
func mcScNone(o jsonObj) any {
	if o == nil {
		return nil
	}
	return o
}

// mcScOptOut / mcScForceOn are _subagent_cache_optout() / _force_on().
func mcScOptOut(c *ssCtx) bool {
	w, set := ssSCEnvWord(c, ssSCEnv)
	return set && (w == "0" || w == "false" || w == "off" || w == "no")
}

func mcScForceOn(c *ssCtx) bool {
	w, set := ssSCEnvWord(c, ssSCEnv)
	return set && (w == "1" || w == "true" || w == "on" || w == "yes")
}

// mcScCmd is _subagent_cache_cmd(action).
func mcScCmd(c *ssCtx, action string) string {
	s := ssDmnMeasureCLI(c) + " subagent-cache"
	if action != "" {
		s += " " + action
	}
	return s
}

// mcScResult is {"state", "changed", "reason", "notice": None}.
func mcScResult(state string, changed bool, reason any) jsonObj {
	return jsonObj{{"state", state}, {"changed", changed}, {"reason", reason}, {"notice", nil}}
}

// mcScRefusal is _settings_write_refusal_reason(). An OSError refusal names
// the Go error where Python names "<class>: <message>".
func mcScRefusal(c *ssCtx) string {
	if r := c.settings.lastRefusal; r != "" {
		return r
	}
	return "settings.json locked or guard refused the write"
}

// ---- verdict ---------------------------------------------------------------------

// mcScReadVerdict is _subagent_cache_read_verdict() (nil: None).
func mcScReadVerdict(x *mcScEnv) jsonObj {
	if x.haveVerdict {
		return x.verdict
	}
	f := ptQReadJSON(filepath.Join(x.e.SnapDir, ssSCVerdictName), false)
	if f.state != jsonFileOK {
		return nil
	}
	o, _ := f.v.(jsonObj)
	return o
}

// mcScVerdictFor is _subagent_cache_verdict_for(now, since_ts) (since nil: None).
func mcScVerdictFor(x *mcScEnv, now float64, since *float64) (string, jsonObj) {
	rec := mcScReadVerdict(x)
	if rec == nil {
		return "missing", nil
	}
	have, _ := jsonObjGet(rec, "since_ts")
	same := false
	switch {
	case have == nil && since == nil:
		same = true
	case have != nil && since != nil:
		h, st := pyFloatAny(have)
		if st != pyFloatOK {
			return "missing", nil
		}
		same = math.Abs(h-*since) < 1e-6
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

// ---- enable / disable -----------------------------------------------------------

// mcScHolder is _subagent_cache_external_key_holder(): the path of the first
// higher-priority settings file that sets the key (or cannot be read).
func mcScHolder(x *mcScEnv) (path string, unreadable, found bool) {
	c := x.c
	if c.env.cwd == "" {
		mcFail("the current directory does not resolve") // escapes subagent_cache_enable: a traceback
	}
	base, _ := c.env.env("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	for _, src := range []string{
		filepath.Join(base, "ClaudeCode", "managed-settings.json"),
		filepath.Join(c.env.cwd, ".claude", "settings.json"),
		filepath.Join(c.env.cwd, ".claude", "settings.local.json"),
	} {
		f := ptQReadJSON(src, true)
		switch f.state {
		case jsonFileMissing:
			continue
		case jsonFileOK:
			if o, isObj := f.v.(jsonObj); isObj && ssObjHas(o, ssSCKey) {
				return src, false, true
			}
			continue
		}
		return src, true, true
	}
	return "", false, false
}

// mcScUndo is _subagent_cache_undo(data, now, why, user_initiated).
func mcScUndo(x *mcScEnv, data jsonObj, now float64, why string, user bool) jsonObj {
	v, has := jsonObjGet(data, ssSCKey)
	if !has {
		return mcScResult(why, false, "key already absent")
	}
	if !mcScIs1h(v) {
		return mcScResult("user-changed", false, `value is no longer "1h"; leaving it alone`)
	}
	if !ssMisc2WriteRemovingAs(x.c, ssObjDel(data, ssSCKey), ssSCKey, user) {
		return mcScResult("write-refused", false, mcScRefusal(x.c))
	}
	ssSCWriteMarker(x.c, jsonObj{{"state", why}, {"ts", now}, {"set_by", "token-optimizer"}})
	return mcScResult(why, true, nil)
}

// mcScEnable is subagent_cache_enable(now, automatic=False): the explicit
// command, which may clear any marker state and create settings.json.
func mcScEnable(x *mcScEnv, now float64) jsonObj {
	c := x.c
	if mcScOptOut(c) {
		marker := ssSCReadMarker(c)
		data, ok := ssSettingsReadForWrite(c)
		if ok && len(marker) > 0 && ssSCState(marker) == "set" {
			return jsonObjSet(mcScUndo(x, data, now, "opted-out", false), "state", "opted-out")
		}
		return mcScResult("opted-out", false, ssSCEnv+" is set")
	}
	marker := ssSCReadMarker(c)
	if ssSCState(marker) == "set" {
		data, ok := mcSettingsForWrite(c)
		if !ok {
			return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
		}
		if v, _ := jsonObjGet(data, ssSCKey); mcScIs1h(v) {
			return append(mcScResult("set", false, nil), jsonKV{"current", "1h"})
		}
		// an explicit enable falls through to the normal set path
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.env.env(k); stripSpace(v) != "" {
			return mcScResult("env-override", false, k+" is set")
		}
	}
	if path, unreadable, found := mcScHolder(x); found {
		if unreadable {
			return mcScResult("unknown-settings", false, "external settings file unreadable: "+path)
		}
		return mcScResult("external-setting", false, path+" already sets the key")
	}
	data, ok := mcSettingsForWrite(c)
	if !ok {
		return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
	}
	missing := !ptQExists(ssSettingsPath(c))
	if v, has := jsonObjGet(data, ssSCKey); has {
		ssSCWriteMarker(c, jsonObj{{"state", "user-set"}, {"ts", now}, {"set_by", "user"}})
		return append(mcScResult("user-set", false, "the user already set the key"), jsonKV{"current", v})
	}
	ver, known := ssMisc2ClaudeVersion(c)
	if !known {
		return mcScResult("version-unsupported", false, "Claude Code version unknown")
	}
	if ssMisc2Less(ver, ssMisc2CCFloor) {
		return mcScResult("version-unsupported", false, "Claude Code "+mcScSemver(ver)+" < "+mcScSemver(ssMisc2CCFloor))
	}
	if !ssWriteSettingsUser(c, jsonObjSet(ssObjCopy(data), ssSCKey, "1h")) {
		return mcScResult("write-refused", false, mcScRefusal(c))
	}
	ssSCWriteMarker(c, jsonObj{
		{"state", "set"},
		{"set_ts", now},
		{"previous", jsonObj{{"present", false}}},
		{"set_by", "token-optimizer"},
		{"auto_decision", jsonObj{{"decision", "manual"},
			{"reason", "enabled by the subagent-cache enable command"}, {"ts", now}}},
	})
	what := "Token Optimizer set the subagent cache to 1 hour (was 5 minutes)."
	if missing {
		what += " Created settings.json -- it did not exist."
	}
	return jsonObj{{"state", "set"}, {"changed", true}, {"reason", nil},
		{"notice", what + " Undo: " + mcScCmd(c, "disable")}, {"created_settings", missing}}
}

func mcScSemver(v [3]int64) string {
	return itoa64(v[0]) + "." + itoa64(v[1]) + "." + itoa64(v[2])
}

// mcScDisable is subagent_cache_disable(now).
func mcScDisable(x *mcScEnv, now float64) jsonObj {
	marker := ssSCReadMarker(x.c)
	if len(marker) == 0 || ssSCState(marker) != "set" {
		return mcScResult("nothing-to-undo", false, "no marker says Token Optimizer set this key")
	}
	data, ok := ssSettingsReadForWrite(x.c)
	if !ok {
		return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
	}
	return mcScUndo(x, data, now, "removed", true)
}

// ---- status ---------------------------------------------------------------------

var mcScStateReasons = map[string]string{
	"set":           "set by Token Optimizer",
	"user-set":      "you set the key yourself; left alone",
	"user-declined": "you removed or changed the key after we set it",
	"auto-reverted": "removed again after a negative 14-day check",
	"removed":       "you removed it with subagent-cache disable; final",
}

// mcScPyFloatExc is float(v) inside status: its value, or the exception.
func mcScPyFloatExc(v any) (float64, error) {
	f, st := pyFloatAny(v)
	switch st {
	case pyFloatTypeError:
		return 0, mcScExc{"TypeError"}
	case pyFloatValueError:
		return 0, mcScExc{"ValueError"}
	}
	return f, nil
}

// mcScPyInt is int(f) for a float that Python accepts: NaN raises ValueError,
// an infinity OverflowError; a value past int64 is not reproduced.
func mcScPyInt(f float64) (int64, error) {
	switch {
	case math.IsNaN(f):
		return 0, mcScExc{"ValueError"}
	case math.IsInf(f, 0):
		return 0, mcScExc{"OverflowError"}
	case math.Abs(f) >= 9.2e18:
		ptQFail("int() beyond int64")
	}
	return pyTruncInt(f), nil
}

// mcScStatus is subagent_cache_status(days=30, now, use_cache). The error is
// the mcScExc that escapes it.
func mcScStatus(x *mcScEnv, now float64, useCache bool) (jsonObj, error) {
	c := x.c
	marker := ssSCReadMarker(c)
	var current any
	if v, _ := ssReadSettingsChecked(c); v != nil {
		if o, isObj := v.(jsonObj); isObj {
			current, _ = jsonObjGet(o, ssSCKey)
		}
	}
	mstate := ssSCState(marker)
	state, who := "off", ""
	var reason any
	switch {
	case mcScOptOut(c):
		state, reason = "opted-out", ssSCEnv+" is set"
	case mstate == "set" && mcScIs1h(current):
		state, who = "set", "token-optimizer"
	case mstate == "set":
		state, reason = "user-declined", "the user removed or changed the key after we set it"
	case (mstate == "user-declined" || mstate == "auto-reverted" || mstate == "opted-out" || mstate == "removed") && current == nil:
		state, reason = mstate, strings.ReplaceAll(mstate, "-", " ")
	case mstate == "user-set" || current != nil:
		state, who = "user-set", "user"
	}
	var hint any
	if mcScIs1h(current) && marker == nil {
		if ptQExists(filepath.Join(c.snap, ssSCMarkerName)) {
			hint = "the Token Optimizer marker is corrupt or unreadable, so " +
				"`subagent-cache disable` cannot prove this tool set the key; " +
				"remove the key from settings.json by hand if Token Optimizer " +
				"set it"
		} else {
			hint = "no Token Optimizer marker records who set this key; if an " +
				"older version set it, remove the key from settings.json " +
				"by hand"
		}
	}
	var payoff jsonObj
	var source string
	haveJudge := false
	ageSet, age := false, int64(0)
	if useCache {
		var want *float64
		if state == "set" {
			if v, _ := jsonObjGet(marker, "set_ts"); v != nil {
				f, err := mcScPyFloatExc(v)
				if err != nil {
					return nil, err
				}
				want = &f
			}
		}
		_, rec := mcScVerdictFor(x, now, want)
		p, isObj := ptQGet(rec, "payoff", nil).(jsonObj)
		if rec != nil && ptQTruthy(ptQGet(rec, "complete", nil)) && isObj {
			payoff, source, haveJudge = p, "cached", true
			ts, err := mcScPyFloatExc(ptQGet(rec, "ts", nil))
			if err != nil {
				return nil, err
			}
			n, err := mcScPyInt(now - ts)
			if err != nil {
				return nil, err
			}
			ageSet, age = true, max(0, n)
		} else {
			payoff, source = mcScPayoffZero(30), "none"
		}
	} else {
		payoff, source, haveJudge = mcScPayoff(x, 30, now, nil, -1, -1), "live", true
	}
	billing := x.dk.kwBillingMode()
	var postDays *int64
	if state == "set" && source == "cached" {
		if v, _ := jsonObjGet(marker, "set_ts"); ptQTruthy(v) {
			if f, st := pyFloatAny(v); st == pyFloatOK && !math.IsNaN((now-f)/86400) {
				n, err := mcScPyInt((now - f) / 86400)
				if err != nil {
					return nil, err
				}
				n = max(1, n)
				postDays = &n
			}
		}
	}
	var judgeWith jsonObj
	if haveJudge {
		judgeWith = payoff
	}
	var whoV, setTS any
	if who != "" {
		whoV = who
	}
	if who == "token-optimizer" {
		setTS, _ = jsonObjGet(marker, "set_ts")
	}
	var recPayoff jsonObj
	if source == "live" || source == "cached" {
		recPayoff = payoff
	}
	out := jsonObj{
		{"state", state},
		{"set_by", whoV},
		{"billing_mode", billing},
		{"reason", reason},
		{"set_ts", setTS},
		{"payoff", payoff},
		{"payoff_source", source},
		{"auto_decision", mcScStatusDecision(state, marker, judgeWith, mcScForceOn(c), source)},
		{"recommendation", mcScNone(mcScRecommendation(x, state, current, recPayoff, billing, postDays))},
		{"hint", hint},
		{"estimate", true},
	}
	if ageSet {
		out = append(out, jsonKV{"payoff_age_seconds", age})
	}
	return out, nil
}

// mcScStatusDecision is _subagent_cache_status_decision(state, marker,
// payoff, force_on, source) (judgeWith nil: payoff None).
func mcScStatusDecision(state string, marker, judgeWith jsonObj, forceOn bool, source string) jsonObj {
	var stored any
	if marker != nil {
		stored, _ = jsonObjGet(marker, "auto_decision")
	}
	switch state {
	case "opted-out":
		return jsonObj{{"decision", "opted-out"}, {"reason", ssSCEnv + " is set to off"}}
	case "set", "user-set", "user-declined", "auto-reverted", "removed":
		if s, isObj := stored.(jsonObj); state == "set" && isObj {
			return ssObjCopy(s)
		}
		return jsonObj{{"decision", state}, {"reason", mcScStateReasons[state]}}
	}
	if forceOn {
		return jsonObj{{"decision", "forced-on"}, {"reason", ssSCEnv + "=1 (always on)"}}
	}
	if judgeWith != nil {
		return append(ssObjCopy(mcScJudgeStrict(judgeWith)), jsonKV{"source", source})
	}
	if s, isObj := stored.(jsonObj); isObj {
		return ssObjCopy(s)
	}
	return jsonObj{{"decision", "pending"},
		{"reason", "no payoff scan yet; one runs in the background at the next session start"}}
}

// mcScJudgeStrict is _subagent_cache_judge_payoff(payoff) where its exception
// escapes (a traceback in Python): a clear error here.
func mcScJudgeStrict(payoff jsonObj) (res jsonObj) {
	if _, raised := catchAs[ssMiscAbort](func() { res = ssSCJudge(payoff) }); raised {
		mcFail("judging the subagent cache payoff failed on a malformed verdict value")
	}
	return res
}

// mcScRecommendation is _subagent_cache_recommendation(state, current,
// payoff, billing, post_enable_days) (nil: None; payoff nil: None).
func mcScRecommendation(x *mcScEnv, state string, current any, payoff jsonObj, billing string, postDays *int64) (res jsonObj) {
	defer swallowAs[ssMiscAbort]() // except Exception: return None
	switch state {
	case "platform-gap", "opted-out", "env-override", "external-setting", "unknown-settings":
		return nil
	}
	if current != nil && !mcScIs1h(current) {
		return nil
	}
	cmd := mcScCmd(x.c, "")
	est := "estimate"
	if billing == "subscription" {
		est = "API-equivalent estimate"
	}
	days := int64(30)
	if payoff != nil {
		days = ssPyIntOr(ptQGet(payoff, "window_days", nil), 30)
	}
	window := "the last " + itoa64(days) + " days"
	if postDays != nil {
		window = "the " + itoa64(*postDays) + " days since it was set"
	}
	if payoff == nil {
		return jsonObj{{"action", "none"},
			{"line", "no payoff verdict yet; the background scan writes it at the next session start"}}
	}
	decision := ssSCJudge(payoff)
	dd, _ := ptQGet(decision, "decision", nil).(string)
	dr, _ := ptQGet(decision, "reason", nil).(string)
	net := ssPyFloatOr(ptQGet(payoff, "net_usd_est", nil))
	if mcScIs1h(current) {
		if dd == "not-enough-data" {
			return jsonObj{{"action", "none"}, {"line", dr}}
		}
		if net < 0 {
			if state != "set" {
				return jsonObj{{"action", "disable"}, {"manual", true},
					{"line", "is costing about $" + ssFmt2(math.Abs(net)) + " net (" + est + ") over " + window +
						"; remove " + ssSCKey + " from settings.json by hand"}}
			}
			return jsonObj{{"action", "disable"},
				{"line", "is costing about $" + ssFmt2(math.Abs(net)) + " net (" + est + ") over " + window +
					"; turn off: `" + cmd + " disable`"}}
		}
		if dd == "recommend" {
			return jsonObj{{"action", "keep"},
				{"line", "is paying: +$" + ssFmt2(net) + " net (" + est + ") over " + window + "; nothing to do"}}
		}
		saved := ssPyFloatOr(ptQGet(payoff, "savings_usd_est", nil))
		premium := ssPyFloatOr(ptQGet(payoff, "extra_write_cost_usd_est", nil))
		return jsonObj{{"action", "none"},
			{"line", "about break-even over " + window + ": saved $" + ssFmt2(saved) +
				" vs premium $" + ssFmt2(premium) + " (" + est + "); nothing to do"}}
	}
	if dd == "recommend" {
		return jsonObj{{"action", "enable"},
			{"line", "would have saved about $" + ssFmt2(net) + " net (" + est + ") over " + window +
				"; turn on: `" + cmd + " enable`"}}
	}
	return jsonObj{{"action", "none"}, {"line", dr}}
}

// mcScPayoffLines is _subagent_cache_payoff_lines(p, billing_mode).
func mcScPayoffLines(p jsonObj, billing any) string {
	get := func(k string) any { return ptQGet(p, k, nil) }
	within := ssPyIntOr(get("within_agent_tokens"), 0)
	across := ssPyIntOr(get("across_spawn_tokens"), 0)
	realized := ssPyIntOr(get("realized_read_tokens"), 0)
	premiumTok := ssPyIntOr(get("write_tokens_5m"), 0) + ssPyIntOr(get("write_tokens_1h"), 0)
	net := ssPyFloatOr(get("net_usd_est"))
	saved := ssPyFloatOr(get("savings_usd_est"))
	extra := ssPyFloatOr(get("extra_write_cost_usd_est"))
	days := ptQGet(p, "window_days", int64(30))
	tokens := dbDetectComma(within+across+realized) + " tokens a 1h cache reads instead of rewriting " +
		"(within one agent " + dbDetectComma(within) + ", across spawns " + dbDetectComma(across) + ", " +
		"already realized " + dbDetectComma(realized) + ") against the 1h write premium on " +
		dbDetectComma(premiumTok) + " written tokens"
	sign := ""
	if net < 0 {
		sign = "-"
	}
	money := "net " + sign + "$" + ssFmt2(math.Abs(net)) + " (saved $" + ssFmt2(saved) + " - premium $" + ssFmt2(extra) + ")"
	var first string
	if b, _ := billing.(string); b == "subscription" {
		first = "  last " + ptQStr(days) + "d: " + tokens + "; " + money + " API-equivalent, " +
			"your plan is not billed per token. ESTIMATE from your own transcripts."
	} else {
		first = "  last " + ptQStr(days) + "d: " + money + "; " + tokens + ". " +
			"ESTIMATE from your own transcripts."
	}
	grouping := get("grouping")
	if !ptQTruthy(grouping) {
		grouping = "project+model (agent type not recorded)"
	}
	second := "  assumes: a 5-60 min gap means the 5m cache missed and a 1h one hits; " +
		"shared prefix = smallest first request of a group, grouped by " +
		ptQStr(grouping) + "; " +
		dbDetectComma(ssPyIntOr(get("subagent_requests"), 0)) + " subagent requests " +
		"(the recommendation needs " + strconv.Itoa(ssSCMinRequests) + ")."
	return first + "\n" + second
}

// ---- the command ----------------------------------------------------------------

func runSubagentCache(args []string) int {
	return mcScWith(args, mcScCLI)
}

// mcScCLI is _subagent_cache_cli(["subagent-cache", *rest]).
func mcScCLI(x *mcScEnv, rest []string) int {
	argv := append([]string{"subagent-cache"}, rest...)
	asJSON := containsStr(argv, "--json")
	sub := "status"
	if len(argv) > 1 {
		sub = argv[1]
	}
	switch sub {
	case "status", "enable", "disable", "scan":
	default:
		x.line(mcCmdText(x.c.plan.root, "usage: measure.py subagent-cache status|enable|disable [--json]"))
		return 2
	}
	switch sub {
	case "scan":
		var since *float64
		for i, a := range argv {
			if a != "--since" {
				continue
			}
			if i+1 < len(argv) {
				f, valid, sure := pyParseFloatStr(argv[i+1])
				if !sure {
					ptQFail("float() of an unusual --since value")
				}
				if valid {
					since = &f
				}
			}
			break
		}
		token, _ := x.c.env.env(ssSCScanToken)
		s := mcScScanCompute(x, mcScNow(), since, token)
		if s == nil {
			x.line("[Token Optimizer] subagent cache scan: skipped (another scan " +
				"is running, or not Claude Code)")
			return 0
		}
		s.commit(x)
		if ptQTruthy(ptQGet(s.rec, "complete", nil)) {
			x.line("[Token Optimizer] subagent cache scan: verdict saved")
		} else {
			x.line("[Token Optimizer] subagent cache scan: incomplete (" +
				ptQStr(ptQGet(s.rec, "reason", nil)) + "); no verdict")
		}
		return 0
	case "enable":
		p := mcScPayoff(x, 30, mcScNow(), nil, -1, -1)
		billing := x.dk.kwBillingMode()
		r := mcScEnable(x, mcScNow())
		if asJSON {
			x.line(jsonDumpsIndent(append(ssObjCopy(r), jsonKV{"payoff", p}), true))
			return 0
		}
		x.line(mcScPayoffLines(p, billing))
		if n := ptQGet(r, "notice", nil); ptQTruthy(n) {
			x.line("[Token Optimizer] " + ptQStr(n))
		} else {
			x.line("[Token Optimizer] subagent cache: " + ptQStr(ptQGet(r, "state", nil)) +
				mcScIf(ptQTruthy(ptQGet(r, "changed", nil)), " (settings.json changed)") + mcScWhy(r))
		}
		return 0
	case "disable":
		r := mcScDisable(x, mcScNow())
		if asJSON {
			x.line(jsonDumpsIndent(r, true))
			return 0
		}
		state := ptQGet(r, "state", nil)
		if !ptQTruthy(state) {
			state = "unknown"
		}
		x.line("[Token Optimizer] subagent cache: " + ptQStr(state) +
			mcScIf(ptQTruthy(ptQGet(r, "changed", nil)), " (key removed)") + mcScWhy(r))
		return 0
	}
	r, err := mcScStatus(x, mcScNow(), false)
	if exc, raised := err.(mcScExc); raised {
		mcFail(mcScStatusFailed(exc)) // a traceback in Python
	}
	if asJSON {
		x.line(jsonDumpsIndent(r, true))
		return 0
	}
	p, _ := ptQGet(r, "payoff", nil).(jsonObj)
	if p == nil {
		p = jsonObj{}
	}
	head := "[Token Optimizer] subagent cache: " + ptQStr(ptQGet(r, "state", nil))
	if by := ptQGet(r, "set_by", nil); ptQTruthy(by) {
		head += " (set by " + ptQStr(by) + ")"
	}
	x.line(head)
	if why := ptQGet(r, "reason", nil); ptQTruthy(why) {
		x.line("  why: " + ptQStr(why))
	}
	ad, _ := ptQGet(r, "auto_decision", nil).(jsonObj)
	if len(ad) > 0 {
		v := ptQGet(ad, "reason", nil)
		if !ptQTruthy(v) {
			v = ptQGet(ad, "decision", nil)
		}
		x.line("  verdict: " + ptQStr(v))
	}
	rec, _ := ptQGet(r, "recommendation", nil).(jsonObj)
	if ln := ptQGet(rec, "line", nil); ptQTruthy(ln) {
		adReason := ptQGet(ad, "reason", nil)
		lnS, _ := ln.(string)
		arS, isStr := adReason.(string)
		if !(isStr && arS == lnS) && !mcRecsCovers(x, "subagent_cache") {
			x.line("  advice: " + ptQStr(ln))
		}
	}
	if h := ptQGet(r, "hint", nil); ptQTruthy(h) {
		x.line("  note: " + ptQStr(h))
	}
	x.line(mcScPayoffLines(p, ptQGet(r, "billing_mode", nil)))
	mcScStatusRecsLines(x)
	return 0
}

// mcScStatusRecsLines is the status command's daily-record block, inside
// its own try: a raise stops it after the lines already printed.
func mcScStatusRecsLines(x *mcScEnv) {
	blk := mcRecsBlock(x)
	items, _ := ptQGet(blk, "items", nil).([]any)
	if !ptQTruthy(ptQGet(blk, "items", nil)) {
		return
	}
	if items == nil {
		ptQFail("record items that are not a list")
	}
	x.line("  usage recommendations (daily record):")
	for _, it := range items {
		ln, ok, err := mcRecsItemLine(it)
		if err != nil {
			return
		}
		if ok {
			x.line("    " + ln)
		}
	}
}

func mcScIf(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

// mcScWhy is f": {r['reason']}" if r.get("reason") else "".
func mcScWhy(r jsonObj) string {
	if v := ptQGet(r, "reason", nil); ptQTruthy(v) {
		return ": " + ptQStr(v)
	}
	return ""
}
