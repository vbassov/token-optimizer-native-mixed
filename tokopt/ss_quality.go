package main

// ss_quality.go: the "quality-cache --force --quiet --once-mark" subcommand of
// the SessionStart runner (hooks/sessionstart_runner.py
// _sub_quality_cache_force):
//
//  1. _runner_budget(8): under 0.1 s nothing runs,
//  2. measure._daemon_midsession_pulse() (pt_quality_daemon_windows.go),
//  3. the settings self-heal (ssQualitySelfHeal, ss_plugin.go),
//  4. quality_cache(throttle_seconds=120, warn_threshold=70, quiet=True,
//     session_jsonl=transcript_path, force=True, pure_time_throttle=False,
//     session_id=session_id, warn=False)
//     (skills/token-optimizer/scripts/_measure/quality_archive.py 5188-5594),
//  5. _mark_ran_this_session("quality-cache-force", session_id) when it
//     returned a score.
//
// The quality tick engine (pt_quality_*.go) does the recompute, the cache
// writes, the messages and the checkpoints. This file adds what force=True
// changes: no throttle, the bootstrap lease (2 s) with its double-check when
// the cache does not exist yet, and the nudge follow-through block (5527-5574)
// that consumes a nudge's fire-state and may credit a compression event.
//
// quality_cache is planned (read-only, every hand-off decided) after the pulse
// and the self-heal, in Python's order; both are idempotent, so a hand-off
// after them is safe (the pulse stamps its probe time, a healed settings.json
// is not healed again).

import (
	"bytes"
	"errors"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssQBootstrapLockS       = 2.0 // TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT default
	ssQFollowthroughWindowS = 600 // measure._NUDGE_FOLLOWTHROUGH_WINDOW_SECONDS
	ssQMaxOriginalChars     = 64 << 20
)

// ssQSelfHeal is the settings self-heal step (a var so tests can replace it).
var ssQSelfHeal = func(c *ssCtx) { ssQualitySelfHeal(c) }

func init() { ssStepQualityForce = ssQualityForce }

// ssQualityForce is _sub_quality_cache_force.
func ssQualityForce(c *ssCtx) {
	if budget(c, 8, -1) < 0.1 {
		return
	}
	sid := c.in["session_id"]
	switch sid.(type) {
	case nil, string:
	default:
		// _mark_ran_this_session of a non-str id: refused before anything runs
		pyx.PtQFail("session_id of an unusual type")
	}
	sj := ssQTranscript(c.in)
	ssQRedactOnce(c.env)
	// time.time() as this subcommand starts (ensure-health ran before it):
	// the cache timestamp and every age the plan compares use it.
	ev := *c.env
	ev.Now = time.Now()
	e := &ev
	remaining := ssQRemaining(c)

	// measure._daemon_midsession_pulse() (its exceptions are swallowed; what
	// the plan cannot judge hands off).
	if pulse := quality.PlanDaemonPulse(e, c.plan.root); pulse != nil {
		quality.RunDaemonPulse(e, pulse, remaining)
	}
	ssQSelfHeal(c)

	t := ssPlanQualityForce(e, sj)
	if t == nil {
		return // filepath None: quality_cache returns None
	}
	if t.run(c, remaining) {
		markRan(c, "quality-cache-force", sid)
	}
}

// ssQTranscript is session_jsonl = hook_input.get("transcript_path") for the
// values the port reads exactly: a non-empty str.
func ssQTranscript(in map[string]any) string {
	switch v := in["transcript_path"].(type) {
	case nil:
		pyx.PtQFail("no transcript_path: quality_cache would search the session jsonl by id")
	case string:
		if v == "" {
			pyx.PtQFail("no transcript_path: quality_cache would search the session jsonl by id")
		}
		return v
	case bool:
		if !v {
			pyx.PtQFail("no transcript_path: quality_cache would search the session jsonl by id")
		}
	}
	pyx.PtQFail("transcript_path that is not a str")
	return ""
}

// ssQRemaining is the runner deadline's remaining() (nil: no deadline).
func ssQRemaining(c *ssCtx) func() float64 {
	if c.dl == nil {
		return nil
	}
	return c.dl.Remaining
}

// ssQRedactOnce: the first redaction of the process writes the redaction
// status file (credential_patterns._custom_state), once per run.
func ssQRedactOnce(e *platform.Env) {
	if e.RedactStatus != nil {
		return
	}
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteRedactStatus(time.Now()) }) }
}

// ssQForce is quality_cache(force=True, quiet=True, warn=False), planned.
type ssQForce struct {
	e         *platform.Env
	plan      *quality.PtQCachePlan
	bootstrap bool    // the cache did not exist: 2 s lease and the double-check
	lockWait  float64 // the bootstrap lease's acquire_timeout
	msgs      quality.PtQTickMessages
	sj        string
	seen      []byte // the cache file the plan was made from

	// The follow-through block (force and fill_pct > 0).
	ftRun    bool                     // the fire-state is popped and the cache written ("consume")
	ftResult pyx.JsonObj              // result after the pops
	ftEvent  *quality.PtQPlannedEvent // the quality_nudge credit (nil: none)

	finalResult pyx.JsonObj // what the checkpoints see as `result`
	finalWrite  pyx.JsonObj // the cache file's content when they run
}

// ssPlanQualityForce plans quality_cache(force=True) for transcript sj; nil
// when it returns None before the lease (the transcript does not exist).
func ssPlanQualityForce(e *platform.Env, sj string) *ssQForce {
	if !quality.PtQExists(sj) {
		return nil
	}
	cachePath := quality.CachePathFor(e, sj)
	bootstrap := false
	if _, err := os.Stat(cachePath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			pyx.PtQFail("quality cache stat error")
		}
		bootstrap = true
	}
	t := &ssQForce{e: e, bootstrap: bootstrap, sj: sj}
	t.seen, _ = os.ReadFile(cachePath) // before the body reads it: a write in between replans
	if bootstrap {
		t.lockWait = ssQFloatEnv(e, "TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", ssQBootstrapLockS)
	}
	t.plan = quality.PlanQualityCacheBody(e, sj, cachePath)
	t.msgs = quality.PlanTickMessages(e, t.plan)
	t.planFollowthrough()
	// The checkpoints decide (and hand off) before anything is written.
	quality.TickCheckpoints(e, t.plan, t.finalResult, t.finalWrite, true)
	return t
}

// ssQFloatEnv is quality_archive._float_env(key, default): the stderr warning
// of an invalid value is left out (it only reaches the diagnostics log). A
// value that is not a plain finite number keeps the default.
func ssQFloatEnv(e *platform.Env, key string, def float64) float64 {
	raw, _ := e.Getenv(key)
	raw = pyx.StripSpace(raw)
	if raw == "" {
		return def
	}
	f, valid, sure := pyx.ParseFloatStr(raw)
	if !valid || !sure || math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}

// planFollowthrough is the `if force and result.get("fill_pct", 0) > 0`
// block. Any exception inside its try is swallowed by Python, so a value that
// would raise there ends the block with no effect.
func (t *ssQForce) planFollowthrough() {
	e, p := t.e, t.plan
	res := quality.PtQDeepCopy(t.msgs.Result).(pyx.JsonObj)
	written := p.Result
	if t.msgs.SecondWrite {
		written = t.msgs.Result
	}
	t.finalResult, t.finalWrite = res, written

	// Outside the try: a non-number fill_pct raises out of quality_cache.
	fill := pyx.PtQMustNum(pyx.PtQGet(res, "fill_pct", int64(0)))
	if !pyx.GT(fill, pyx.I(0)) {
		return
	}
	nudgeFill := pyx.PtQGet(res, "_nudge_fill_pct_at_fire", nil)
	if !pyx.PtQTruthy(nudgeFill) {
		nudgeFill = pyx.PtQGet(p.Prev, "_nudge_fill_pct_at_fire", int64(0))
	}
	nf, isNum := pyx.PtQNumOf(nudgeFill)
	if !isNum || !pyx.GT(nf, pyx.I(0)) {
		return // TypeError (swallowed) or no nudge fired
	}
	currentFill := pyx.PtQGet(res, "fill_pct", nil)
	delta := pyx.SubN(nf, fill)
	fireEpoch := pyx.PtQGet(res, "_nudge_fire_epoch", nil)
	if !pyx.PtQTruthy(fireEpoch) {
		fireEpoch = pyx.PtQGet(p.Prev, "_nudge_fire_epoch", int64(0))
	}
	within := false
	if pyx.PtQTruthy(fireEpoch) {
		fe, ok := pyx.PtQNumOf(fireEpoch)
		if !ok {
			return // time.time() - fire_epoch raises TypeError
		}
		within = pyx.LE(pyx.SubN(pyx.Fl(quality.PtQEpoch(e.Now)), fe), pyx.I(ssQFollowthroughWindowS))
	}
	credited := ssCheckpointRestoreCredited(e, p.SessionID)
	shouldCredit := pyx.GT(delta, pyx.I(5)) && within && !credited

	res = quality.PtQPyObjDel(res, "_nudge_fill_pct_at_fire")
	res = quality.PtQPyObjDel(res, "_nudge_fire_epoch")
	t.ftRun, t.ftResult = true, res
	t.finalResult, t.finalWrite = res, res // the consume write is assumed to work here
	if !shouldCredit {
		return
	}
	contextSize, _ := quality.DetectContextWindow(e)
	tf := pyx.DivN(pyx.MulN(pyx.I(contextSize), delta), pyx.I(100)).Float()
	if math.IsNaN(tf) || math.IsInf(tf, 0) {
		return // int() raises: swallowed after the consume write
	}
	if math.Abs(tf) >= 9.2e18 {
		pyx.PtQFail("follow-through estimate beyond int64")
	}
	tokens := pyx.TruncInt(tf)
	if tokens*4 > ssQMaxOriginalChars {
		pyx.PtQFail("follow-through estimate too large to build")
	}
	nfs, cfs := ssQNumStr(nudgeFill), ssQNumStr(currentFill)
	t.ftEvent = quality.PlanCompressionEvent(e, quality.PtQCompressionEvent{
		Feature:        "quality_nudge",
		OriginalText:   strings.Repeat(" ", int(max(0, tokens*4))),
		CompressedText: "nudge_followthrough:fill=" + nfs + "->" + cfs,
		SessionID:      p.SessionID,
		Detail: "estimated_recovery: fill " + nfs + "%->" + cfs + "% = " + pyx.Itoa64(tokens) +
			" tokens on " + pyx.Itoa64(contextSize) + " context",
		Verified: true,
		Tier:     "estimated",
	})
}

// ssQNumStr is str(v) (an f-string field) for a value pyx.PtQNumOf accepts.
func ssQNumStr(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "True"
		}
		return "False"
	}
	n := pyx.PtQMustNum(v)
	if n.IsF {
		return pyx.FloatStr(n.F)
	}
	return pyx.Itoa64(n.I)
}

// ssCheckpointRestoreCredited is _checkpoint_restore_credited_recently(sid)
// with the facade's 600 s window.
func ssCheckpointRestoreCredited(e *platform.Env, sid string) bool {
	if sid == "" {
		return false
	}
	path, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	}
	if !quality.PtQExists(path) {
		return false
	}
	if !store.TrendsReadyOr(e, "_checkpoint_restore_credited_recently would run _init_trends_db on an unmigrated trends.db",
		store.TrendsSQLite|store.TrendsOSError) {
		return false // except (sqlite3.Error, OSError): return False
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		return false // sqlite3.Error / OSError
	}
	defer db.Close()
	cutoff := pyx.PtPyNowISO(e.Now.Local().Add(-ssQFollowthroughWindowS * time.Second))
	row, err := db.QueryRow("SELECT 1 FROM savings_events WHERE event_type='checkpoint_restore' "+
		"AND session_id = ? AND timestamp >= ? AND tokens_saved > 0 LIMIT 1", sid, cutoff)
	return err == nil && row != nil
}

// lock is _acquire_quality_lock with the timeout Python picks: the 2 s
// bootstrap lease, or the 0.15 s refresh lease (quality.PtQCachePlan.lock). nil:
// busy, with Python's stderr breadcrumb.
func (t *ssQForce) lock(remaining func() float64, warn func(string)) *platform.PtLease {
	p := t.plan
	if !t.bootstrap {
		return p.Lock(t.e, remaining, warn)
	}
	l := platform.NewPtLeaseOS(p.LeasePath, max(0, t.lockWait), true)
	l.Deadline = platform.PtLeaseDeadline(remaining)
	if l.Acquire() {
		return l
	}
	warn("[Token Optimizer] quality-cache: lease busy, bootstrap skipped (no cache written) for session ..." +
		ssQStemTail(p.CachePath) + "\n")
	return nil
}

// ssQStemTail is re.sub(r'[^0-9A-Za-z-]', ”, Path(cache_path).stem[-8:]).
func ssQStemTail(cachePath string) string {
	stem := platform.PathStem(cachePath)
	if n := pyx.RuneLen(stem); n > 8 {
		stem = pyx.RuneSliceFrom(stem, n-8)
	}
	var b strings.Builder
	for _, r := range stem {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// run does the writes; true when quality_cache returns a score.
func (t *ssQForce) run(c *ssCtx, remaining func() float64) bool {
	e, p := t.e, t.plan
	lease := t.lock(remaining, c.Warn)
	if lease == nil {
		return false // quiet: None
	}
	defer lease.Release()
	// quality_cache reads the old cache only under the lease. If the file
	// changed since the plan (PostCompact's forced run), plan again so its
	// bump is kept and its nudge is not credited twice.
	if !t.bootstrap {
		if cur, _ := os.ReadFile(p.CachePath); !bytes.Equal(cur, t.seen) {
			if t = ssPlanQualityForce(e, t.sj); t == nil {
				return false
			}
			p = t.plan
		}
	}
	if t.bootstrap && quality.PtQExists(p.CachePath) {
		// Double-checked locking: another process bootstrapped the cache
		// while this one waited; quiet returns None.
		f := platform.PtQReadJSON(p.CachePath, false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			pyx.PtQFail("quality cache that is not UTF-8") // UnicodeDecodeError escapes quality_cache
		case platform.JsonFileOK:
			if pyx.PtQTruthy(f.V) {
				return false
			}
		}
	}
	if !quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, p.Result) {
		return false
	}
	for _, m := range t.msgs.Markers {
		m.Run()
	}
	if len(t.msgs.Events) > 0 {
		e.RedactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.Events {
		quality.RunCompressionEvent(e, ev)
	}
	if t.msgs.SecondWrite {
		quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, t.msgs.Result)
	}
	quality.RecordNudges(e, p.SessionID, t.msgs.Nudges)
	c.Warn(t.msgs.Stderr)
	c.out.WriteString(t.msgs.Stdout)

	finalResult, finalWrite := t.finalResult, t.finalWrite
	if t.ftRun {
		if !quality.PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, t.ftResult) {
			// The file still holds the previous write.
			finalWrite = p.Result
			if t.msgs.SecondWrite {
				finalWrite = t.msgs.Result
			}
		} else if t.ftEvent != nil {
			e.RedactStatus()
			quality.RunCompressionEvent(e, t.ftEvent)
		}
	}
	// Progressive and quality/milestone checkpoints, before the lease is released.
	quality.TickCheckpoints(e, p, finalResult, finalWrite, false)
	return true
}
