package main

// pc_post.go: `measure.py quality-cache --force --quiet` as the PostCompact
// hook runs it (cli.py quality-cache branch, quality_archive.quality_cache with
// force=True and post_compact = payload hook_event_name == "PostCompact").
//
// It is the same recompute the PostToolUse and UserPromptSubmit ticks do
// (pt_quality_*.go), with what the compaction adds:
//
//   - no throttle (force): the cache is rewritten whatever its age; a missing
//     cache is bootstrapped under the 2 s lease, and a cache another process
//     wrote while this one waited for the lease is left alone;
//   - the lease is taken with reclaim_released: a lease another hook released a
//     moment ago does not turn this refresh away;
//   - the compaction is counted: _settled_compactions adds one unless the
//     transcript's newest compact_boundary row is already under 120 s old
//     (_recent_compact_boundary), and the unmeasured branch adds one unless a
//     bump was recorded in the last 60 s; a bump stamps _compact_bumped_at;
//   - the nudge follow-through: a nudge that preceded the compaction and was
//     followed by a fill drop over 5 points within 10 minutes credits the
//     recovered tokens as a "quality_nudge" compression event, once.
//
// What does not run here: --warn, --throttle-only (and so the tripwire), the
// SessionStart JSON envelope (a SessionStart payload goes to Python).

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	pcCompactTailBytes = 4 << 20 // _COMPACT_TAIL_BYTES
	pcBoundaryFreshS   = 120     // _COMPACT_BOUNDARY_FRESH_S
	pcFollowWindowS    = 600     // _NUDGE_FOLLOWTHROUGH_WINDOW_SECONDS
	pcFollowMinDropPct = 5
)

// pcFollow is the decided nudge follow-through.
type pcFollow struct {
	result    pyx.JsonObj      // the result with the fire state consumed (what the cache gets)
	candidate bool             // fill_delta > 5 and within the window (the credit still checks already_credited)
	event     *ptQPlannedEvent // the credit, planned (candidate only)

	initRaised bool // _checkpoint_restore_credited_recently's _init_trends_db raises: not credited
}

type pcPost struct {
	e         *platform.Env
	pulse     *ptQPulse
	plan      *ptQCachePlan
	post      bool // post_compact
	bootstrap bool // no cache file yet
	msgs      ptQTickMessages
	follow    *pcFollow

	finalResult pyx.JsonObj // what the checkpoints see as `result`
	finalWrite  pyx.JsonObj // the cache file's content when they run
}

// pcPostNativeTo answers a PostCompact payload (true) or hands it off (false,
// nothing written).
func pcPostNativeTo(in map[string]any, now time.Time, stdout, stderr io.Writer) bool {
	t := pcPlanPost(in, now)
	if t == nil {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		t.execute(stdout, stderr)
	}()
	return true
}

// pcPlanPost decides; nil means "hand off" (pyx.PtQFail panics are recovered by
// pcNativeTo).
func pcPlanPost(in map[string]any, now time.Time) *pcPost {
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local") // Cowork, cloud: another cache dir
		return nil
	}
	e, ok := ptQualityEnvLive(now)
	if !ok {
		platform.PtHandOff("env")
		return nil
	}
	ev, exact := pyx.StrOrEmpty(in, "hook_event_name")
	if !exact {
		platform.PtHandOff("event")
		return nil
	}
	if pyx.StripSpace(ev) == "SessionStart" {
		platform.PtHandOff("session_start") // _run_hook_emitting_json
		return nil
	}
	t := &pcPost{e: e}
	if s, isStr := in["hook_event_name"].(string); isStr && s == "PostCompact" {
		t.post = true
	}
	t.pulse = planDaemonPulse(e, platform.PtPluginRoot)
	upsSelfHealNoop(e, platform.PtPluginRoot)

	sj, isStr := in["transcript_path"].(string)
	if !isStr && pyx.PyTruthy(in["transcript_path"]) {
		pyx.PtQFail("transcript_path of an unusual type")
	}
	if sj == "" {
		sid, _ := pcCaptureText(in, "session_id")
		sj, _ = pfCurrentTranscript(e, sid)
	}
	if sj == "" || !ptQExists(sj) {
		return t // filepath None: quality_cache computes and writes nothing
	}
	cachePath := cachePathFor(e, sj)
	if _, err := os.Stat(cachePath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			pyx.PtQFail("quality cache stat error")
		}
		t.bootstrap = true
	}
	t.plan = planQualityCacheBodyOpts(e, sj, cachePath, t.post)
	t.msgs = planTickMessages(e, t.plan)
	t.planFollow()
	tickCheckpoints(e, t.plan, t.finalResult, t.finalWrite, true) // a capture this port cannot build hands off now
	return t
}

// planFollow is the `if force and result.get("fill_pct", 0) > 0` block of
// quality_cache: its decision, the consumed result and the credit event.
func (t *pcPost) planFollow() {
	e, p := t.e, t.plan
	result := t.msgs.result
	written := p.result
	if t.msgs.secondWrite {
		written = t.msgs.result
	}
	t.finalResult, t.finalWrite = result, written

	curN := pyx.PtQMustNum(pyx.PtQGet(result, "fill_pct", int64(0)))
	if !pyx.GT(curN, pyx.I(0)) {
		return
	}
	// The try body: a corrupt cache value raises there and Python carries on
	// without consuming anything; this port hands such a value off instead.
	nf := pyx.PtQGet(result, "_nudge_fill_pct_at_fire", nil)
	if !pyx.PtQTruthy(nf) {
		nf = pyx.PtQGet(p.prev, "_nudge_fill_pct_at_fire", int64(0))
	}
	if _, isBool := nf.(bool); isBool {
		pyx.PtQFail("bool nudge fill")
	}
	nfN := pyx.PtQMustNum(nf)
	if !pyx.GT(nfN, pyx.I(0)) {
		return
	}
	cur := pyx.PtQGet(result, "fill_pct", nil)
	delta := pyx.SubN(nfN, curN)
	fe := pyx.PtQGet(result, "_nudge_fire_epoch", nil)
	if !pyx.PtQTruthy(fe) {
		fe = pyx.PtQGet(p.prev, "_nudge_fire_epoch", int64(0))
	}
	within := false
	if pyx.PtQTruthy(fe) {
		within = pyx.LE(pyx.SubN(pyx.Fl(ptQEpoch(e.Now)), pyx.PtQMustNum(fe)), pyx.I(pcFollowWindowS))
	}
	// _checkpoint_restore_credited_recently opens trends.db through
	// _init_trends_db; when that raises, its except (sqlite3.Error, OSError)
	// answers False.
	initRaised := false
	if path, ok := e.TrendsDB(); ok && ptQExists(path) {
		initRaised = !store.TrendsReadyOr(e, "_init_trends_db would migrate trends.db", store.TrendsSQLite|store.TrendsOSError)
	}
	f := &pcFollow{candidate: pyx.GT(delta, pyx.I(pcFollowMinDropPct)) && within, initRaised: initRaised}
	f.result = ptQPyObjDel(ptQPyObjDel(result, "_nudge_fill_pct_at_fire"), "_nudge_fire_epoch")
	if f.candidate {
		window, _ := detectContextWindow(e)
		recovered := ptQIntTrunc(pyx.DivN(pyx.MulN(pyx.I(window), delta), pyx.I(100)))
		f.event = planCompressionEvent(e, ptQCompressionEvent{
			feature:        "quality_nudge",
			originalText:   strings.Repeat(" ", int(max(0, recovered)*4)),
			compressedText: "nudge_followthrough:fill=" + pyx.PtQStr(nf) + "->" + pyx.PtQStr(cur),
			sessionID:      p.sessionID,
			detail: "estimated_recovery: fill " + pyx.PtQStr(nf) + "%->" + pyx.PtQStr(cur) + "% = " +
				pyx.Itoa64(recovered) + " tokens on " + pyx.Itoa64(window) + " context",
			verified: true,
			tier:     "estimated",
		})
	}
	t.follow = f
	t.finalResult, t.finalWrite = f.result, f.result
}

// execute runs the plan with the hook's 8 s budget (_install_hook_budget(8)).
func (t *pcPost) execute(stdout, stderr io.Writer) {
	redact.RdCustomReset() // one process = one run in Python
	r := &ptRun{stdout: stdout, stderr: stderr}
	dl := startPtDeadline(pcPostBudgetS, stderr)
	r.dl = dl
	defer cancel(dl)
	t.run(r, stdout, stderr)
}

func (t *pcPost) run(r *ptRun, stdout, stderr io.Writer) {
	e, p := t.e, t.plan
	e.RedactStatus = r.redactStatus
	remaining := r.dl.remaining
	if t.pulse != nil {
		runDaemonPulse(e, t.pulse, remaining)
	}
	if p == nil {
		return
	}
	lease := t.lock(remaining, stderr)
	if lease == nil {
		return
	}
	defer lease.Release()
	// Double-checked locking: a bootstrap that waited for the lease finds the
	// cache another process just wrote.
	if t.bootstrap && ptQExists(p.cachePath) && len(ptQReadQualityCache(p.cachePath)) > 0 {
		return
	}
	if !ptQWriteQualityCache(e.CacheDir, p.cachePath, p.markerPath, p.result) {
		return
	}
	for _, m := range t.msgs.markers {
		m.run()
	}
	if len(t.msgs.events) > 0 {
		r.redactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.events {
		runCompressionEvent(e, ev)
	}
	if t.msgs.secondWrite {
		ptQWriteQualityCache(e.CacheDir, p.cachePath, p.markerPath, t.msgs.result)
	}
	recordNudges(e, p.sessionID, t.msgs.nudges)
	if t.msgs.stderr != "" {
		_, _ = io.WriteString(stderr, t.msgs.stderr)
	}
	_, _ = io.WriteString(stdout, t.msgs.stdout)
	t.runFollow(r)
	tickCheckpoints(e, p, t.finalResult, t.finalWrite, false)
}

// runFollow consumes the nudge fire state and credits the recovery.
func (t *pcPost) runFollow(r *ptRun) {
	f := t.follow
	if f == nil {
		return
	}
	e, p := t.e, t.plan
	credited := false
	if f.candidate && !f.initRaised {
		credited = checkpointRestoreCreditedRecently(e, p.sessionID)
	}
	consumed := ptQWriteQualityCache(e.CacheDir, p.cachePath, p.markerPath, f.result)
	if f.candidate && !credited && consumed {
		r.redactStatus()
		runCompressionEvent(e, f.event)
	}
}

// checkpointRestoreCreditedRecently is quality_archive._checkpoint_restore_credited_recently.
func checkpointRestoreCreditedRecently(e *platform.Env, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	path, ok := e.TrendsDB()
	if !ok || !ptQExists(path) {
		return false
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		return false
	}
	defer db.Close()
	cutoff := pyx.PtPyNowISO(time.Now().Add(-pcFollowWindowS * time.Second))
	row, err := db.QueryRow("SELECT 1 FROM savings_events WHERE event_type='checkpoint_restore' "+
		"AND session_id = ? AND timestamp >= ? AND tokens_saved > 0 LIMIT 1", sessionID, cutoff)
	return err == nil && row != nil
}

// lock is _acquire_quality_lock for quality_cache: the 2 s bootstrap lease or
// the short refresh lease, taken with reclaim_released for a PostCompact.
func (t *pcPost) lock(remaining func() float64, stderr io.Writer) *platform.PtLease {
	e, p := t.e, t.plan
	name, timeout := "TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT", 0.15
	if t.bootstrap {
		name, timeout = "TOKEN_OPTIMIZER_QUALITY_BOOTSTRAP_LOCK_TIMEOUT", 2.0
	}
	if raw, set := e.Getenv(name); set && pyx.StripSpace(raw) != "" {
		f, valid, sure := pyx.ParseFloatStr(pyx.StripSpace(raw))
		if !sure || !valid {
			pyx.PtQFail(name + " that float() refuses (Python warns on stderr)")
		}
		timeout = f
	}
	l := platform.NewPtLeaseOS(p.leasePath, max(0, timeout), true)
	l.ReclaimReleased = t.post
	l.Deadline = platform.PtLeaseDeadline(remaining)
	if l.Acquire() {
		return l
	}
	stem := platform.PathStem(p.cachePath)
	if n := pyx.RuneLen(stem); n > 8 {
		stem = pyx.RuneSliceFrom(stem, n-8)
	}
	var b strings.Builder
	for _, r := range stem {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			b.WriteRune(r)
		}
	}
	what := "served stale score"
	if t.bootstrap {
		what = "bootstrap skipped (no cache written)"
	}
	_, _ = io.WriteString(stderr, "[Token Optimizer] quality-cache: lease busy, "+what+" for session ..."+b.String()+"\n")
	return nil
}

// recentCompactBoundary is quality_archive._recent_compact_boundary(path): the
// transcript's newest compact_boundary row is under 120 s old, so the
// compaction PostCompact reports is already in the parse.
func recentCompactBoundary(e *platform.Env, path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	if _, err := f.Seek(max(0, size-pcCompactTailBytes), io.SeekStart); err != nil {
		return false
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	mark := []byte("compact_boundary")
	var row pyx.JsonObj
	found := false
	for i := bytes.LastIndex(tail, mark); i >= 0; {
		start := bytes.LastIndexByte(tail[:i], '\n') + 1
		end := len(tail)
		if j := bytes.IndexByte(tail[i:], '\n'); j >= 0 {
			end = i + j
		}
		if r, ok := pcBoundaryRow(tail[start:end]); ok {
			row, found = r, true
			break
		}
		i = bytes.LastIndex(tail[:start], mark)
	}
	if !found {
		return false
	}
	ts := keepwarmEpoch(e, pyx.PtQGet(row, "timestamp", nil))
	if ts == nil {
		return false
	}
	age := ptQEpoch(e.Now) - *ts
	return 0 <= age && age <= pcBoundaryFreshS
}

// pcBoundaryRow is json.loads(line) being a system compact_boundary row.
func pcBoundaryRow(line []byte) (pyx.JsonObj, bool) {
	line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) // json.loads(bytes) detects utf-8-sig
	if !utf8.Valid(line) {
		return nil, false // json.loads(bytes) raises UnicodeDecodeError: row = None
	}
	v, err := pyx.JsonLoads(string(line))
	if err != nil {
		return nil, false
	}
	o, isObj := v.(pyx.JsonObj)
	if !isObj {
		return nil, false
	}
	if pyx.PtQGet(o, "type", nil) == "system" && pyx.PtQGet(o, "subtype", nil) == "compact_boundary" {
		return o, true
	}
	return nil, false
}
