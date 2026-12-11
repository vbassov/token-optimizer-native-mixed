package main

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptShellPath is refetch_fingerprint.shell_path.
func ptShellPath(p string) string {
	safe := func(s string) bool {
		if s == "" {
			return false
		}
		for _, r := range s {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)) {
				return false
			}
		}
		return true
	}
	text := strings.ReplaceAll(p, `\`, "/")
	if safe(text) && !strings.Contains(text, "%") {
		return text
	}
	if !strings.ContainsAny(text, "$`%") {
		return `"` + text + `"`
	}
	if !strings.Contains(text, "'") {
		return "'" + text + "'"
	}
	if safe(text) {
		return text
	}
	if !strings.Contains(text, "'") {
		return "'" + text + "'"
	}
	for _, ch := range []string{`\`, `"`, "$", "`"} {
		text = strings.ReplaceAll(text, ch, `\`+ch)
	}
	return `"` + text + `"`
}

// ptExpandCommand is the command an archive pointer tells the model to run
// (ex_pointer.go).
func ptExpandCommand(key string) (string, bool) { return exPointerCommand(key) }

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
	orig := pyx.PtEstimateTokens(cleaned)
	j.helped = compressed != "" && compressed != cleaned &&
		(orig == 0 || 1.0-float64(pyx.PtEstimateTokens(compressed))/float64(orig) >= 0.10)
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
	vis, eg := ptVisRegex(), ptEmitGateRegex()
	compressed = ptEnforceVisibility(vis, cleaned, compressed, isSearch, ptIn(feat, "cmd_git_diff_stat", "cmd_git_ls"))
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !store.PtSessionIDOK(sid) {
		j.helped = false // no archive for a session id like this: leave the output alone
		return j, true
	}
	j.sid = sid
	j.key = ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ptExpandCommand(j.key)
	if !ok {
		return nil, false
	}
	if _, ok := redact.RedactCredentials(stdout, false); !ok {
		return nil, false
	}
	withPointer := ptBuildArchivePointer(compressed, pyx.RuneLen(stdout), expand)
	pointerOnly := ptBuildArchivePointer("", pyx.RuneLen(stdout), expand)
	cand := ptEnforceBaselineSafe(vis, withPointer, stdout, true, pointerOnly, false, 2206)
	if cand != stdout {
		cand = ptGateOrRaw(eg, stdout, cand, feat, "Bash", command, exitCode, true)
	}
	if cand == stdout {
		return j, true // under_10pct after the gates
	}
	j.candidate = cand
	red, ok := redact.RedactCredentials(command, false)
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
// "Bash") followed by archive_entry_exists.
func ptArchiveOriginal(snap, sid, key, content string) bool {
	safe, ok := redact.RedactCredentials(content, false)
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
	lock := ptArchiveSessionLease(filepath.Join(snap, "tool-archive"), sid, 0.075, false)
	if !lock.Acquire() {
		return false
	}
	meta := pyx.JsonObj{{K: "tool_name", V: "Bash"}, {K: "tool_use_id", V: key}, {K: "args_hash", V: nil}, {K: "file_path", V: nil}, {K: "language", V: nil},
		{K: "chars", V: pyx.RuneLen(safe)}, {K: "original_chars", V: pyx.RuneLen(content)}, {K: "tokens_est", V: int64(float64(pyx.RuneLen(safe)) / ptCodeCharsPerTok)},
		{K: "truncated", V: false}, {K: "timestamp", V: redact.RdPyISOUTC(time.Now())}, {K: "archived_from", V: "compress_with_preservation"}}
	written := func() bool {
		defer lock.Release()
		marker := filepath.Join(dir, ".active")
		if err := ptTouch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(dir, key+".json")
		if ptUnsafeEntry(entry) {
			return false
		}
		if platform.WriteStringAtomic(entry, pyx.JsonDumps(append(append(pyx.JsonObj(nil), meta...), pyx.JsonKV{K: "response", V: safe}), true, false), 0o600) != nil {
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(dir, "manifest.jsonl")
		if ptUnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyx.JsonDumps(meta, true, false) + ptTextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !written {
		return false
	}
	st, err := os.Lstat(filepath.Join(dir, key+".json"))
	return err == nil && st.Mode().IsRegular()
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
	ptLogCompressionEvent(r.Snap, ptCompressionEvent{feature: j.feature, sessionID: covSID, commandPattern: j.logCommand,
		tier: "measured", verified: true, qualityPreserved: true,
		originalTokens: pyx.PtEstimateTokens(j.cleaned), compressedTokens: pyx.PtEstimateTokens(j.candidate)})
	ptCoverageFull(r.Snap, "compressed", "read_only", j.pattern, stdout, j.removedToks, covSID)
	return ptUpdatedToolOutput(j.candidate, stderr, nudge)
}

// ptUpdatedToolOutput is _emit_updated_tool_output (no redaction warning:
// custom patterns are ruled out by the plan).
func ptUpdatedToolOutput(stdout, stderr, nudge string) string {
	hso := pyx.JsonObj{{K: "hookEventName", V: "PostToolUse"},
		{K: "updatedToolOutput", V: pyx.JsonObj{{K: "stdout", V: stdout}, {K: "stderr", V: stderr}, {K: "interrupted", V: false}, {K: "isImage", V: false}}}}
	if nudge != "" {
		hso = append(hso, pyx.JsonKV{K: "additionalContext", V: nudge})
	}
	return pyx.JsonDumps(pyx.JsonObj{{K: "hookSpecificOutput", V: hso}}, true, false) + "\n"
}
