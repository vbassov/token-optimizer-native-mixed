package sessionstart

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/prompt"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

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

func SsEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == ssScriptRel && len(scriptArgs) == 0
}

// RunSessionStart is the hook for hooks/sessionstart_runner.py.
func RunSessionStart(plan settings.HookPlan, _ []string) int {
	now := time.Now()
	in := platform.RgNativeStdin(ssStdinCap)
	if in == nil {
		return codemap.RgSkip("sessionstart", "no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.Eof {
		return codemap.RgSkip("sessionstart", "stdin", now)
	}
	if ssNativeTo(in.Buf, plan, now, platform.PtTextStdout(os.Stdout), os.Stderr) {
		platform.HookTrace("sessionstart-native")
		return 0
	}
	return codemap.RgSkip("sessionstart", platform.PtHandOffReason("plan"), now)
}

// ssNativeTo runs one payload; false = skip (nothing was printed).
func ssNativeTo(data []byte, plan settings.HookPlan, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	var answer *settings.PtAnswer
	var dl *platform.PtDeadline
	if !platform.RgSafe(func() bool {
		var done bool
		answer, dl, done = ssRun(in, plan, now, stdout, stderr)
		return done
	}) {
		return false
	}
	// The deadline stays armed through deliver and the bookings that follow
	// it (as in pt_run.go and ups_run.go): a booking stuck on a busy trends.db
	// is cut off by the deadline, which exits 0 inside the hooks.json timeout.
	posttool.Deliver(answer, stdout)
	checkpoint.Cancel(dl)
	return true
}

// isContextReset is _is_context_reset_start.
func isContextReset(c *settings.SsCtx) bool {
	if checkpoint.IsCompactStart(c) {
		return true
	}
	v, _ := checkpoint.Source(c)
	return checkpoint.SsSourceWord(v) == "clear"
}

// isolate is _run_safely / a block's own try-except: a panic out of fn drops
// what fn printed, logs why and lets the run go on.
func isolate(c *settings.SsCtx, name string, fn settings.SsStep) {
	printed := c.Out.String()
	booked := 0
	if c.Answer != nil {
		booked = posttool.Mark(c.Answer)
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
		c.Out.Reset()
		c.Out.WriteString(printed)
		if c.Answer != nil {
			posttool.Drop(c.Answer, booked) // what fn booked goes with what it printed
		}
		c.Warn("[Token Optimizer] skipped " + name + ": " + why + "\n")
		platform.RgRecordHandOff("sessionstart", "skip_"+quality.PtQWhyCode(name)+":"+quality.PtQWhyCode(why), c.Now)
		platform.PtWhy = ""
	}()
	fn(c)
}

// capture is _capture(name, fn): run fn with its stdout and stderr captured,
// then keep the stdout for the envelope and the stderr for the log.
func capture(c *settings.SsCtx, name string, fn settings.SsStep) {
	c.Out.Reset()
	c.Err.Reset()
	posttool.Start(c.Answer)
	isolate(c, name, fn)
	posttool.PtAnswerFinish(c.Answer, c.Out.String())
	if s := c.Err.String(); s != "" {
		ssWriteDiagnostics(c.Snap, "--- "+name+" ---\n"+s)
	}
}

// ssRun is main(): the answer to print (ok=false: skip). stdout is for the
// deadline's late answer only; the caller delivers the answer on time and
// then cancels dl, which ssRun leaves armed when ok.
func ssRun(in map[string]any, plan settings.HookPlan, now time.Time, stdout, stderr io.Writer) (answer *settings.PtAnswer, dl *platform.PtDeadline, ok bool) {
	defer func() {
		if !ok && dl != nil {
			checkpoint.Cancel(dl) // a skip (or a panic) prints nothing: no late answer either
			dl = nil
		}
	}()
	defer func() { checkpoint.PtHeld = nil }()
	if err := platform.CatchSkip(func() { answer, dl, ok = ssRunBody(in, plan, now, stdout, stderr, &dl) }); err != nil {
		platform.PtHandOff(quality.PtQWhyCode(platform.SkipWhy(err)))
		return nil, dl, false
	}
	return answer, dl, ok
}

// ssRunBody is ssRun without the skip handling. It sets *dlOut as soon as the
// deadline is armed, so a skip after that still cancels it.
func ssRunBody(in map[string]any, plan settings.HookPlan, now time.Time, stdout, stderr io.Writer, dlOut **platform.PtDeadline) (*settings.PtAnswer, *platform.PtDeadline, bool) {
	if !ssEnabled() {
		platform.PtHandOff("not_ready")
		return nil, nil, false
	}
	allowed, sure := prompt.CheckConsent()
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
	c := &settings.SsCtx{In: in, Now: now, Plan: plan, Home: e.ClaudeDir, Snap: snap, Env: e, Stderr: stderr}
	isCompact, isReset := checkpoint.IsCompactStart(c), isContextReset(c)
	redact.RdCustomReset() // one process = one run in Python

	c.Answer = posttool.NewPtAnswer(ssEnvelope)
	c.Dl = checkpoint.StartPtAnswerDeadline(posttool.HookBudgetAfterStart(ssRunnerTotal), stderr, c.Answer, stdout)
	*dlOut = c.Dl // cancelled by the caller after deliver, or by ssRun's defer on a skip

	if !allowed {
		// Bootstrap only: ensure-health writes the consent flags.
		checkpoint.Budget(c, 8, 1)
		capture(c, "ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
		return c.Answer, c.Dl, true
	}

	pending := 3
	if isReset {
		pending++
	}
	if isCompact {
		pending++
	}
	checkpoint.Budget(c, 8, pending)

	capture(c, "ensure-health", ssRequire("ensure-health", ssStepEnsureHealth))
	capture(c, "setup-budget-observation", ssRequire("setup-budget-observation", ssStepObserveBudget))
	capture(c, "quality-cache --force", ssRequire("quality-cache --force", ssStepQualityForce))
	if isCompact {
		capture(c, "compact-restore --compact", ssRequire("compact-restore --compact", checkpoint.SsStepCompactRestore))
	}
	if isReset {
		capture(c, "read_cache --clear-compacted", ssRequire("read_cache --clear-compacted", checkpoint.SsStepClearCompacted))
	}
	capture(c, "compact-restore --new-session-only", ssRequire("compact-restore --new-session-only", checkpoint.SsStepNewSession))
	capture(c, "codemap cleanup", ssRequire("codemap cleanup", ssStepCodemapCleanup))
	capture(c, "codemap hint", ssRequire("codemap hint", ssStepCodemapHint))
	capture(c, "routing-default", ssRequire("routing-default", ssStepRoutingDefault))
	return c.Answer, c.Dl, true
}

// ssEnabled: the native run is on (ssReady).
func ssEnabled() bool {
	return ssReady
}

// ssRequire turns a step that is not ported yet into a skip.
func ssRequire(name string, fn settings.SsStep) settings.SsStep {
	if fn != nil {
		return fn
	}
	return func(*settings.SsCtx) {
		pyx.PtQFail("step_unported_" + strings.NewReplacer(" ", "_", "-", "_").Replace(name))
	}
}

// The steps. Each ss_<step>.go assigns its own in an init() (or here, once
// written); nil = not ported = hand-off.
var (
	ssStepEnsureHealth   settings.SsStep // measure._ensure_health_daemon_revive_first + run_ensure_health
	ssStepObserveBudget  settings.SsStep // setup_budget_monitor.observe_hook
	ssStepQualityForce   settings.SsStep // daemon pulse, settings self-heal, quality_cache(force=True)
	ssStepCodemapCleanup settings.SsStep // codemap_hint.cleanup_old_indexes_daily
	ssStepCodemapHint    settings.SsStep // codemap_hint.session_text
	ssStepRoutingDefault settings.SsStep // routing_default.session_start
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
