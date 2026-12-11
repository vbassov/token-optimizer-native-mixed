package main

// ss_run.go: hooks/sessionstart_runner.py in Go (SessionStart).
//
// The runner (main()): read the payload once; consent gate; ONE shared 18 s
// HookDeadline; then, in this order, every subcommand under _run_safely with
// stdout (-> the envelope) and stderr (-> sessionstart_diagnostics.log) captured:
//
//	ensure-health            (always; the only one that runs without consent)
//	setup-budget observation
//	quality-cache --force
//	compact-restore --compact          (compact starts)
//	read_cache --clear-compacted       (compact and clear starts)
//	compact-restore --new-session-only (marks every start; offers on "startup")
//	codemap cleanup, codemap hint, routing-default
//
// and every stdout folded into at most one JSON envelope (ss_envelope.go).
//
// Design: the steps are Go functions wired into ssSteps (one file each,
// ss_<step>.go); a step that meets something it cannot reproduce exactly
// panics pyx.PtQFail("why"). That step (or ensure-health block) is skipped, its
// stdout dropped, and the reason logged in sessionstart-handoffs-<day>.log and
// the diagnostics log; the rest of the run goes on (isolate). Only what fails
// before the first step abandons the run.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssScriptRel = "hooks/sessionstart_runner.py"
	// measure._read_stdin_hook_input(max_bytes=1_000_000) as the runner calls it.
	ssStdinCap = 1_000_000
	ssBudgetS  = 18.0 // _RUNNER_TOTAL_BUDGET
	ssDiagCap  = 256 * 1024
	ssDiagName = "sessionstart_diagnostics.log"
)

// ssRunnerTotal is the runner's shared HookDeadline; tests raise it.
var ssRunnerTotal = ssBudgetS

func ssEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == ssScriptRel && len(scriptArgs) == 0
}

// runSessionStart is the hook for hooks/sessionstart_runner.py.
func runSessionStart(plan hookPlan, _ []string) int {
	now := time.Now()
	in := rgNativeStdin(ssStdinCap)
	if in == nil {
		return rgSkip("sessionstart", "no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.eof {
		return rgSkip("sessionstart", "stdin", now)
	}
	if ssNativeTo(in.buf, plan, now, ptTextStdout(os.Stdout), os.Stderr) {
		hookTrace("sessionstart-native")
		return 0
	}
	return rgSkip("sessionstart", platform.PtHandOffReason("plan"), now)
}

// ssNativeTo runs one payload; false = skip (nothing was printed).
func ssNativeTo(data []byte, plan hookPlan, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	var answer *ptAnswer
	var dl *quality.PtDeadline
	if !rgSafe(func() bool {
		var done bool
		answer, dl, done = ssRun(in, plan, now, stdout, stderr)
		return done
	}) {
		return false
	}
	// The deadline stays armed through deliver and the bookings that follow
	// it (as in pt_run.go and ups_run.go): a booking stuck on a busy trends.db
	// is cut off by the deadline, which exits 0 inside the hooks.json timeout.
	deliver(answer, stdout)
	cancel(dl)
	return true
}

// ssCtx is what the steps share: the payload, the clock, the capture buffers
// of the running subcommand and the runner's budget bookkeeping.
type ssCtx struct {
	in      map[string]any // the hook payload (never nil; empty = Python's {})
	now     time.Time
	plan    hookPlan
	home    string // measure.CLAUDE_DIR
	snap    string // measure.SNAPSHOT_DIR
	env     *platform.Env
	dl      *quality.PtDeadline
	stderr  io.Writer // the process's real stderr (only the deadline notice goes there)
	pending int       // _SUBCOMMANDS_PENDING
	answer  *ptAnswer // _wrapped: every subcommand's stdout, in dispatch order, printed once (pt_answer.go)
	lean    bool      // run_ensure_health's _lean (_remote_lean_profile), set by the "lean" block

	settings ssSettingsRW // settings.json read -> write hand-over (ss_settings.go)

	out strings.Builder // stdout of the running subcommand (print / redirect_stdout)
	err strings.Builder // stderr of the running subcommand
}

// Print is print(text): text and a newline on the running subcommand's stdout.
func (c *ssCtx) Print(text string) { c.out.WriteString(text + "\n") }

// Warn is sys.stderr.write(text): diagnostics, they go to the log file.
func (c *ssCtx) Warn(text string) { c.err.WriteString(text) }

// budget is _runner_budget(default, hint): the fair share (seconds) of the
// shared deadline for the subcommand starting now. hint < 0 is None.
func budget(c *ssCtx, def float64, hint int) float64 {
	if hint >= 0 {
		c.pending = hint
	}
	c.pending = max(0, c.pending-1)
	if c.dl == nil {
		return def
	}
	remaining := c.dl.Remaining()
	if remaining <= 0 {
		return 0
	}
	fair := remaining / float64(max(1, c.pending+1))
	return min(def, max(0.1, fair))
}

// source is hook_input.get("source"): present reports the key's presence.
func source(c *ssCtx) (v any, present bool) {
	v, present = c.in["source"]
	return
}

// strLower is str(x or "").strip().lower() for the payload values the port can
// read exactly: absent / null / "" / a string. Anything else is refused.
func ssSourceWord(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		if s == "" {
			return ""
		}
		s = pyx.StripSpace(s)
		if !pyx.PtASCII(s) {
			pyx.PtQFail("non-ASCII source")
		}
		return strings.ToLower(s)
	}
	pyx.PtQFail("source of an unusual type")
	return ""
}

// isCompactStart is _is_compact_start.
func isCompactStart(c *ssCtx) bool {
	if v, has := c.in["is_compact"]; has && pyx.PyTruthy(v) {
		return true
	}
	v, _ := source(c)
	return ssSourceWord(v) == "compact"
}

// isContextReset is _is_context_reset_start.
func isContextReset(c *ssCtx) bool {
	if isCompactStart(c) {
		return true
	}
	v, _ := source(c)
	return ssSourceWord(v) == "clear"
}

// ssStep is one subcommand: it prints to c.out and writes diagnostics to c.err.
// A step it cannot reproduce exactly calls pyx.PtQFail (the step is skipped).
type ssStep func(c *ssCtx)

// isolate is _run_safely / a block's own try-except: a panic out of fn drops
// what fn printed, logs why and lets the run go on.
func isolate(c *ssCtx, name string, fn ssStep) {
	printed := c.out.String()
	booked := 0
	if c.answer != nil {
		booked = mark(c.answer)
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		why := fmt.Sprint(r)
		if u, ok := r.(pyx.PtQUnsure); ok {
			why = u.Why
		}
		c.out.Reset()
		c.out.WriteString(printed)
		if c.answer != nil {
			drop(c.answer, booked) // what fn booked goes with what it printed
		}
		c.Warn("[Token Optimizer] skipped " + name + ": " + why + "\n")
		platform.RgRecordHandOff("sessionstart", "skip_"+quality.PtQWhyCode(name)+":"+quality.PtQWhyCode(why), c.now)
		platform.PtWhy = ""
	}()
	fn(c)
}

// capture is _capture(name, fn): run fn with its stdout and stderr captured,
// then keep the stdout for the envelope and the stderr for the log.
func capture(c *ssCtx, name string, fn ssStep) {
	c.out.Reset()
	c.err.Reset()
	start(c.answer)
	isolate(c, name, fn)
	ptAnswerFinish(c.answer, c.out.String())
	if s := c.err.String(); s != "" {
		ssWriteDiagnostics(c.snap, "--- "+name+" ---\n"+s)
	}
}

// ssRun is main(): the answer to print (ok=false: skip). stdout is for the
// deadline's late answer only; the caller delivers the answer on time and
// then cancels dl, which ssRun leaves armed when ok.
func ssRun(in map[string]any, plan hookPlan, now time.Time, stdout, stderr io.Writer) (answer *ptAnswer, dl *quality.PtDeadline, ok bool) {
	defer func() {
		if !ok && dl != nil {
			cancel(dl) // a skip (or a panic) prints nothing: no late answer either
			dl = nil
		}
	}()
	defer func() { ptHeld = nil }()
	if err := platform.CatchSkip(func() { answer, dl, ok = ssRunBody(in, plan, now, stdout, stderr, &dl) }); err != nil {
		platform.PtHandOff(quality.PtQWhyCode(platform.SkipWhy(err)))
		return nil, dl, false
	}
	return answer, dl, ok
}

// ssRunBody is ssRun without the skip handling. It sets *dlOut as soon as the
// deadline is armed, so a skip after that still cancels it.
func ssRunBody(in map[string]any, plan hookPlan, now time.Time, stdout, stderr io.Writer, dlOut **quality.PtDeadline) (*ptAnswer, *quality.PtDeadline, bool) {
	if !ssEnabled() {
		platform.PtHandOff("not_ready")
		return nil, nil, false
	}
	allowed, sure := checkConsent()
	if !sure {
		platform.PtHandOff("consent")
		return nil, nil, false
	}
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local") // Cowork, cloud: other homes and paths
		return nil, nil, false
	}
	e, live := quality.PtQualityEnvLive(now)
	if !live {
		platform.PtHandOff("env")
		return nil, nil, false
	}
	snap, found := platform.PtSnapshotDir()
	if !found {
		platform.PtHandOff("snap_dir")
		return nil, nil, false
	}
	c := &ssCtx{in: in, now: now, plan: plan, home: e.ClaudeDir, snap: snap, env: e, stderr: stderr}
	isCompact, isReset := isCompactStart(c), isContextReset(c)
	redact.RdCustomReset() // one process = one run in Python

	c.answer = newPtAnswer(ssEnvelope)
	c.dl = startPtAnswerDeadline(hookBudgetAfterStart(ssRunnerTotal), stderr, c.answer, stdout)
	*dlOut = c.dl // cancelled by the caller after deliver, or by ssRun's defer on a skip

	if !allowed {
		// Bootstrap only: ensure-health writes the consent flags.
		budget(c, 8, 1)
		capture(c, "ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
		return c.answer, c.dl, true
	}

	pending := 3
	if isReset {
		pending++
	}
	if isCompact {
		pending++
	}
	budget(c, 8, pending)

	capture(c, "ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
	capture(c, "setup-budget-observation", ssRequire("setup-budget-observation", ssStepObserveBudget))
	capture(c, "quality-cache --force", ssRequire("quality-cache --force", ssStepQualityForce))
	if isCompact {
		capture(c, "compact-restore --compact", ssRequire("compact-restore --compact", ssStepCompactRestore))
	}
	if isReset {
		capture(c, "read_cache --clear-compacted", ssRequire("read_cache --clear-compacted", ssStepClearCompacted))
	}
	capture(c, "compact-restore --new-session-only", ssRequire("compact-restore --new-session-only", ssStepNewSession))
	capture(c, "codemap cleanup", ssRequire("codemap cleanup", ssStepCodemapCleanup))
	capture(c, "codemap hint", ssRequire("codemap hint", ssStepCodemapHint))
	capture(c, "routing-default", ssRequire("routing-default", ssStepRoutingDefault))
	return c.answer, c.dl, true
}

// ssEnabled: the native run is on (ssReady).
func ssEnabled() bool {
	return ssReady
}

// ssRequire turns a step that is not ported yet into a skip.
func ssRequire(name string, fn ssStep) ssStep {
	if fn != nil {
		return fn
	}
	return func(*ssCtx) { pyx.PtQFail("step_unported_" + strings.NewReplacer(" ", "_", "-", "_").Replace(name)) }
}

// The steps. Each ss_<step>.go assigns its own in an init() (or here, once
// written); nil = not ported = hand-off.
var (
	ssStepEnsureHealth   ssStep // measure._ensure_health_daemon_revive_first + run_ensure_health
	ssStepObserveBudget  ssStep // setup_budget_monitor.observe_hook
	ssStepQualityForce   ssStep // daemon pulse, settings self-heal, quality_cache(force=True)
	ssStepCompactRestore ssStep // compact_restore(is_compact=True)
	ssStepClearCompacted ssStep // _clear_resume_dedup_markers + read_cache.handle_clear_compacted
	ssStepNewSession     ssStep // marker + compact_restore(new_session_only=True)
	ssStepCodemapCleanup ssStep // codemap_hint.cleanup_old_indexes_daily
	ssStepCodemapHint    ssStep // codemap_hint.session_text
	ssStepRoutingDefault ssStep // routing_default.session_start
	ssReady              = true
)

// ---- diagnostics log (sessionstart_runner._write_diagnostics) ----------------------------

// ssWriteDiagnostics appends text to <snapshot>/sessionstart_diagnostics.log
// (rotated at 256 KB), failing silently.
func ssWriteDiagnostics(snap, text string) {
	if text == "" || snap == "" {
		return
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	// Rotated to .1 at the cap (pt_logrotate.go), no longer cut in place.
	_ = platform.PtAppendLog(filepath.Join(snap, ssDiagName), []byte(quality.PtQCRLF(text)), 0o666, ssDiagCap)
}

// ---- once-per-session markers -----------------------------------------------------------

// markRan is measure._mark_ran_this_session(tag, sid): refresh the marker
// WITHOUT checking it. sid is the payload's value (any type); the port
// reproduces the string / absent cases.
func markRan(c *ssCtx, tag string, sid any) {
	var s string
	switch v := sid.(type) {
	case nil:
		return
	case string:
		s = v
	default:
		pyx.PtQFail("session_id of an unusual type")
	}
	p, ok := quality.OnceMarker(c.env, tag, s)
	if !ok {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	_ = os.WriteFile(p, []byte(`{"ts": `+pyx.Itoa64(time.Now().UnixMilli())+`}`), 0o666)
}
