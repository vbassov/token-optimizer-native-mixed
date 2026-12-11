//go:build windows

package ledger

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
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// mcScExc is a Python exception (its class name) escaping subagent_cache_status.
type mcScExc struct{ class string }

func (e mcScExc) Error() string { return e.class }

// mcScStatusFailed is the status command's traceback line for exc.
func mcScStatusFailed(exc mcScExc) string {
	return "subagent-cache status failed (" + exc.class + " on a malformed marker or verdict value)"
}

// McScNow is time.time().
func McScNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func McScIs1h(v any) bool {
	s, ok := v.(string)
	return ok && s == "1h"
}

// mcScNone is a dict or None (a nil pyx.JsonObj would dump as {}).
func mcScNone(o pyx.JsonObj) any {
	if o == nil {
		return nil
	}
	return o
}

// mcScOptOut / mcScForceOn are _subagent_cache_optout() / _force_on().
func mcScOptOut(c *settings.SsCtx) bool {
	w, set := SsSCEnvWord(c, SsSCEnv)
	return set && (w == "0" || w == "false" || w == "off" || w == "no")
}

func mcScForceOn(c *settings.SsCtx) bool {
	w, set := SsSCEnvWord(c, SsSCEnv)
	return set && (w == "1" || w == "true" || w == "on" || w == "yes")
}

// McScCmd is _subagent_cache_cmd(action).
func McScCmd(c *settings.SsCtx, action string) string {
	s := SsDmnMeasureCLI(c) + " subagent-cache"
	if action != "" {
		s += " " + action
	}
	return s
}

// mcScResult is {"state", "changed", "reason", "notice": None}.
func mcScResult(state string, changed bool, reason any) pyx.JsonObj {
	return pyx.JsonObj{{K: "state", V: state}, {K: "changed", V: changed}, {K: "reason", V: reason}, {K: "notice", V: nil}}
}

// mcScRefusal is _settings_write_refusal_reason(). An OSError refusal names
// the Go error where Python names "<class>: <message>".
func mcScRefusal(c *settings.SsCtx) string {
	if r := c.Settings.LastRefusal; r != "" {
		return r
	}
	return "settings.json locked or guard refused the write"
}

// mcScReadVerdict is _subagent_cache_read_verdict() (nil: None).
func mcScReadVerdict(x *keepwarm.McScEnv) pyx.JsonObj {
	if x.HaveVerdict {
		return x.Verdict
	}
	f := platform.PtQReadJSON(filepath.Join(x.E.SnapDir, SsSCVerdictName), false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	o, _ := f.V.(pyx.JsonObj)
	return o
}

// McScVerdictFor is _subagent_cache_verdict_for(now, since_ts) (since nil: None).
func McScVerdictFor(x *keepwarm.McScEnv, now float64, since *float64) (string, pyx.JsonObj) {
	rec := mcScReadVerdict(x)
	if rec == nil {
		return "missing", nil
	}
	have, _ := pyx.JsonObjGet(rec, "since_ts")
	same := false
	switch {
	case have == nil && since == nil:
		same = true
	case have != nil && since != nil:
		h, st := pyx.FloatAny(have)
		if st != pyx.FloatOK {
			return "missing", nil
		}
		same = math.Abs(h-*since) < 1e-6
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
	if age > SsSCVerdictAge || age < -3600 {
		return "stale", rec
	}
	return "fresh", rec
}

// mcScHolder is _subagent_cache_external_key_holder(): the path of the first
// higher-priority settings file that sets the key (or cannot be read).
func mcScHolder(x *keepwarm.McScEnv) (path string, unreadable, found bool) {
	c := x.C
	if c.Env.Cwd == "" {
		McFail("the current directory does not resolve") // escapes subagent_cache_enable: a traceback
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
			if o, isObj := f.V.(pyx.JsonObj); isObj && settings.SsObjHas(o, SsSCKey) {
				return src, false, true
			}
			continue
		}
		return src, true, true
	}
	return "", false, false
}

// mcScUndo is _subagent_cache_undo(data, now, why, user_initiated).
func mcScUndo(x *keepwarm.McScEnv, data pyx.JsonObj, now float64, why string, user bool) pyx.JsonObj {
	v, has := pyx.JsonObjGet(data, SsSCKey)
	if !has {
		return mcScResult(why, false, "key already absent")
	}
	if !McScIs1h(v) {
		return mcScResult("user-changed", false, `value is no longer "1h"; leaving it alone`)
	}
	if !settings.SsMisc2WriteRemovingAs(x.C, settings.SsObjDel(data, SsSCKey), SsSCKey, user) {
		return mcScResult("write-refused", false, mcScRefusal(x.C))
	}
	SsSCWriteMarker(x.C, pyx.JsonObj{{K: "state", V: why}, {K: "ts", V: now}, {K: "set_by", V: "token-optimizer"}})
	return mcScResult(why, true, nil)
}

// mcScEnable is subagent_cache_enable(now, automatic=False): the explicit
// command, which may clear any marker state and create settings.json.
func mcScEnable(x *keepwarm.McScEnv, now float64) pyx.JsonObj {
	c := x.C
	if mcScOptOut(c) {
		marker := SsSCReadMarker(c)
		data, ok := settings.SsSettingsReadForWrite(c)
		if ok && len(marker) > 0 && SsSCState(marker) == "set" {
			return quality.JsonObjSet(mcScUndo(x, data, now, "opted-out", false), "state", "opted-out")
		}
		return mcScResult("opted-out", false, SsSCEnv+" is set")
	}
	marker := SsSCReadMarker(c)
	if SsSCState(marker) == "set" {
		data, ok := McSettingsForWrite(c)
		if !ok {
			return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
		}
		if v, _ := pyx.JsonObjGet(data, SsSCKey); McScIs1h(v) {
			return append(mcScResult("set", false, nil), pyx.JsonKV{K: "current", V: "1h"})
		}
		// an explicit enable falls through to the normal set path
	}
	for _, k := range []string{"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL", "FORCE_PROMPT_CACHING_5M"} {
		if v, _ := c.Env.Getenv(k); pyx.StripSpace(v) != "" {
			return mcScResult("env-override", false, k+" is set")
		}
	}
	if path, unreadable, found := mcScHolder(x); found {
		if unreadable {
			return mcScResult("unknown-settings", false, "external settings file unreadable: "+path)
		}
		return mcScResult("external-setting", false, path+" already sets the key")
	}
	data, ok := McSettingsForWrite(c)
	if !ok {
		return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
	}
	missing := !quality.PtQExists(settings.SsSettingsPath(c))
	if v, has := pyx.JsonObjGet(data, SsSCKey); has {
		SsSCWriteMarker(c, pyx.JsonObj{{K: "state", V: "user-set"}, {K: "ts", V: now}, {K: "set_by", V: "user"}})
		return append(mcScResult("user-set", false, "the user already set the key"), pyx.JsonKV{K: "current", V: v})
	}
	ver, known := SsMisc2ClaudeVersion(c)
	if !known {
		return mcScResult("version-unsupported", false, "Claude Code version unknown")
	}
	if SsMisc2Less(ver, SsMisc2CCFloor) {
		return mcScResult("version-unsupported", false, "Claude Code "+mcScSemver(ver)+" < "+mcScSemver(SsMisc2CCFloor))
	}
	if !settings.SsWriteSettingsUser(c, quality.JsonObjSet(settings.SsObjCopy(data), SsSCKey, "1h")) {
		return mcScResult("write-refused", false, mcScRefusal(c))
	}
	SsSCWriteMarker(c, pyx.JsonObj{
		{K: "state", V: "set"},
		{K: "set_ts", V: now},
		{K: "previous", V: pyx.JsonObj{{K: "present", V: false}}},
		{K: "set_by", V: "token-optimizer"},
		{K: "auto_decision", V: pyx.JsonObj{{K: "decision", V: "manual"},
			{K: "reason", V: "enabled by the subagent-cache enable command"}, {K: "ts", V: now}}},
	})
	what := "Token Optimizer set the subagent cache to 1 hour (was 5 minutes)."
	if missing {
		what += " Created settings.json -- it did not exist."
	}
	return pyx.JsonObj{{K: "state", V: "set"}, {K: "changed", V: true}, {K: "reason", V: nil},
		{K: "notice", V: what + " Undo: " + McScCmd(c, "disable")}, {K: "created_settings", V: missing}}
}

func mcScSemver(v [3]int64) string {
	return pyx.Itoa64(v[0]) + "." + pyx.Itoa64(v[1]) + "." + pyx.Itoa64(v[2])
}

// McScDisable is subagent_cache_disable(now).
func McScDisable(x *keepwarm.McScEnv, now float64) pyx.JsonObj {
	marker := SsSCReadMarker(x.C)
	if len(marker) == 0 || SsSCState(marker) != "set" {
		return mcScResult("nothing-to-undo", false, "no marker says Token Optimizer set this key")
	}
	data, ok := settings.SsSettingsReadForWrite(x.C)
	if !ok {
		return mcScResult("unknown-settings", false, "settings.json unreadable or missing")
	}
	return mcScUndo(x, data, now, "removed", true)
}

var mcScStateReasons = map[string]string{
	"set":           "set by Token Optimizer",
	"user-set":      "you set the key yourself; left alone",
	"user-declined": "you removed or changed the key after we set it",
	"auto-reverted": "removed again after a negative 14-day check",
	"removed":       "you removed it with subagent-cache disable; final",
}

// mcScPyFloatExc is float(v) inside status: its value, or the exception.
func mcScPyFloatExc(v any) (float64, error) {
	f, st := pyx.FloatAny(v)
	switch st {
	case pyx.FloatTypeError:
		return 0, mcScExc{"TypeError"}
	case pyx.FloatValueError:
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
		pyx.PtQFail("int() beyond int64")
	}
	return pyx.TruncInt(f), nil
}

// McScStatus is subagent_cache_status(days=30, now, use_cache). The error is
// the mcScExc that escapes it.
func McScStatus(x *keepwarm.McScEnv, now float64, useCache bool) (pyx.JsonObj, error) {
	c := x.C
	marker := SsSCReadMarker(c)
	var current any
	if v, _ := settings.SsReadSettingsChecked(c); v != nil {
		if o, isObj := v.(pyx.JsonObj); isObj {
			current, _ = pyx.JsonObjGet(o, SsSCKey)
		}
	}
	mstate := SsSCState(marker)
	state, who := "off", ""
	var reason any
	switch {
	case mcScOptOut(c):
		state, reason = "opted-out", SsSCEnv+" is set"
	case mstate == "set" && McScIs1h(current):
		state, who = "set", "token-optimizer"
	case mstate == "set":
		state, reason = "user-declined", "the user removed or changed the key after we set it"
	case (mstate == "user-declined" || mstate == "auto-reverted" || mstate == "opted-out" || mstate == "removed") && current == nil:
		state, reason = mstate, strings.ReplaceAll(mstate, "-", " ")
	case mstate == "user-set" || current != nil:
		state, who = "user-set", "user"
	}
	var hint any
	if McScIs1h(current) && marker == nil {
		if quality.PtQExists(filepath.Join(c.Snap, ssSCMarkerName)) {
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
	var payoff pyx.JsonObj
	var source string
	haveJudge := false
	ageSet, age := false, int64(0)
	if useCache {
		var want *float64
		if state == "set" {
			if v, _ := pyx.JsonObjGet(marker, "set_ts"); v != nil {
				f, err := mcScPyFloatExc(v)
				if err != nil {
					return nil, err
				}
				want = &f
			}
		}
		_, rec := McScVerdictFor(x, now, want)
		p, isObj := pyx.PtQGet(rec, "payoff", nil).(pyx.JsonObj)
		if rec != nil && pyx.PtQTruthy(pyx.PtQGet(rec, "complete", nil)) && isObj {
			payoff, source, haveJudge = p, "cached", true
			ts, err := mcScPyFloatExc(pyx.PtQGet(rec, "ts", nil))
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
	billing := x.Dk.KwBillingMode()
	var postDays *int64
	if state == "set" && source == "cached" {
		if v, _ := pyx.JsonObjGet(marker, "set_ts"); pyx.PtQTruthy(v) {
			if f, st := pyx.FloatAny(v); st == pyx.FloatOK && !math.IsNaN((now-f)/86400) {
				n, err := mcScPyInt((now - f) / 86400)
				if err != nil {
					return nil, err
				}
				n = max(1, n)
				postDays = &n
			}
		}
	}
	var judgeWith pyx.JsonObj
	if haveJudge {
		judgeWith = payoff
	}
	var whoV, setTS any
	if who != "" {
		whoV = who
	}
	if who == "token-optimizer" {
		setTS, _ = pyx.JsonObjGet(marker, "set_ts")
	}
	var recPayoff pyx.JsonObj
	if source == "live" || source == "cached" {
		recPayoff = payoff
	}
	out := pyx.JsonObj{
		{K: "state", V: state},
		{K: "set_by", V: whoV},
		{K: "billing_mode", V: billing},
		{K: "reason", V: reason},
		{K: "set_ts", V: setTS},
		{K: "payoff", V: payoff},
		{K: "payoff_source", V: source},
		{K: "auto_decision", V: mcScStatusDecision(state, marker, judgeWith, mcScForceOn(c), source)},
		{K: "recommendation", V: mcScNone(mcScRecommendation(x, state, current, recPayoff, billing, postDays))},
		{K: "hint", V: hint},
		{K: "estimate", V: true},
	}
	if ageSet {
		out = append(out, pyx.JsonKV{K: "payoff_age_seconds", V: age})
	}
	return out, nil
}

// mcScStatusDecision is _subagent_cache_status_decision(state, marker,
// payoff, force_on, source) (judgeWith nil: payoff None).
func mcScStatusDecision(state string, marker, judgeWith pyx.JsonObj, forceOn bool, source string) pyx.JsonObj {
	var stored any
	if marker != nil {
		stored, _ = pyx.JsonObjGet(marker, "auto_decision")
	}
	switch state {
	case "opted-out":
		return pyx.JsonObj{{K: "decision", V: "opted-out"}, {K: "reason", V: SsSCEnv + " is set to off"}}
	case "set", "user-set", "user-declined", "auto-reverted", "removed":
		if s, isObj := stored.(pyx.JsonObj); state == "set" && isObj {
			return settings.SsObjCopy(s)
		}
		return pyx.JsonObj{{K: "decision", V: state}, {K: "reason", V: mcScStateReasons[state]}}
	}
	if forceOn {
		return pyx.JsonObj{{K: "decision", V: "forced-on"}, {K: "reason", V: SsSCEnv + "=1 (always on)"}}
	}
	if judgeWith != nil {
		return append(settings.SsObjCopy(McScJudgeStrict(judgeWith)), pyx.JsonKV{K: "source", V: source})
	}
	if s, isObj := stored.(pyx.JsonObj); isObj {
		return settings.SsObjCopy(s)
	}
	return pyx.JsonObj{{K: "decision", V: "pending"},
		{K: "reason", V: "no payoff scan yet; one runs in the background at the next session start"}}
}

// McScJudgeStrict is _subagent_cache_judge_payoff(payoff) where its exception
// escapes (a traceback in Python): a clear error here.
func McScJudgeStrict(payoff pyx.JsonObj) (res pyx.JsonObj) {
	if _, raised := platform.CatchAs[dbcore.SsMiscAbort](func() { res = SsSCJudge(payoff) }); raised {
		McFail("judging the subagent cache payoff failed on a malformed verdict value")
	}
	return res
}

// mcScRecommendation is _subagent_cache_recommendation(state, current,
// payoff, billing, post_enable_days) (nil: None; payoff nil: None).
func mcScRecommendation(x *keepwarm.McScEnv, state string, current any, payoff pyx.JsonObj, billing string, postDays *int64) (res pyx.JsonObj) {
	defer platform.SwallowAs[dbcore.SsMiscAbort]() // except Exception: return None
	switch state {
	case "platform-gap", "opted-out", "env-override", "external-setting", "unknown-settings":
		return nil
	}
	if current != nil && !McScIs1h(current) {
		return nil
	}
	cmd := McScCmd(x.C, "")
	est := "estimate"
	if billing == "subscription" {
		est = "API-equivalent estimate"
	}
	days := int64(30)
	if payoff != nil {
		days = SsPyIntOr(pyx.PtQGet(payoff, "window_days", nil), 30)
	}
	window := "the last " + pyx.Itoa64(days) + " days"
	if postDays != nil {
		window = "the " + pyx.Itoa64(*postDays) + " days since it was set"
	}
	if payoff == nil {
		return pyx.JsonObj{{K: "action", V: "none"},
			{K: "line", V: "no payoff verdict yet; the background scan writes it at the next session start"}}
	}
	decision := SsSCJudge(payoff)
	dd, _ := pyx.PtQGet(decision, "decision", nil).(string)
	dr, _ := pyx.PtQGet(decision, "reason", nil).(string)
	net := SsPyFloatOr(pyx.PtQGet(payoff, "net_usd_est", nil))
	if McScIs1h(current) {
		if dd == "not-enough-data" {
			return pyx.JsonObj{{K: "action", V: "none"}, {K: "line", V: dr}}
		}
		if net < 0 {
			if state != "set" {
				return pyx.JsonObj{{K: "action", V: "disable"}, {K: "manual", V: true},
					{K: "line", V: "is costing about $" + SsFmt2(math.Abs(net)) + " net (" + est + ") over " + window +
						"; remove " + SsSCKey + " from settings.json by hand"}}
			}
			return pyx.JsonObj{{K: "action", V: "disable"},
				{K: "line", V: "is costing about $" + SsFmt2(math.Abs(net)) + " net (" + est + ") over " + window +
					"; turn off: `" + cmd + " disable`"}}
		}
		if dd == "recommend" {
			return pyx.JsonObj{{K: "action", V: "keep"},
				{K: "line", V: "is paying: +$" + SsFmt2(net) + " net (" + est + ") over " + window + "; nothing to do"}}
		}
		saved := SsPyFloatOr(pyx.PtQGet(payoff, "savings_usd_est", nil))
		premium := SsPyFloatOr(pyx.PtQGet(payoff, "extra_write_cost_usd_est", nil))
		return pyx.JsonObj{{K: "action", V: "none"},
			{K: "line", V: "about break-even over " + window + ": saved $" + SsFmt2(saved) +
				" vs premium $" + SsFmt2(premium) + " (" + est + "); nothing to do"}}
	}
	if dd == "recommend" {
		return pyx.JsonObj{{K: "action", V: "enable"},
			{K: "line", V: "would have saved about $" + SsFmt2(net) + " net (" + est + ") over " + window +
				"; turn on: `" + cmd + " enable`"}}
	}
	return pyx.JsonObj{{K: "action", V: "none"}, {K: "line", V: dr}}
}

// mcScPayoffLines is _subagent_cache_payoff_lines(p, billing_mode).
func mcScPayoffLines(p pyx.JsonObj, billing any) string {
	get := func(k string) any { return pyx.PtQGet(p, k, nil) }
	within := SsPyIntOr(get("within_agent_tokens"), 0)
	across := SsPyIntOr(get("across_spawn_tokens"), 0)
	realized := SsPyIntOr(get("realized_read_tokens"), 0)
	premiumTok := SsPyIntOr(get("write_tokens_5m"), 0) + SsPyIntOr(get("write_tokens_1h"), 0)
	net := SsPyFloatOr(get("net_usd_est"))
	saved := SsPyFloatOr(get("savings_usd_est"))
	extra := SsPyFloatOr(get("extra_write_cost_usd_est"))
	days := pyx.PtQGet(p, "window_days", int64(30))
	tokens := DbDetectComma(within+across+realized) + " tokens a 1h cache reads instead of rewriting " +
		"(within one agent " + DbDetectComma(within) + ", across spawns " + DbDetectComma(across) + ", " +
		"already realized " + DbDetectComma(realized) + ") against the 1h write premium on " +
		DbDetectComma(premiumTok) + " written tokens"
	sign := ""
	if net < 0 {
		sign = "-"
	}
	money := "net " + sign + "$" + SsFmt2(math.Abs(net)) + " (saved $" + SsFmt2(saved) + " - premium $" + SsFmt2(extra) + ")"
	var first string
	if b, _ := billing.(string); b == "subscription" {
		first = "  last " + pyx.PtQStr(days) + "d: " + tokens + "; " + money + " API-equivalent, " +
			"your plan is not billed per token. ESTIMATE from your own transcripts."
	} else {
		first = "  last " + pyx.PtQStr(days) + "d: " + money + "; " + tokens + ". " +
			"ESTIMATE from your own transcripts."
	}
	grouping := get("grouping")
	if !pyx.PtQTruthy(grouping) {
		grouping = "project+model (agent type not recorded)"
	}
	second := "  assumes: a 5-60 min gap means the 5m cache missed and a 1h one hits; " +
		"shared prefix = smallest first request of a group, grouped by " +
		pyx.PtQStr(grouping) + "; " +
		DbDetectComma(SsPyIntOr(get("subagent_requests"), 0)) + " subagent requests " +
		"(the recommendation needs " + strconv.Itoa(SsSCMinRequests) + ")."
	return first + "\n" + second
}

func RunSubagentCache(args []string) int {
	return keepwarm.McScWith(args, mcScCLI)
}

// mcScCLI is _subagent_cache_cli(["subagent-cache", *rest]).
func mcScCLI(x *keepwarm.McScEnv, rest []string) int {
	argv := append([]string{"subagent-cache"}, rest...)
	asJSON := settings.ContainsStr(argv, "--json")
	sub := "status"
	if len(argv) > 1 {
		sub = argv[1]
	}
	switch sub {
	case "status", "enable", "disable", "scan":
	default:
		x.Line(keepwarm.McCmdText(x.C.Plan.Root, "usage: measure.py subagent-cache status|enable|disable [--json]"))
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
				f, valid, sure := pyx.ParseFloatStr(argv[i+1])
				if !sure {
					pyx.PtQFail("float() of an unusual --since value")
				}
				if valid {
					since = &f
				}
			}
			break
		}
		token, _ := x.C.Env.Getenv(SsSCScanToken)
		s := McScScanCompute(x, McScNow(), since, token)
		if s == nil {
			x.Line("[Token Optimizer] subagent cache scan: skipped (another scan " +
				"is running, or not Claude Code)")
			return 0
		}
		s.Commit(x)
		if pyx.PtQTruthy(pyx.PtQGet(s.Rec, "complete", nil)) {
			x.Line("[Token Optimizer] subagent cache scan: verdict saved")
		} else {
			x.Line("[Token Optimizer] subagent cache scan: incomplete (" +
				pyx.PtQStr(pyx.PtQGet(s.Rec, "reason", nil)) + "); no verdict")
		}
		return 0
	case "enable":
		p := mcScPayoff(x, 30, McScNow(), nil, -1, -1)
		billing := x.Dk.KwBillingMode()
		r := mcScEnable(x, McScNow())
		if asJSON {
			x.Line(quality.JsonDumpsIndent(append(settings.SsObjCopy(r), pyx.JsonKV{K: "payoff", V: p}), true))
			return 0
		}
		x.Line(mcScPayoffLines(p, billing))
		if n := pyx.PtQGet(r, "notice", nil); pyx.PtQTruthy(n) {
			x.Line("[Token Optimizer] " + pyx.PtQStr(n))
		} else {
			x.Line("[Token Optimizer] subagent cache: " + pyx.PtQStr(pyx.PtQGet(r, "state", nil)) +
				mcScIf(pyx.PtQTruthy(pyx.PtQGet(r, "changed", nil)), " (settings.json changed)") + mcScWhy(r))
		}
		return 0
	case "disable":
		r := McScDisable(x, McScNow())
		if asJSON {
			x.Line(quality.JsonDumpsIndent(r, true))
			return 0
		}
		state := pyx.PtQGet(r, "state", nil)
		if !pyx.PtQTruthy(state) {
			state = "unknown"
		}
		x.Line("[Token Optimizer] subagent cache: " + pyx.PtQStr(state) +
			mcScIf(pyx.PtQTruthy(pyx.PtQGet(r, "changed", nil)), " (key removed)") + mcScWhy(r))
		return 0
	}
	r, err := McScStatus(x, McScNow(), false)
	if exc, raised := err.(mcScExc); raised {
		McFail(mcScStatusFailed(exc)) // a traceback in Python
	}
	if asJSON {
		x.Line(quality.JsonDumpsIndent(r, true))
		return 0
	}
	p, _ := pyx.PtQGet(r, "payoff", nil).(pyx.JsonObj)
	if p == nil {
		p = pyx.JsonObj{}
	}
	head := "[Token Optimizer] subagent cache: " + pyx.PtQStr(pyx.PtQGet(r, "state", nil))
	if by := pyx.PtQGet(r, "set_by", nil); pyx.PtQTruthy(by) {
		head += " (set by " + pyx.PtQStr(by) + ")"
	}
	x.Line(head)
	if why := pyx.PtQGet(r, "reason", nil); pyx.PtQTruthy(why) {
		x.Line("  why: " + pyx.PtQStr(why))
	}
	ad, _ := pyx.PtQGet(r, "auto_decision", nil).(pyx.JsonObj)
	if len(ad) > 0 {
		v := pyx.PtQGet(ad, "reason", nil)
		if !pyx.PtQTruthy(v) {
			v = pyx.PtQGet(ad, "decision", nil)
		}
		x.Line("  verdict: " + pyx.PtQStr(v))
	}
	rec, _ := pyx.PtQGet(r, "recommendation", nil).(pyx.JsonObj)
	if ln := pyx.PtQGet(rec, "line", nil); pyx.PtQTruthy(ln) {
		adReason := pyx.PtQGet(ad, "reason", nil)
		lnS, _ := ln.(string)
		arS, isStr := adReason.(string)
		if !(isStr && arS == lnS) && !McRecsCovers(x, "subagent_cache") {
			x.Line("  advice: " + pyx.PtQStr(ln))
		}
	}
	if h := pyx.PtQGet(r, "hint", nil); pyx.PtQTruthy(h) {
		x.Line("  note: " + pyx.PtQStr(h))
	}
	x.Line(mcScPayoffLines(p, pyx.PtQGet(r, "billing_mode", nil)))
	mcScStatusRecsLines(x)
	return 0
}

// mcScStatusRecsLines is the status command's daily-record block, inside
// its own try: a raise stops it after the lines already printed.
func mcScStatusRecsLines(x *keepwarm.McScEnv) {
	blk := McRecsBlock(x)
	items, _ := pyx.PtQGet(blk, "items", nil).([]any)
	if !pyx.PtQTruthy(pyx.PtQGet(blk, "items", nil)) {
		return
	}
	if items == nil {
		pyx.PtQFail("record items that are not a list")
	}
	x.Line("  usage recommendations (daily record):")
	for _, it := range items {
		ln, ok, err := McRecsItemLine(it)
		if err != nil {
			return
		}
		if ok {
			x.Line("    " + ln)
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
func mcScWhy(r pyx.JsonObj) string {
	if v := pyx.PtQGet(r, "reason", nil); pyx.PtQTruthy(v) {
		return ": " + pyx.PtQStr(v)
	}
	return ""
}
