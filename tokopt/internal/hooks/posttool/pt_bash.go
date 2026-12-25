package posttool

// pt_bash.go: bash_compress_hook.main: the plan
// (early returns, the gates in pt_bash_gates.go, then cat re-reads, pipe
// compression, build output, eligible-effective chains and the read-only
// compression pipeline in pt_bash_compress.go) and the run (thrash guard,
// coverage row, nudge envelope). Also the PostToolUseFailure handler.

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

const ptMainAgentSentinel = "__main_agent__"

var (
	ptExitReOnce                      sync.Once
	ptExitRe, ptExitRePlain, ptFailRe *regexp2.Regexp
	ptExitReErr                       error
)

func ptExitRegex() bool {
	ptExitReOnce.Do(func() {
		var e1, e2, e3 error
		ptExitRe, e1 = pyx.ReCompile(`^Error: Exit code (\d+)\s*\n?`, 0)
		ptExitRePlain, e2 = pyx.ReCompile(`^Exit code (\d+)\s*\n?`, 0)
		ptFailRe, e3 = pyx.ReCompile(`^Exit code (\d+)\n?(.*)$`, pyx.ReS)
		for _, e := range []error{e1, e2, e3} {
			if e != nil && ptExitReErr == nil {
				ptExitReErr = e
			}
		}
	})
	return ptExitReErr == nil
}

func ptParseExit(s string) *int64 {
	var n int64
	for i := 0; i < len(s) && i < 18; i++ {
		n = n*10 + int64(s[i]-'0')
	}
	return &n
}

// ptDedupStoreID is bash_compress_hook._dedup_store_id.
func ptDedupStoreID(sessionID, agentID string) string {
	if pyx.StripSpace(agentID) == "" || agentID == ptMainAgentSentinel {
		return sessionID
	}
	return sessionID + "-agent-" + analytics.PtSHA256Hex(agentID)[:16]
}

// ptTokensOf is coverage_funnel.tokens_of.
func ptTokensOf(text string) int64 {
	if text == "" {
		return 0
	}
	n := pyx.RuneLen(text)
	if n <= 16384 || pyx.ASCII(text) {
		return pyx.EstimateTokens(text)
	}
	return int64(float64(pyx.EstimateTokens(pyx.RuneHead(text, 16384))*int64(n)) / 16384)
}

// ptCoverage is coverage_funnel.record(gate, reason, "", tokens_of(text), 0,
// session_id) for the fixed-vocabulary reasons the native gates use (each is
// its own reject_category): one row in trends.db.
func ptCoverage(snap, gate, reason, text, sessionID string) {
	ptCoverageFull(snap, gate, reason, "", text, 0, sessionID)
}

// ptCoverageFull is coverage_funnel.record(gate, reason, pattern,
// tokens_of(text), removed, session_id) for ASCII pattern names.
func ptCoverageFull(snap, gate, reason, pattern, text string, removed int64, sessionID string) {
	pat := strings.ToLower(pattern)
	var pb strings.Builder
	bad := false
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			pb.WriteByte(c)
			bad = false
		} else if !bad {
			pb.WriteByte('_')
			bad = true
		}
	}
	pat = pb.String()
	if len(pat) > 40 {
		pat = pat[:40]
	}
	if err := store.MkdirLeafMode(snap, 0o700); err != nil {
		return
	}
	var sess any
	if codemap.PtIsUUID(sessionID) {
		sess = sessionID
	}
	now := time.Now()
	row := &store.TrendsRow{Table: "bash_coverage",
		Cols: []string{"timestamp", "session_uuid", "gate", "reason", "pattern", "tokens", "removed_tokens"},
		Vals: []any{pyx.PyNowISO(now), sess, gate, reason, pat, ptTokensOf(text), max(0, removed)}}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := platform.SQLConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	defer db.Close()
	// busy_timeout=50: SQLConnect set it. synchronous=NORMAL stays explicit:
	// SQLConnect sets it only on a database in WAL.
	if _, err := db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		return
	}
	// A locked trends.db queues the row for collect (trends_spool.go).
	if err := store.TrendsWriteRows(db, row); err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	if rand.IntN(200) == 0 {
		cutoff := pyx.PyNowISO(now.AddDate(0, 0, -120))
		if _, err := db.Exec("DELETE FROM bash_coverage WHERE timestamp < ?", cutoff); err == nil {
			_ = db.Commit()
		}
		_ = db.Rollback()
	}
	_ = os.Chmod(dbPath, 0o600)
}

// ptBashJob is one planned bash_compress_hook run (tool "Bash").
type ptBashJob struct {
	active    bool // false: _run returns before the thrash guard
	thrash    *ptThrashJob
	noUpdated bool // the output is never replaced: TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT, or hostStored
	// hostStored: past 30,000 characters Claude Code keeps the output in a file
	// and shows its own short preview, whatever a hook returns.
	hostStored bool
	stdout     string
	stderr     string
	covSID     string
	covGate    string // the coverage row: gate and reason
	covReason  string
	comp       *ptCompressJob // the read-only compression path (pt_bash_compress.go)
	build      *ptBuildJob    // the build output path (pt_build_compress.go)
	pipe       *ptPipeJob     // safe pipelines (pt_pipe_compress.go), tried before build
	cat        *ptCatJob      // bare `cat <file>` re-reads (pt_cat.go)
	holdout    bool           // TOKEN_OPTIMIZER_HOLDOUT is on (pt_holdout.go)
	control    *checkpoint.PtCompressionEvent
	large      *ptBuildJob                    // large_output_policy (pt_large.go)
	shadow     *checkpoint.PtCompressionEvent // post_run_classify shadow mode
}

func (j *ptBashJob) needsSnap() bool { return j != nil && j.active }

// needsStatus: credential_patterns' state is loaded (a redaction in the
// thrash guard, or pop_redaction_warning before an envelope).
func (j *ptBashJob) needsStatus() bool {
	return j != nil && j.active && (j.thrash != nil || j.noUpdated || (j.comp != nil && j.comp.helped) || j.large != nil ||
		j.control != nil || j.shadow != nil ||
		(j.build != nil && j.build.archive) || (j.pipe != nil && j.pipe.archive) || (j.cat != nil && j.cat.archive))
}

// ptBashPlan: ok=false hands off; job=nil means the handler returns at once.
func ptBashPlan(in map[string]any) (*ptBashJob, bool) {
	if len(in) == 0 {
		return nil, true
	}
	sid, exact := pyx.StrOrEmpty(in, "session_id")
	if !exact {
		return nil, false
	}
	agent, exact := pyx.StrOrEmpty(in, "agent_id")
	if !exact {
		return nil, false
	}
	if tool, _ := in["tool_name"].(string); tool != "Bash" {
		return nil, true
	}
	if rec, sure := ptRecovery("Bash", in); !sure {
		return nil, false
	} else if rec {
		return nil, true
	}
	if !ptExitRegex() || !ptThrashEnvOK() {
		return nil, false
	}
	resp, present := in["tool_response"]
	if !present {
		resp = map[string]any{}
	}
	var stdout, stderr string
	var exitCode *int64
	exitNonZero, hostStored := false, false
	switch r := resp.(type) {
	case string:
		if pyx.HookTextUnsure(pyx.RuneHead(r, 64)) {
			return nil, false
		}
		m := pyx.ReMatch(ptExitRe, r)
		if m == nil {
			m = pyx.ReMatch(ptExitRePlain, r)
		}
		if m != nil {
			digits, _, _, _ := pyx.PyreGroup(m, 1)
			ok, nz := pyx.ASCIIDigits(digits)
			if !ok {
				return nil, false
			}
			exitCode, exitNonZero = ptParseExit(digits), nz
			stdout = pyx.RuneSliceFrom(r, m.RuneIndex+m.RuneLength)
		} else {
			stdout = r
		}
	case map[string]any:
		if len(r) == 0 {
			return nil, true
		}
		if pyx.PyTruthy(r["interrupted"]) || pyx.PyTruthy(r["isImage"]) {
			return nil, true
		}
		hostStored = pyx.PyTruthy(r["persistedOutputPath"])
		var ok bool
		if stdout, ok = ptStrOr(r, "stdout"); !ok {
			return nil, false
		}
		if stderr, ok = ptStrOr(r, "stderr"); !ok {
			return nil, false
		}
		if ev, present := r["exit_code"]; present {
			switch x := ev.(type) {
			case bool:
				return nil, false // isinstance(True, int): not reproduced
			case nil:
			default:
				if n, isNum := x.(interface{ String() string }); isNum {
					s := n.String()
					if pyNumberIsIntStr(s) {
						neg := strings.HasPrefix(s, "-")
						digits := strings.TrimPrefix(s, "-")
						ok, nz := pyx.ASCIIDigits(digits)
						if !ok || len(digits) > 18 {
							return nil, false
						}
						exitCode, exitNonZero = ptParseExit(digits), nz
						if neg {
							*exitCode = -*exitCode
						}
					}
				}
			}
		}
	default:
		if !pyx.PyTruthy(resp) {
			return nil, true
		}
		return nil, true // a truthy non-dict non-str: `not isinstance(dict)` returns
	}
	tiV, present := in["tool_input"]
	if !present {
		return nil, true // {}.get("command", "") -> "": return
	}
	ti, ok := tiV.(map[string]any)
	if !ok {
		return nil, false // AttributeError: traceback
	}
	cmdV := ti["command"]
	if !pyx.PyTruthy(cmdV) {
		return nil, true
	}
	command, ok := cmdV.(string)
	if !ok {
		return nil, false
	}
	envSID, hasEnvSID := os.LookupEnv("CLAUDE_SESSION_ID")
	sessionEnv := envSID
	if !hasEnvSID || envSID == "" {
		sessionEnv = sid
	}
	agentCtx := agent
	if pyx.StripSpace(agent) == "" {
		agentCtx = ptMainAgentSentinel
	}
	// Whether the session is in the control arm is only known at run time (it
	// is stored on first sight), so both outcomes are planned.
	holdout := ptHoldoutShare() > 0 && !hostStored // nothing to compare on a stored output
	var control *checkpoint.PtCompressionEvent
	if holdout {
		ev, ok := ptHoldoutShadow(command, stdout, exitCode != nil && exitNonZero, sessionEnv)
		if !ok {
			platform.HandOff("bash_holdout")
			return nil, false
		}
		control = ev
	}
	noUpdated := hostStored || pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_NO_UPDATED_TOOL_OUTPUT")) != ""
	covGate, covReason := "error_or_short", "short"
	if hostStored {
		covReason = "host_preview"
	}
	var comp *ptCompressJob
	var build *ptBuildJob
	var pipe *ptPipeJob
	var cat *ptCatJob
	if pyx.RuneLen(stdout) >= 100 && !noUpdated {
		gate, reason, ok := ptBashGateFull(command, stdout, stderr, exitCode, exitNonZero)
		if !ok && gate == "cat" {
			cj, isCat, ok2 := ptCatPlan(in, command, stdout, stderr, exitCode, exitNonZero, sessionEnv, ptDedupStoreID(sessionEnv, agentCtx))
			if !ok2 {
				return nil, false
			}
			if isCat {
				cat = cj
				gate, reason, ok = "not_read_only", "cat_file_read", true
			} else {
				gate, reason, ok = ptBashGateRest(command, stdout, stderr, exitCode, exitNonZero)
			}
		}
		if cat == nil && ptReviewDiff(command, stdout) {
			gate, reason, ok = "not_read_only", "deliberate_read", true // whole, on every path
		}
		if !ok {
			switch gate {
			case "compress", "compress-eff":
				compressCommand := command
				if gate == "compress-eff" {
					eff, ok := ptEligibleEffective(command)
					if !ok || eff == "" {
						return nil, false
					}
					compressCommand = eff
				}
				cj, ok := ptCompressPlan(command, compressCommand, stdout, stderr, exitCode, exitNonZero, sessionEnv)
				if !ok {
					platform.HandOff("bash_compress")
					return nil, false // text or a pattern this port cannot judge
				}
				// The desktop note: keyed by the hook input's tool_use_id and session_id.
				if cj != nil {
					cj.toolUseID, _ = in["tool_use_id"].(string)
					cj.hookSID = sid
				}
				comp = cj
			case "build", "pipe", "pipe+build":
				if strings.HasPrefix(gate, "pipe") {
					pj, ok := ptPipePlan(command, stdout, stderr, exitCode, exitNonZero, sessionEnv)
					if !ok {
						return nil, false
					}
					pipe = pj
				}
				if strings.HasSuffix(gate, "build") {
					bj, ok := ptBuildPlan(command, stdout, sessionEnv)
					if !ok {
						return nil, false
					}
					build = bj
				}
				gate = "not_read_only"
			default:
				platform.HandOff("bash_gate")
				return nil, false // an unported gate
			}
		}
		covGate, covReason = gate, reason
	}
	thrash, ok := ptThrashPlan(command, stdout, stderr, exitCode, exitNonZero, ptDedupStoreID(sessionEnv, agentCtx), sessionEnv)
	if !ok {
		return nil, false
	}
	job := &ptBashJob{active: true, thrash: thrash, stdout: stdout, stderr: stderr, covSID: sessionEnv,
		noUpdated: noUpdated, hostStored: hostStored, covGate: covGate, covReason: covReason, comp: comp, build: build, pipe: pipe, cat: cat,
		holdout: holdout, control: control}
	if !ptBashExtras(job, command, exitCode, exitNonZero) {
		platform.HandOff("bash_compress")
		return nil, false
	}
	return job, true
}

// ptBashExtras plans the opt-in steps taken once no compressor acted
// (pt_large.go), on the paths bash_compress_hook takes them.
func ptBashExtras(j *ptBashJob, command string, exitCode *int64, exitNonZero bool) bool {
	if j.noUpdated || pyx.RuneLen(j.stdout) < 100 {
		return true
	}
	// The not-read-only branch, as opposed to the gates that end before it.
	notReadOnly := j.covGate == "not_read_only" &&
		!ptIn(j.covReason, "explicit_limit", "deliberate_read", "cat_file_read", "mixed_output")
	eligible := notReadOnly || j.covReason == "mixed_output" || (j.covGate == "error_or_short" && j.covReason != "short") ||
		(j.comp != nil && !j.comp.helped)
	if eligible && pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_LARGE_OUTPUT")) == "1" &&
		!(exitCode != nil && exitNonZero) && pyx.StripSpace(j.stderr) == "" {
		large, ok := ptLargePlan(command, j.stdout, j.covSID)
		if !ok {
			return false
		}
		j.large = large
	}
	if notReadOnly && ptPostRunMode() == "shadow" {
		eff, ok := ptEligibleEffective(command)
		if !ok {
			return false
		}
		if eff != "" {
			ev, ok := ptShadowPlan(command, eff, j.stdout, j.stderr, exitCode, exitNonZero, j.covSID)
			if !ok {
				return false
			}
			j.shadow = ev
		}
	}
	return true
}

// runLarge emits the large-output replacement, "" when raw stdout stands.
func (j *ptBashJob) runLarge(r *quality.PtRun, nudge string) string {
	if j.large == nil {
		return ""
	}
	out := j.large.run(r, j.covSID)
	if out == "" {
		return ""
	}
	ptCoverageFull(r.Snap, "compressed", j.large.feature, j.large.feature, j.stdout, j.large.removedToks, j.covSID)
	return ptUpdatedToolOutput(out, j.stderr, nudge)
}

func pyNumberIsIntStr(s string) bool { return !strings.ContainsAny(s, ".eE") }

// ptStrOr is d.get(key, "") or "" required to be a str.
func ptStrOr(d map[string]any, key string) (string, bool) {
	v := d[key]
	if !pyx.PyTruthy(v) {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

func (j *ptBashJob) run(r *quality.PtRun) string {
	if j == nil || !j.active {
		return ""
	}
	nudge := j.thrash.run(r)
	if j.holdout && ptHoldoutIsControl(r.Snap, j.covSID) {
		if j.control != nil {
			LogCompressionEvent(r.Snap, *j.control)
		}
		return ""
	}
	// pop_redaction_warning(): loads the custom pattern state (no warning
	// without a custom file, which the plan rules out).
	if j.noUpdated {
		if j.hostStored {
			ptCoverage(r.Snap, j.covGate, j.covReason, j.stdout, j.covSID)
		}
		if nudge != "" {
			r.RedactStatus()
			return pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: pyx.Dict{{K: "hookEventName", V: "PostToolUse"}, {K: "additionalContext", V: nudge}}}}, true, false) + "\n"
		}
		r.RedactStatus()
		return ""
	}
	if j.comp != nil {
		if out := j.runLarge(r, nudge); out != "" {
			return out // only planned when the compressor did not help
		}
		return j.comp.run(r, j.stdout, j.stderr, nudge, j.covSID)
	}
	if j.cat != nil {
		if out := j.cat.run(r, j.covSID); out != "" {
			ptCoverageFull(r.Snap, "compressed", "bash_reread_unchanged", "cat", j.stdout, j.cat.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	if j.pipe != nil {
		if out := j.pipe.run(r, j.covSID); out != "" {
			ptCoverageFull(r.Snap, "compressed", "pipe_compress", j.pipe.pattern, j.stdout, j.pipe.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	if j.build != nil {
		if out := j.build.run(r, j.covSID); out != "" {
			ptCoverageFull(r.Snap, "compressed", "build_output", "build_output", j.stdout, j.build.removedToks, j.covSID)
			return ptUpdatedToolOutput(out, j.stderr, nudge)
		}
	}
	if out := j.runLarge(r, nudge); out != "" {
		return out
	}
	ptCoverage(r.Snap, j.covGate, j.covReason, j.stdout, j.covSID)
	if j.shadow != nil {
		LogCompressionEvent(r.Snap, *j.shadow)
	}
	if nudge == "" {
		return ""
	}
	r.RedactStatus()
	return pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: pyx.Dict{
		{K: "hookEventName", V: "PostToolUse"},
		{K: "updatedToolOutput", V: pyx.Dict{{K: "stdout", V: j.stdout}, {K: "stderr", V: j.stderr}, {K: "interrupted", V: false}, {K: "isImage", V: false}}},
		{K: "additionalContext", V: nudge},
	}}}, true, false) + "\n"
}

// ---- PostToolUseFailure -------------------------------------------------------

// ptPlanFailure is _handle_post_tool_use_failure as a plan.
func ptPlanFailure(in map[string]any) *ptPlanned {
	none := &ptPlanned{failure: true, handlers: []ptHandler{{"post-tool-use-failure", ptRunnerBudget, func(*quality.PtRun) string { return "" }}}}
	tool, exact := pyx.StrOrEmpty(in, "tool_name")
	if !exact {
		return nil
	}
	if tool != "Bash" && tool != "PowerShell" {
		return none
	}
	if !ptExitRegex() || !ptThrashEnvOK() {
		return nil
	}
	msg, exact := pyx.StrOrEmpty(in, "error")
	if !exact {
		return nil
	}
	if pyx.HookTextUnsure(pyx.RuneHead(msg, 64)) {
		return nil
	}
	m := pyx.ReMatch(ptFailRe, msg)
	if m == nil {
		return none
	}
	ti := in["tool_input"]
	var command string
	if pyx.PyTruthy(ti) {
		d, ok := ti.(map[string]any)
		if !ok {
			return none // AttributeError, swallowed
		}
		c, exact := pyx.StrOrEmpty(d, "command")
		if !exact {
			return nil
		}
		command = c
	}
	if command == "" {
		return none
	}
	sid, exact := pyx.StrOrEmpty(in, "session_id")
	if !exact {
		return nil
	}
	envSID := os.Getenv("CLAUDE_SESSION_ID")
	if envSID == "" {
		envSID = sid
	}
	digits, _, _, _ := pyx.PyreGroup(m, 1)
	ok, nz := pyx.ASCIIDigits(digits)
	if !ok {
		return nil
	}
	rest, _, _, _ := pyx.PyreGroup(m, 2)
	job, ok := ptThrashPlan(command, rest, "", ptParseExit(digits), nz, "", envSID)
	if !ok {
		return nil
	}
	var snap string
	if job != nil {
		s, ok := platform.SnapshotDir()
		if !ok || !redact.StatusSure() {
			return nil
		}
		snap = s
	}
	return &ptPlanned{failure: true, snap: snap, handlers: []ptHandler{{"post-tool-use-failure", ptRunnerBudget, func(r *quality.PtRun) string {
		nudge := job.run(r)
		if nudge == "" {
			return ""
		}
		return pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: pyx.Dict{{K: "hookEventName", V: "PostToolUseFailure"}, {K: "additionalContext", V: nudge}}}}, true, false) + "\n"
	}}}}
}
