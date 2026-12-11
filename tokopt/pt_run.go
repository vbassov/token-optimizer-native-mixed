package main

// pt_run.go: posttooluse_runner.main in Go.
//
// Two phases. The plan reads the payload, the environment and the files it
// must look at, and decides whether every handler the payload needs is one
// this port reproduces exactly; it writes nothing. Only when it says yes does
// the run phase do the writes and print, in Python's order. Otherwise the
// caller hands the untouched stdin bytes to the Python runner.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptRunnerBudget   = 2.5
	ptMinHandlerS    = 0.1
	ptEntryBudget    = 0.75
	ptQualityBudget  = 2.0
	ptDeadlineNotice = "[Token Optimizer] hook budget exceeded; skipping\n"
)

// ptRun is the state of one native run.
type ptRun struct {
	snap       string
	statusOnce sync.Once
	stdout     io.Writer
	stderr     io.Writer
	dl         *ptDeadline // the runner's deadline (leases wait at most its remaining time)
}

// redactStatus is the first credential_patterns._custom_state() call of the
// process (its status file write).
func (r *ptRun) redactStatus() {
	r.statusOnce.Do(func() { redact.WriteRedactStatus(time.Now()) })
}

// ptRedactStatusSure: redact.WriteRedactStatus would write (it is certain of
// Python's path and content, and of the custom pattern state redaction
// uses), checked before any native run that redacts.
func ptRedactStatusSure() bool {
	_, why := redact.RdCustomLoad()
	redact.RdNoteFailedLoad(why)
	return why == ""
}

// ptRedactStatusWhy names why ptRedactStatusSure said no.
func ptRedactStatusWhy() string {
	if _, why := redact.RdCustomLoad(); why != "" {
		return why
	}
	return redact.RdWhyStatus
}

func isAbsClean(p string) bool {
	return len(p) > 0 && p == filepath.Clean(p) && filepath.IsAbs(p)
}

// ptHandler is one subcommand of the runner, planned.
type ptHandler struct {
	name   string
	budget float64 // the entry budget (before the fair share)
	run    func(r *ptRun) string
}

// ptEntryBudgetFor is _entry_budget(...) for one subcommand.
func ptEntryBudgetFor(fallback float64) float64 {
	ov := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS"))
	if ov == "" {
		return fallback
	}
	ms, ok := platform.PyParseIntStr(ov)
	if !ok {
		return fallback
	}
	if ms <= 0 {
		return fallback // (None, None) -> the caller's fallback
	}
	return float64(ms) / 1000.0
}

// ptPlanned is a decided native run.
type ptPlanned struct {
	failure  bool
	handlers []ptHandler
	snap     string
}

// ptPlanPostTool decides; nil means "hand off".
func ptPlanPostTool(in map[string]any, now time.Time) *ptPlanned {
	if v, present := in["tool_name"]; present && v != nil {
		if _, ok := v.(string); !ok {
			platform.PtHandOff("payload")
			return nil
		}
	}
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local")
		return nil
	}
	ptWarmRegexps(in)
	if ev, ok := in["hook_event_name"].(string); ok && ev == "PostToolUseFailure" {
		p := ptPlanFailure(in)
		if p == nil {
			platform.PtHandOff("failure")
		}
		return p
	}
	toolName, exact := pyx.StrOrEmpty(in, "tool_name")
	if !exact {
		platform.PtHandOff("payload")
		return nil
	}
	has := func(names ...string) bool {
		if toolName == "" {
			return false
		}
		for _, n := range names {
			if strings.Contains(toolName, n) {
				return true
			}
		}
		return false
	}
	p := &ptPlanned{}
	needSnap := false
	needStatus := false
	var intel *ptIntelJob
	var inval *ptInvalidateJob
	var bash *ptBashJob
	var archive *ptArchiveJob

	if has("Bash") {
		job, ok := ptBashPlan(in)
		if !ok {
			platform.PtHandOff("bash")
			return nil
		}
		bash = job
		if job != nil {
			needSnap = needSnap || job.needsSnap()
			needStatus = needStatus || job.needsStatus()
		}
	}
	if has("Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "mcp__") {
		job, ok := ptArchivePlan(in, now)
		if !ok {
			platform.PtHandOff("archive")
			return nil
		}
		archive = job
		if job != nil {
			needSnap, needStatus = true, true
		}
	}
	if has("Bash", "PowerShell", "Read", "Grep", "Glob", "Edit", "Write", "MultiEdit", "NotebookEdit", "mcp__") {
		job, ok := ptIntelPlan(in)
		if !ok {
			platform.PtHandOff("intel")
			return nil
		}
		intel = job
		if job != nil {
			needSnap = true
			needStatus = needStatus || job.redacts
		}
	}
	if has("Edit", "Write", "MultiEdit", "NotebookEdit") && len(in) > 0 {
		snap, ok := platform.PtSnapshotDir()
		if !ok {
			platform.PtHandOff("snap_dir")
			return nil
		}
		job, ok := ptInvalidatePlan(in, snap)
		if !ok {
			platform.PtHandOff("edit")
			return nil
		}
		inval = job
		if job != nil {
			needSnap, needStatus = true, true
		}
	}
	var tick *ptQTickRun
	if !ptQualityIdle(in, now) {
		if tick = ptPlanQualityTick(in, now); tick == nil {
			platform.PtHandOff("quality_due")
			return nil
		}
	}
	if needSnap {
		snap, ok := platform.PtSnapshotDir()
		if !ok {
			platform.PtHandOff("snap_dir")
			return nil
		}
		p.snap = snap
	}
	if needStatus && !ptRedactStatusSure() {
		platform.PtHandOff(ptRedactStatusWhy())
		return nil
	}
	if has("Bash") {
		p.handlers = append(p.handlers, ptHandler{"bash_compress_hook", ptEntryBudgetFor(ptEntryBudget), bash.run})
	}
	if has("Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "mcp__") {
		p.handlers = append(p.handlers, ptHandler{"archive_result", ptEntryBudgetFor(ptEntryBudget), archive.run})
	}
	if has("Bash", "PowerShell", "Read", "Grep", "Glob", "Edit", "Write", "MultiEdit", "NotebookEdit", "mcp__") {
		p.handlers = append(p.handlers, ptHandler{"context_intel", ptEntryBudgetFor(ptEntryBudget), func(r *ptRun) string { intel.run(r); return "" }})
	}
	if has("Edit", "Write", "MultiEdit", "NotebookEdit") {
		p.handlers = append(p.handlers, ptHandler{"read_cache --invalidate", ptEntryBudgetFor(ptEntryBudget), func(r *ptRun) string { inval.run(r); return "" }})
	}
	quality := func(*ptRun) string { return "" }
	if tick != nil {
		quality = tick.run
	}
	p.handlers = append(p.handlers, ptHandler{"quality-cache --throttle-only", ptEntryBudgetFor(ptQualityBudget), quality})
	return p
}

// ptDeadline is the runner's HookDeadline: at expiry the process writes the
// notice, gives the late answer (startPtAnswerDeadline) and exits 0.
type ptDeadline struct {
	start time.Time
	total float64
	timer *time.Timer
}

func startPtDeadline(total float64, stderr io.Writer) *ptDeadline {
	return startPtAnswerDeadline(total, stderr, nil, nil)
}

// startPtAnswerDeadline is startPtDeadline for a runner that buffers its
// answer: at expiry what the finished handlers said is written to stdout
// (ptAnswer.late) before the process exits.
func startPtAnswerDeadline(total float64, stderr io.Writer, a *ptAnswer, stdout io.Writer) *ptDeadline {
	d := &ptDeadline{start: time.Now(), total: total}
	d.timer = time.AfterFunc(time.Duration(total*float64(time.Second)), func() {
		_, _ = io.WriteString(stderr, ptDeadlineNotice)
		if a != nil {
			late(a, stdout)
		}
		ptDeadlineExit()
	})
	return d
}

// ptRunnerTotal is the runner's total budget (_RUNNER_TOTAL_BUDGET). Tests
// raise it (pt_deadline_test.go): on a slow machine the fair share left for
// a later handler drops under 0.1 s and the handler is skipped, as Python's
// runner would skip it there too, which is right in production but makes an
// in-process replay of a recorded (unhurried) Python run differ (golden
// "bash-npx-jest": context_intel skipped, so no spool, no spool_receipts).
var ptRunnerTotal = ptRunnerBudget

// ptDeadlineExit ends the process when the runner deadline fires. Tests
// replace it (pt_deadline_test.go): a slow CI machine must not be able to
// exit the test binary from inside a native run.
var ptDeadlineExit = func() { os.Exit(0) }

// hookStartedAt is when this `tokopt hook` process started dispatching (zero
// outside a hook run): run.py's _STARTED_WALL, which it hands to the runner as
// TOKEN_OPTIMIZER_HOOK_STARTED_WALL.
var hookStartedAt time.Time

// hookBudgetAfterStart is hook_runtime.budget_after_start(total): what is left
// of total after the time since the hook started. The host counts its timeout
// from the start, so the stdin read and the plan come out of the runner's
// budget (#377). No stamp, or one in the future or over 120 s old: the full
// budget.
func hookBudgetAfterStart(total float64) float64 {
	if hookStartedAt.IsZero() {
		return total
	}
	spent := time.Since(hookStartedAt).Seconds()
	if spent < 0 || spent > 120 {
		return total
	}
	return max(1.0, total-spent)
}

func (d *ptDeadline) remaining() float64 {
	return min(d.total, max(0, d.total-time.Since(d.start).Seconds()))
}

func cancel(d *ptDeadline) { d.timer.Stop() }

func ptReportBudget(w io.Writer, name string, seconds float64, skipped bool) {
	if skipped {
		fmt.Fprintf(w, "[Token Optimizer] %s budget was exhausted before dispatch; skipping\n", name)
		return
	}
	fmt.Fprintf(w, "[Token Optimizer] %s budget exceeded %ss; continuing\n", name, strconv.FormatFloat(seconds, 'f', 3, 64))
}

// execute runs a plan with the runner's budgets (Windows semantics on every
// OS: a handler runs to completion and an overrun is reported afterwards;
// the native Bash path never has 100+ characters of stdout, so the skip-log
// row is never due). The answer is printed once (pt_answer.go): at the end,
// or by the deadline from the handlers that finished.
func (p *ptPlanned) execute(stdout, stderr io.Writer) {
	redact.RdCustomReset() // one process = one run in Python: the custom pattern state is loaded per run
	r := &ptRun{snap: p.snap, stdout: stdout, stderr: stderr}
	var answer *ptAnswer
	if p.failure {
		answer = newPtAnswer(func(parts []string) string { return strings.Join(parts, "") })
	} else {
		answer = newPtAnswer(func(parts []string) string {
			var b strings.Builder
			ptEmit(&b, stderr, parts)
			return b.String()
		})
	}
	dl := startPtAnswerDeadline(ptRunnerTotal, stderr, answer, stdout)
	r.dl = dl
	defer cancel(dl)
	defer func() { ptHeld = nil }()
	if p.failure {
		budget := min(ptRunnerTotal, dl.remaining())
		if budget < ptMinHandlerS {
			budget = 0
		}
		if budget > 0 {
			t0 := time.Now()
			start(answer)
			ptAnswerFinish(answer, p.handlers[0].run(r))
			deliver(answer, stdout)
			if time.Since(t0).Seconds() >= budget {
				ptReportBudget(stderr, "post-tool-use-failure", budget, false)
			}
		}
		return
	}
	pending := len(p.handlers)
	for _, h := range p.handlers {
		pending--
		budget := h.budget
		remaining := dl.remaining()
		fair := remaining / float64(max(1, pending+1))
		switch {
		case remaining <= 0, fair < ptMinHandlerS:
			budget = 0
		default:
			budget = min(budget, fair)
		}
		if budget <= 0 {
			ptReportBudget(stderr, h.name, 0, true)
			continue
		}
		t0 := time.Now()
		start(answer)
		out := h.run(r)
		ptAnswerFinish(answer, out)
		if time.Since(t0).Seconds() >= budget {
			ptReportBudget(stderr, h.name, budget, false)
		}
	}
	deliver(answer, stdout)
}

// ptEmit is _emit_post_tool_use_stdout: every handler's stdout as at most one
// host-valid JSON document. One JSON object alone is written verbatim; several
// merge (later keys win, hookSpecificOutput objects combine and come last);
// plain text next to JSON goes to stderr.
func ptEmit(w, stderr io.Writer, parts []string) {
	var texts []string
	for _, p := range parts {
		if pyx.StripSpace(p) != "" {
			texts = append(texts, p)
		}
	}
	if len(texts) == 0 {
		return
	}
	type payload struct {
		text string
		obj  pyx.JsonObj
	}
	var payloads []payload
	var plain []string
	for _, text := range texts {
		stripped := pyx.StripSpace(text)
		if strings.HasPrefix(stripped, "{") || strings.HasPrefix(stripped, "[") {
			v, err := pyx.JsonLoads(stripped)
			if obj, isObj := v.(pyx.JsonObj); err == nil && isObj {
				payloads = append(payloads, payload{text, obj})
				continue
			}
		}
		plain = append(plain, text)
	}
	if len(payloads) == 0 {
		for _, t := range plain {
			_, _ = io.WriteString(w, t)
		}
		return
	}
	if len(payloads) == 1 && len(plain) == 0 {
		_, _ = io.WriteString(w, payloads[0].text)
		return
	}
	merged := pyx.JsonObj{}
	hookSpecific := pyx.JsonObj{}
	for _, pl := range payloads {
		for _, kv := range pl.obj {
			if hs, isObj := kv.V.(pyx.JsonObj); kv.K == "hookSpecificOutput" && isObj {
				for _, h := range hs {
					hookSpecific = jsonObjSet(hookSpecific, h.K, h.V)
				}
			} else {
				merged = jsonObjSet(merged, kv.K, kv.V)
			}
		}
	}
	if len(hookSpecific) > 0 {
		merged = jsonObjSet(merged, "hookSpecificOutput", hookSpecific)
	}
	_, _ = io.WriteString(w, pyx.JsonDumps(merged, true, false))
	for _, t := range plain {
		_, _ = io.WriteString(stderr, t)
	}
}

// ptNative answers a PostToolUse / PostToolUseFailure payload in Go when the
// plan allows it; false = hand off (nothing was written).
func ptNative(data []byte, now time.Time) bool {
	return ptNativeTo(data, now, ptTextStdout(os.Stdout), os.Stderr)
}

// ptNativeTo is ptNative writing to the given streams (stdout before the
// text-mode newline translation); the golden fixture test calls it in-process.
func ptNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) bool {
	platform.PtWhy = ""
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	ptRawPayload = data
	p := ptPlanPostTool(in, now)
	if p == nil {
		return false
	}
	p.execute(stdout, stderr)
	return true
}

// ptTextWriter mirrors Python's text-mode stdout on Windows, which writes
// every "\n" as "\r\n".
type ptTextWriter struct{ w io.Writer }

func (t ptTextWriter) Write(b []byte) (int, error) {
	if _, err := t.w.Write(bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(b), nil
}

func ptTextStdout(w io.Writer) io.Writer { return ptTextWriter{w} }
