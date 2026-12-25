package posttool

// pt_bash_compress.go: bash_compress slice 4b-3, the hook tail of the
// read-only compression path (bash_compress_hook._run after compress()):
// the 10% gate, the visibility guard, archive_original + the archive
// pointer, the baseline invariant, the final emit gate, the savings row
// (compression_log), the coverage row and updatedToolOutput. Ported for the
// patterns pt_compress_git.go compresses; everything else hands off.

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ExpandCommand is the command an archive pointer tells the model to run
// (ex_pointer.go).
func ExpandCommand(key string) (string, bool) { return ExPointerCommand(key) }

// ptCompressJob is the planned compression tail.
type ptCompressJob struct {
	helped      bool   // comp_helped
	candidate   string // what is emitted when the archive lands ("" = under_10pct)
	key, sid    string // archive key and CLAUDE_SESSION_ID used for the archive
	pattern     string // _detect_pattern(command) for the coverage row
	cleaned     string
	feature     string
	logCommand  string // redact_credentials(command)[:100]
	removedToks int64
	toolUseID   string // the hook input's tool_use_id, for the desktop note ("" = none)
	hookSID     string // the hook input's session_id: the notes file is keyed by it
}

// ptCompressPlan plans the read-only compression path for stdout of 100+
// characters (the error gates already passed); ok=false hands off.
//
// compressCommand is the command the compressor reads (the eligible
// effective command of a harmless-prefix chain, else command itself); the
// archive key, the coverage pattern, the log and the emit gate use command.
func ptCompressPlan(command, compressCommand, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv string) (*ptCompressJob, bool) {
	cleaned := ptStripANSI(stdout)
	compressed, ok := ptCompressBash(compressCommand, cleaned, exitCode, exitNonZero, stderr)
	if !ok {
		return nil, false
	}
	pattern, ok := ptDetectPattern(command)
	if !ok {
		return nil, false
	}
	effPattern, ok := ptDetectPattern(compressCommand)
	if !ok {
		return nil, false
	}
	j := &ptCompressJob{pattern: pattern, cleaned: cleaned, sid: sessionEnv}
	orig := pyx.EstimateTokens(cleaned)
	j.helped = compressed != "" && compressed != cleaned &&
		(orig == 0 || 1.0-float64(pyx.EstimateTokens(compressed))/float64(orig) >= 0.10)
	if !j.helped {
		return j, true
	}
	isSearch := effPattern == "search_results"
	feat := "bash_compress_pipeline"
	if strings.Contains(compressed, "[Folded noisy matches:") {
		feat = "bash_search_noise_fold"
	} else if f := ptFeatureForCommand(compressCommand, cleaned); f != "" {
		feat = f
	}
	j.feature = feat
	vis, eg := VisRegex(), EmitGateRegex()
	grouped := isSearch && compressed == ptGroupMatches(ptSearchLabel, cleaned) // nothing is hidden
	if !grouped {
		compressed = ptEnforceVisibility(vis, cleaned, compressed, isSearch, ptIn(feat, "cmd_git_diff_stat", "cmd_git_ls"))
	}
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !store.PtSessionIDOK(sid) {
		j.helped = false // no archive for a session id like this: leave the output alone
		return j, true
	}
	j.sid = sid
	j.key = analytics.PtSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	safe, ok := redact.Credentials(stdout, false)
	if !ok {
		return nil, false
	}
	withPointer := BuildArchivePointer(compressed, pyx.RuneLen(stdout), expand)
	pointerOnly := BuildArchivePointer("", pyx.RuneLen(stdout), expand)
	cand := ptEnforceBaselineSafe(vis, withPointer, stdout, true, pointerOnly, false, 2206)
	if cand != stdout && !grouped {
		cand = ptGateOrRaw(eg, stdout, cand, feat, "Bash", command, exitCode, true)
	}
	if cand == stdout || !grouped && ptHidesRedacted(stdout, safe, cand) {
		return j, true // under_10pct after the gates
	}
	j.candidate = cand
	red, ok := redact.Credentials(command, false)
	if !ok {
		return nil, false
	}
	j.logCommand = pyx.RuneHead(red, 100)
	j.removedToks = max(0, ptTokensOf(cleaned)-ptTokensOf(cand))
	if !quality.PtCompressionLogSure() {
		return nil, false
	}
	return j, true
}

// ptArchiveOriginal is archive_result.archive_original(content, sid, key,
// "Bash"); true only when the entry reads back.
func ptArchiveOriginal(snap, sid, key, content string) bool {
	safe, ok := redact.Credentials(content, false)
	if !ok {
		return false
	}
	dir := filepath.Join(snap, "tool-archive", sid)
	if st, err := os.Lstat(dir); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
		return false
	}
	if store.MkdirLeafMode(dir, 0o700) != nil || os.Chmod(dir, 0o700) != nil {
		return false
	}
	lock := ArchiveSessionLease(filepath.Join(snap, "tool-archive"), sid, 0.075, false)
	if !lock.Acquire() {
		return false
	}
	meta := pyx.Dict{{K: "tool_name", V: "Bash"}, {K: "tool_use_id", V: key}, {K: "args_hash", V: nil}, {K: "file_path", V: nil}, {K: "language", V: nil},
		{K: "chars", V: pyx.RuneLen(safe)}, {K: "original_chars", V: pyx.RuneLen(content)}, {K: "tokens_est", V: int64(float64(pyx.RuneLen(safe)) / CodeCharsPerTok)},
		{K: "truncated", V: false}, {K: "timestamp", V: redact.PyISOUTC(time.Now())}, {K: "archived_from", V: "compress_with_preservation"}}
	written := func() bool {
		defer lock.Release()
		marker := filepath.Join(dir, ".active")
		if err := Touch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(dir, key+".json")
		if UnsafeEntry(entry) {
			return false
		}
		if platform.WriteStringAtomic(entry, pyx.Dumps(append(append(pyx.Dict(nil), meta...), pyx.DictItem{K: "response", V: safe}), true, false), 0o600) != nil {
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(dir, "manifest.jsonl")
		if UnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyx.Dumps(meta, true, false) + TextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !written {
		return false
	}
	return ptArchiveReadsBack(filepath.Join(dir, key+".json"), safe)
}

// run performs the tail; it returns the stdout envelope ("" = none) and the
// coverage row is written here.
func (j *ptCompressJob) run(r *quality.PtRun, stdout, stderr, nudge, covSID string) string {
	under := func() string {
		ptCoverageFull(r.Snap, "under_10pct", "read_only", j.pattern, stdout, 0, covSID)
		if nudge == "" {
			return ""
		}
		r.RedactStatus()
		return ptUpdatedToolOutput(stdout, stderr, nudge)
	}
	if !j.helped {
		return under()
	}
	// The original is archived before the baseline invariant and the emit
	// gate run, so it stays on disk when they fall back to raw stdout.
	r.RedactStatus()
	if !ptArchiveOriginal(r.Snap, j.sid, j.key, stdout) || j.candidate == "" {
		return under()
	}
	LogCompressionEvent(r.Snap, checkpoint.PtCompressionEvent{Feature: j.feature, SessionID: covSID, CommandPattern: j.logCommand,
		Tier: "measured", Verified: true, QualityPreserved: true,
		OriginalTokens: pyx.EstimateTokens(j.cleaned), CompressedTokens: pyx.EstimateTokens(j.candidate)})
	j.logToolNote(r.Snap)
	ptCoverageFull(r.Snap, "compressed", "read_only", j.pattern, stdout, j.removedToks, covSID)
	return ptUpdatedToolOutput(j.candidate, stderr, nudge)
}

// logToolNote records the compression for the desktop note under the Bash row
// (<snap>/tool-notes/<session>.jsonl). Original is the archive key `tokopt
// expand` takes.
func (j *ptCompressJob) logToolNote(snap string) {
	if j.toolUseID == "" || j.hookSID == "" {
		return
	}
	quality.AppendToolNote(snap, j.hookSID, quality.ToolNote{ToolUseID: j.toolUseID, Kind: quality.ToolNoteBashCompress,
		Tokens: max(0, pyx.EstimateTokens(j.cleaned)-pyx.EstimateTokens(j.candidate)), Original: j.key})
}

// ptUpdatedToolOutput is _emit_updated_tool_output (no redaction warning:
// custom patterns are ruled out by the plan).
func ptUpdatedToolOutput(stdout, stderr, nudge string) string {
	hso := pyx.Dict{{K: "hookEventName", V: "PostToolUse"},
		{K: "updatedToolOutput", V: pyx.Dict{{K: "stdout", V: stdout}, {K: "stderr", V: stderr}, {K: "interrupted", V: false}, {K: "isImage", V: false}}}}
	if nudge != "" {
		hso = append(hso, pyx.DictItem{K: "additionalContext", V: nudge})
	}
	return pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: hso}}, true, false) + "\n"
}
