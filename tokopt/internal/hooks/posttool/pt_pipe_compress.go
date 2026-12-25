package posttool

// pt_pipe_compress.go: Step 2 of bash_compress_hook's not-read-only branch,
// pipe_file_compress.hook_try_pipe_compress: a safe read-only pipeline (or
// harmless-prefix chain) is compressed as its producer command, archived with
// an expand pointer and emitted when the emit gate passes; otherwise the hook
// goes on to the build-output branch / the not_read_only row.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type ptPipeJob struct {
	archive     bool   // archive_and_wrap writes the original
	sid, key    string // archive dir session and key
	candidate   string // the emitted output; "" = None (fall through)
	pattern     string
	cleaned     string
	stdout      string
	logCommand  string
	removedToks int64
}

// ptPipePlan plans hook_try_pipe_compress; ok=false hands off.
func ptPipePlan(command, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv string) (*ptPipeJob, bool) {
	re, fre, eg, vis := ptGateRegex(), ptFindRegex(), EmitGateRegex(), VisRegex()
	if re == nil || fre == nil || eg == nil || vis == nil {
		return nil, false
	}
	var cls ptPipeClass
	found, ok := ptClassifySafePipelineInner(re, command, &cls)
	if !ok {
		return nil, false
	}
	j := &ptPipeJob{pattern: cls.pattern, stdout: stdout}
	if !found {
		return j, true
	}
	// compress_pipe
	if stdout == "" || pyx.RuneLen(stdout) < 100 || len(pyx.SplitLines(stdout)) < 15 {
		return j, true
	}
	if ptLooksLikeFailureBC(exitCode, exitNonZero, stderr) || pyx.StripSpace(stderr) != "" {
		return j, true
	}
	cleaned := ptStripANSI(stdout)
	if pyx.RuneLen(cleaned) < 100 || len(pyx.SplitLines(cleaned)) < 15 {
		return j, true
	}
	quoted := make([]string, len(cls.producer))
	for i, t := range cls.producer {
		quoted[i] = shlexQuote(fre, t)
	}
	zero := int64(0)
	rc := exitCode
	if rc == nil {
		rc = &zero // returncode or 0
	}
	compressed, ok := ptCompressBash(strings.Join(quoted, " "), cleaned, rc, exitNonZero, stderr)
	if !ok {
		return nil, false
	}
	if compressed == "" || compressed == cleaned {
		return j, true
	}
	orig := pyx.EstimateTokens(cleaned)
	if orig <= 0 || 1.0-float64(pyx.EstimateTokens(compressed))/float64(orig) < 0.10 {
		return j, true
	}
	comp := ptGateOrNone(eg, cleaned, compressed, "pipe_compress", "Bash", command, exitCode, false)
	if comp == "" {
		return j, true
	}
	// archive_and_wrap
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !store.PtSessionIDOK(sid) {
		return j, true // no archive for a session id like this: leave the output alone
	}
	j.archive, j.sid = true, sid
	j.key = analytics.PtSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	safe, ok := redact.Credentials(stdout, false)
	if !ok {
		return nil, false
	}
	wrapped := ptEnforceBaselineSafe(vis, BuildArchivePointer(comp, pyx.RuneLen(stdout), expand), stdout, true,
		BuildArchivePointer("", pyx.RuneLen(stdout), expand), false, 2206)
	j.candidate = ptGateOrNone(eg, stdout, wrapped, "pipe_compress", "Bash", command, exitCode, true)
	if j.candidate == "" || ptHidesRedacted(stdout, safe, j.candidate) {
		j.candidate = ""
		return j, true
	}
	j.cleaned = cleaned
	red, ok := redact.Credentials(command, false)
	if !ok {
		return nil, false
	}
	j.logCommand = pyx.RuneHead(red, 100)
	j.removedToks = max(0, ptTokensOf(cleaned)-ptTokensOf(j.candidate))
	if !quality.PtCompressionLogSure() {
		return nil, false
	}
	return j, true
}

// run archives the original and logs the event; it returns the emitted
// output, or "" when the hook goes on to its next step.
func (j *ptPipeJob) run(r *quality.PtRun, covSID string) string {
	if j == nil || !j.archive {
		return ""
	}
	r.RedactStatus()
	if !ptArchiveOriginal(r.Snap, j.sid, j.key, j.stdout) || j.candidate == "" {
		return ""
	}
	LogCompressionEvent(r.Snap, checkpoint.PtCompressionEvent{Feature: "pipe_compress", SessionID: covSID, CommandPattern: j.logCommand,
		Tier: "measured", Verified: true, QualityPreserved: true,
		OriginalTokens: pyx.EstimateTokens(j.cleaned), CompressedTokens: pyx.EstimateTokens(j.candidate)})
	return j.candidate
}
