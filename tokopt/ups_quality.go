package main

// ups_quality.go: the `quality-cache --warn --quiet` subcommand of the
// UserPromptSubmit runner (userpromptsubmit_runner._sub_quality_cache_warn):
//
//  1. the dashboard-daemon pulse (every prompt; the pulse throttles itself),
//  2. the settings self-heal (a no-op, or a hand-off),
//  3. quality_cache(throttle=120, warn_threshold=70, quiet=True, warn=True,
//     pure_time_throttle=False, force=False): recompute when the cache is
//     120 s old OR the transcript is newer than it, then the same cache
//     write, messages and checkpoints as the PostToolUse tick, plus the
//     plain-text "Quality N/100" warning gated by _maybe_quality_warn.
//
// The PostToolUse tick's pieces (pt_quality_*.go) do the work; this file adds
// the gate, the warn branch and the order of the final writes. A missing
// cache (the bootstrap, 2 s lease, and the runner's recovery run) and a missing
// transcript (no output at all) are native too: ups_boot.go.

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	upsWarnThreshold = 70
	upsDiagCap       = 256 * 1024
)

type upsTick struct {
	e     *platform.Env
	pulse *quality.PtQPulse
	plan  *quality.PtQCachePlan // nil: quality_cache returns before writing anything
	msgs  quality.PtQTickMessages

	warnFired   bool
	warnResult  pyx.JsonObj // the result after _maybe_quality_warn (the third write)
	warnStdout  string
	warnStderr  string
	warnRows    []quality.PtQNudgeRow
	finalResult pyx.JsonObj // what the checkpoints see as `result`
	finalWrite  pyx.JsonObj // the cache file's content when they run

	selfHeal  bool     // a script install: the run phase runs _quality_cache_self_heal
	bootstrap bool     // no cache file yet (ups_boot.go)
	retry     *upsBoot // the runner's recovery run, if the cache is still missing afterwards
}

// upsPlanTick plans the subcommand; it hands off (pyx.PtQFail) wherever the
// native tick is not certain.
// steerCache is the quality cache the verbosity steer rewrites just before
// this call ("" = none): its fresh mtime throttles the tick.
func upsPlanTick(e *platform.Env, in map[string]any, steerCache string) *upsTick {
	t := &upsTick{e: e}
	t.pulse = quality.PlanDaemonPulse(e, platform.PtPluginRoot)
	t.selfHeal = upsSelfHealNoop(e, platform.PtPluginRoot)

	sj, isStr := in["transcript_path"].(string)
	byID, forced := false, false
	if !isStr || sj == "" {
		if !isStr && pyx.PyTruthy(in["transcript_path"]) {
			pyx.PtQFail("transcript_path of an unusual type")
		}
		// session_jsonl falsy: quality_cache resolves the transcript by identity
		// (_current_jsonl_for_hook). The runner's recovery check then reads
		// _quality_cache_path_for(None), the legacy global cache: when that is
		// missing it forces a second recompute once per session.
		sid := ""
		switch v := in["session_id"].(type) {
		case string:
			sid = v
		case nil:
		default:
			if pyx.PyTruthy(v) {
				pyx.PtQFail("session_id of an unusual type")
			}
		}
		found, ok := quality.PfCurrentTranscript(e, sid)
		if !ok {
			return t // filepath None: both calls return None before writing anything
		}
		forced = !quality.PtQExists(filepath.Join(e.CacheDir, "quality-cache.json"))
		sj, byID = found, true
	}
	tst, err := os.Stat(sj)
	if err != nil {
		// filepath None: quality_cache returns None before it computes or
		// writes anything, and so does the recovery run that follows.
		return t
	}
	cachePath := quality.CachePathFor(e, sj)
	if forced {
		t.planBootByIdentity(in, sj, cachePath) // before the throttle: --force ignores it
	}
	cst, err := os.Stat(cachePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			pyx.PtQFail("quality cache stat error")
		}
		t.bootstrap = true // no cache yet: the 2 s bootstrap lease, then the recovery run
	} else if steerCache != "" && platform.SamePath(steerCache, cachePath) {
		// The steer's write leaves the cache seconds old and newer than the
		// transcript: quality_cache returns None.
		if tst.ModTime().After(e.Now) {
			pyx.PtQFail("transcript written while the hook runs: the throttle after the steer's write is a race")
		}
		return t
	} else {
		age := e.Now.Sub(cst.ModTime()).Seconds()
		unchanged := float64(tst.ModTime().UnixNano())/1e9 <= float64(cst.ModTime().UnixNano())/1e9
		if age < quality.PtQThrottleSeconds && unchanged {
			return t // throttled: quality_cache returns None
		}
	}
	t.plan = quality.PlanQualityCacheBody(e, sj, cachePath)
	t.msgs = quality.PlanTickMessages(e, t.plan)
	t.planWarn()
	if t.bootstrap && !byID { // by identity the recovery check reads the global cache (planned above)
		t.planBootRetry(in)
	}
	return t
}

// upsSelfHealNoop is userpromptsubmit_runner._quality_cache_self_heal: a
// plugin install (the plugin cache path, or the plugin registry naming this
// plugin) does nothing. A script install reads settings.json's
// UserPromptSubmit hooks and may run setup_quality_bar, which this port does
// not judge here: whenever settings.json exists it answers true and the run
// phase runs the self-heal (upsRunSelfHeal; the quality-cache gate's version
// of the self-heal differs, so selfHealIsNoop is not used).
func upsSelfHealNoop(e *platform.Env, pluginRoot string) (run bool) {
	resolved, err := quality.RpEvalPluginScript(pluginRoot, "measure.py") // its directory once it is gone
	if err != nil {
		pyx.PtQFail("measure.py path that Path.resolve may spell differently")
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if strings.Contains(strings.ReplaceAll(resolved, `\`, "/"), "/plugins/cache/") {
		return false
	}
	reg := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, "plugins", "installed_plugins.json"), false)
	switch reg.State {
	case platform.JsonFileOK:
		d, ok := reg.V.(pyx.JsonObj)
		if !ok {
			return false // an AttributeError the runner's try swallows
		}
		switch p := pyx.PtQGet(d, "plugins", pyx.JsonObj{}).(type) {
		case pyx.JsonObj:
			for _, kv := range p {
				if strings.Contains(pyx.PtQLower(kv.K), "token-optimizer") {
					return false
				}
			}
		case []any:
			for _, k := range p {
				s, ok := k.(string)
				if !ok {
					return false
				}
				if strings.Contains(pyx.PtQLower(s), "token-optimizer") {
					return false
				}
			}
		case string:
			// iterating a str yields single characters: no match
		default:
			return false
		}
	case platform.JsonFileBadUTF8:
		return false // UnicodeDecodeError escapes _is_plugin_installed into the runner's try
	}
	if quality.PtQExists(filepath.Join(e.ClaudeDir, "settings.json")) {
		// A script install: the run phase repeats the whole self-heal
		// (ssQualitySelfHeal, the same code as sessionstart_runner's) and may run
		// setup_quality_bar there. Its port limit is checked now.
		if strings.ContainsAny(e.ClaudeDir, "*?[") {
			pyx.PtQFail("qbar_glob_magic_in_claude_dir")
		}
		return true
	}
	return false
}

// upsRunSelfHeal is _quality_cache_self_heal for a script install
// (setup_quality_bar(quiet=True) when settings.json lacks the quality-cache
// hook). Every exception is swallowed, as in the runner.
func (t *upsTick) upsRunSelfHeal(snap string) {
	if !t.selfHeal {
		return
	}
	defer func() { _ = recover() }()
	e := t.e
	sc := &ssCtx{in: map[string]any{}, now: time.Now(), plan: hookPlan{root: platform.PtPluginRoot},
		home: e.ClaudeDir, snap: snap, env: e, stderr: io.Discard}
	ssQualitySelfHeal(sc)
}

// planWarn is the `warn and result["measured"] and _maybe_quality_warn(...)`
// branch and the state the checkpoints then run on.
func (t *upsTick) planWarn() {
	e, p := t.e, t.plan
	res := quality.PtQDeepCopy(t.msgs.Result).(pyx.JsonObj)
	written := p.Result
	if t.msgs.SecondWrite {
		written = t.msgs.Result
	}
	t.finalResult, t.finalWrite = t.msgs.Result, written
	if pyx.PtQGet(res, "measured", nil) != true {
		return
	}
	// _maybe_quality_warn(result, 70)
	score := pyx.PtQGet(res, "score", nil)
	if score == nil {
		return
	}
	sn := pyx.PtQMustNum(score)
	if pyx.GE(sn, pyx.I(upsWarnThreshold)) {
		return
	}
	warnCount := pyx.PtQMustNum(pyx.PtQGet(res, "_warn_count", int64(0)))
	lastEpoch := pyx.PtQMustNum(pyx.PtQGet(res, "_warn_last_epoch", int64(0)))
	lastBand := pyx.PtQGet(res, "_warn_last_band", nil)
	var band int64
	if sn.IsF {
		f := math.Floor(sn.F / 10)
		if f != f || f-f != 0 {
			pyx.PtQFail("band of a non-finite score")
		}
		band = int64(f)
	} else {
		band = sn.I / 10
		if sn.I%10 != 0 && sn.I < 0 {
			band--
		}
	}
	if pyx.GE(warnCount, pyx.I(quality.PtQNudgeSessionCap)) {
		return
	}
	nowF := quality.PtQEpoch(e.Now)
	if pyx.LT(pyx.SubN(pyx.Fl(nowF), lastEpoch), pyx.I(quality.PtQNudgeCooldownS)) {
		return
	}
	if lastBand != nil && pyx.GE(pyx.I(band), pyx.PtQMustNum(lastBand)) {
		return
	}
	res = quality.JsonObjSet(res, "_warn_count", pyx.AddN(warnCount, pyx.I(1)).Value())
	res = quality.JsonObjSet(res, "_warn_last_epoch", nowF)
	res = quality.JsonObjSet(res, "_warn_last_band", band)
	t.warnFired = true
	t.warnResult = res

	// context_pressure.should_inject(informational): the cache just written.
	stem := quality.PtQStemOf(p.Filepath)
	for _, r := range stem {
		if !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')) {
			pyx.PtQFail("context_pressure would read another cache file (isalnum sanitizer)")
		}
	}
	fill, st := pyx.FloatAny(quality.PtQOr(pyx.PtQGet(res, "fill_pct", int64(0)), int64(0)))
	pressure := "normal"
	if st == pyx.FloatOK {
		switch {
		case fill >= 90:
			pressure = "critical"
		case fill >= 75:
			pressure = "high"
		}
	}
	if pressure != "normal" {
		t.warnStderr = "[Token Optimizer] Suppressed quality_warning (context pressure: " + pressure + ")\n"
	} else {
		tel := quality.AbsoluteContextTokens(e, p.Qd, p.SessionID)
		sizeOK := tel != nil && tel.Tokens >= quality.PtQSizeNudgeMinTokens
		scoreText := pyx.JsonDumps(res0(res, "score"), true, false)
		switch {
		case pyx.LT(sn, pyx.I(50)) && sizeOK:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100 (critical). /clear with checkpoint.\n"
			t.warnRows = upsNudgeRows(e, p, tel, "fresh_session")
		case pyx.LT(sn, pyx.I(50)):
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100 (critical).\n"
		case sizeOK:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100. /compact.\n"
			t.warnRows = upsNudgeRows(e, p, tel, "compact_tip")
		default:
			t.warnStdout = "[Token Optimizer] Quality " + scoreText + "/100.\n"
		}
	}
	t.finalResult, t.finalWrite = res, res
}

func res0(o pyx.JsonObj, key string) any { return pyx.PtQGet(o, key, nil) }

// upsNudgeRows is nudge_followthrough.record_emitted for one kind (the model
// lookup and _init_trends_db run even when no row follows).
func upsNudgeRows(e *platform.Env, p *quality.PtQCachePlan, tel *quality.PtQAbsTokens, kind string) []quality.PtQNudgeRow {
	model := quality.ResolveSessionModel(e, p.SessionID) // its trends tier has its own except
	var tokens any
	if tel != nil {
		tokens = tel.Tokens
	}
	return quality.NudgeRows(e, p.SessionID, []string{kind}, tokens, model, p.Filepath)
}

// run is _sub_quality_cache_warn's body: its stdout, and its stderr text
// (which the runner routes to the diagnostics log).
func (t *upsTick) run(r *quality.PtRun, stderr *strings.Builder) string {
	out := t.runWarn(r, stderr)
	return out + t.runBootRetry(r, stderr)
}

// runWarn is the `quality-cache --warn` call itself.
func (t *upsTick) runWarn(r *quality.PtRun, stderr *strings.Builder) string {
	e := t.e
	e.RedactStatus = r.RedactStatus
	remaining := r.Dl.Remaining
	if t.pulse != nil {
		quality.RunDaemonPulse(e, t.pulse, remaining)
	}
	t.upsRunSelfHeal(r.Snap)
	if t.plan == nil {
		return ""
	}
	p := t.plan
	lease := t.lockLease(remaining, stderr)
	if lease == nil {
		return ""
	}
	defer lease.Release()
	if t.bootstrap && t.cacheWrittenByOther() {
		return "" // double-checked locking: another process bootstrapped it while this one waited
	}
	if !quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, p.Result) {
		return ""
	}
	for _, m := range t.msgs.Markers {
		m.Run()
	}
	if len(t.msgs.Events) > 0 {
		r.RedactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.Events {
		quality.RunCompressionEvent(e, ev)
	}
	if t.msgs.SecondWrite {
		quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, t.msgs.Result)
	}
	quality.RecordNudges(e, p.SessionID, t.msgs.Nudges)
	stderr.WriteString(t.msgs.Stderr)
	out := t.msgs.Stdout
	if t.warnFired {
		stderr.WriteString(t.warnStderr)
		out += t.warnStdout
		quality.RecordNudges(e, p.SessionID, t.warnRows)
		quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, t.warnResult)
	}
	// Progressive and milestone checkpoints, after the prints, before the
	// lease is released.
	quality.TickCheckpoints(e, p, t.finalResult, t.finalWrite, false)
	return out
}

// upsDryCheckpoints runs the checkpoint decisions without writing, so a
// capture this port cannot build hands off before anything is written.
func (t *upsTick) dryCheckpoints() {
	if t.plan != nil {
		quality.TickCheckpoints(t.e, t.plan, t.finalResult, t.finalWrite, true)
	}
}

// ---- diagnostics log (userpromptsubmit_runner._write_diagnostics) -------------------

// upsWriteDiagnostics appends text to <snapshot>/userpromptsubmit_diagnostics.log
// (rotated at 256 KB, pt_logrotate.go), failing silently.
func upsWriteDiagnostics(snap, text string) {
	if text == "" {
		return
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	path := snap + string(os.PathSeparator) + "userpromptsubmit_diagnostics.log"
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_ = platform.PtAppendLog(path, []byte(quality.PtQCRLF(text)), 0o666, upsDiagCap)
}
