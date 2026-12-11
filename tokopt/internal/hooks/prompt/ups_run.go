package prompt

// ups_run.go: hooks/userpromptsubmit_runner.py in Go (UserPromptSubmit).
//
// Same two phases as pt_run.go. The plan reads the payload, the environment
// and the files the runner would look at, and decides whether every
// subcommand it would run is one this port reproduces exactly; it writes
// nothing. Only then does the run phase write and print, in the runner's
// order. Otherwise the call is skipped and the reason is appended to a per-day
// log.
//
// The runner (main()): consent gate; cold-session guard; prompt-continuity
// hint; verbosity steer; quality-cache --warn; (harness-only: ensure-health,
// quality-cache --force, compact-restore, or the missing-cache bootstrap);
// every subcommand's stdout folded into one JSON envelope. A subcommand's
// stderr goes to a diagnostics log, never to the host.
//
// Native: the consent gate (an opted-out install prints nothing), the cold
// guard's "pass" and "warn" (ups_cold*.go), the continuity hint and the lean
// resume (ups_continuity.go, ups_resume*.go), the verbosity steer
// (ups_verbosity.go), the quality tick with its warn branch and its bootstrap
// (ups_quality.go, ups_boot.go). Harness hosts are skipped.

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	upsRunnerRel = "hooks/userpromptsubmit_runner.py"
	// hook_io.read_stdin_hook_input(max_bytes=1_000_000) as the runner calls it.
	upsPayloadCap = 1_000_000
	upsBudgetS    = 18.0
)

// upsRunnerTotal is the runner's shared HookDeadline (_RUNNER_TOTAL_BUDGET).
var upsRunnerTotal = upsBudgetS

func UpsEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == upsRunnerRel && len(scriptArgs) == 0
}

// RunUserPrompt is the hook for hooks/userpromptsubmit_runner.py.
func RunUserPrompt(plan settings.HookPlan) int {
	stdin := platform.HookStdin()
	if stdin == nil {
		return 0
	}
	in := codemap.ReadHookInput(stdin, upsPayloadCap, codemap.HookStdinSilence, codemap.HookStdinTotal)
	now := time.Now()
	upsWhy = ""
	if upsNativeTo(upsReadPayload(in), now, checkpoint.PtTextStdout(os.Stdout), io.Discard) {
		codemap.HookTrace("prompt-native")
		return 0
	}
	upsRecordHandOff(upsHandOffReason("plan"), now)
	redact.RdHandOffNotice(checkpoint.PtTextStdout(os.Stdout))
	return 0
}

// upsReadPayload is the payload the runner's read_stdin_hook_input
// (max_bytes=1_000_000) ends up parsing. A read that saw EOF is the whole
// payload. Past the cap Python parses only the first 1_000_000 bytes, which
// are not a JSON object for any real payload, and a read the host left open
// past the silence or total limit gives ""; both are {} there, and the runner
// then goes on with an empty input.
func upsReadPayload(in *codemap.HookInput) []byte {
	if in.Eof {
		return in.Buf
	}
	if len(in.Buf) > upsPayloadCap {
		v, err := pyx.JsonLoads(strings.ToValidUTF8(string(in.Buf[:upsPayloadCap]), "�"))
		if _, isObj := v.(pyx.JsonObj); err == pyx.ErrPyJSONUnsure || err == nil && isObj {
			return in.Buf[:upsPayloadCap] // the payload parser decides (or hands off)
		}
	}
	return []byte("{}")
}

// ---- hand-off reasons ---------------------------------------------------------------

// upsWhy is the reason of the current call's hand-off ("" = none noted).
var upsWhy string

func upsHandOff(reason string) {
	if upsWhy == "" {
		upsWhy = reason
	}
}

func upsHandOffReason(fallback string) string {
	if upsWhy != "" {
		return upsWhy
	}
	return fallback
}

// upsRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/prompt-handoffs-YYYY-MM-DD.log.
func upsRecordHandOff(reason string, now time.Time) {
	platform.RgRecordHandOff("prompt", reason, now)
}

// upsHarnessContext is the runner's _harness_only_context(): a container id,
// a truthy CLAUDE_CODE_REMOTE, or a synced plugin root / data path. It reads
// the raw markers, so it can hold where remote_host() is "" (a pinned local
// host) and it always holds where it is "remote".
func upsHarnessContext() bool {
	if pyx.StripSpace(os.Getenv("CLAUDE_CODE_CONTAINER_ID")) != "" {
		return true
	}
	switch strings.ToLower(pyx.StripSpace(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if strings.Contains(strings.ReplaceAll(os.Getenv(k), `\`, "/"), "/plugins/synced/") {
			return true
		}
	}
	return false
}

// ---- the plan -------------------------------------------------------------------------

type upsPlanned struct {
	snap  string
	cold  *upsColdWarn
	cont  *upsContJob
	steer *upsVerbosity
	tick  *upsTick
}

// upsNativeTo answers the payload in Go when the plan allows it (false: hand
// off, nothing was written).
func upsNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) (done bool) {
	upsWhy = ""
	// A bug in this port must never turn into a crashed hook: any panic hands
	// the call to Python (stdout is written last, so nothing was printed).
	defer func() {
		if r := recover(); r != nil {
			upsHandOff("panic")
			done = false
		}
	}()
	in, ok := platform.PtParsePayload(data)
	if !ok {
		upsHandOff("payload")
		return false
	}
	p := upsPlan(in, now)
	if p == nil {
		return false
	}
	p.execute(stdout, stderr)
	return true
}

// upsPlan decides; nil means "hand off". An opted-out install is a plan with
// nothing to do.
func upsPlan(in map[string]any, now time.Time) *upsPlanned {
	plan, err := platform.SkipValue(func() *upsPlanned { return upsPlanRaw(in, now) })
	if err != nil {
		upsHandOff(quality.PtQWhyCode(platform.SkipWhy(err)))
		return nil
	}
	return plan
}

func upsPlanRaw(in map[string]any, now time.Time) (plan *upsPlanned) {
	allowed, sure := CheckConsent()
	if !sure {
		upsHandOff("consent")
		return nil
	}
	if !platform.PtLocalHost() {
		upsHandOff("not_local") // Cowork, cloud: other state dirs, the lean profile
		return nil
	}
	if upsHarnessContext() {
		// ensure-health, quality-cache --force and compact-restore run in
		// this runner (and ensure-health alone without consent): not ported.
		upsHandOff("harness")
		return nil
	}
	if !allowed {
		return &upsPlanned{} // only ensure-health could run, and only in a harness
	}
	e, ok := quality.PtQualityEnvLive(now)
	if !ok {
		upsHandOff("env")
		return nil
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		upsHandOff("snap_dir")
		return nil
	}
	p := &upsPlanned{snap: snap}
	p.cold = upsColdGuard(e, in, now)
	p.cont = upsPlanContinuity(e, in)
	steerCache := ""
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_VERBOSITY_STEER"); set && pyx.StripSpace(v) == "1" {
		p.steer = upsPlanVerbosity(e, in)
		if p.steer != nil && p.steer.cacheJSON != "" {
			steerCache = p.steer.cachePath
		}
	}
	p.tick = upsPlanTick(e, in, steerCache)
	p.tick.dryCheckpoints()
	return p
}

// execute runs the plan with the runner's shared deadline.
func (p *upsPlanned) execute(stdout, stderr io.Writer) {
	if p.snap == "" && p.cont == nil && p.tick == nil {
		return // opted out: the runner returns 0 before anything runs
	}
	redact.RdCustomReset() // one process = one run in Python
	r := &quality.PtRun{Snap: p.snap, Stdout: stdout, Stderr: stderr}
	// One answer (pt_answer.go): at the end, or by the deadline from the
	// handlers that finished; bookings wait for the answer they are for.
	answer := posttool.NewPtAnswer(upsEnvelope)
	dl := checkpoint.StartPtAnswerDeadline(posttool.HookBudgetAfterStart(upsRunnerTotal), stderr, answer, stdout)
	r.Dl = dl
	defer checkpoint.Cancel(dl)
	defer func() { checkpoint.PtHeld = nil }()
	if p.cold != nil {
		posttool.Start(answer)
		posttool.PtAnswerFinish(answer, p.cold.run(r))
	}
	if p.cont != nil {
		posttool.Start(answer)
		posttool.PtAnswerFinish(answer, p.cont.run(r))
	}
	if p.steer != nil {
		posttool.Start(answer)
		posttool.PtAnswerFinish(answer, p.steer.run())
		if p.steer.diag != "" {
			upsWriteDiagnostics(p.snap, "--- verbosity-steer ---\n"+p.steer.diag)
		}
	}
	if p.tick != nil {
		var diag strings.Builder
		posttool.Start(answer)
		posttool.PtAnswerFinish(answer, p.tick.run(r, &diag))
		if diag.Len() > 0 {
			upsWriteDiagnostics(p.snap, "--- quality-cache --warn ---\n"+diag.String())
		}
	}
	posttool.Deliver(answer, stdout)
}
