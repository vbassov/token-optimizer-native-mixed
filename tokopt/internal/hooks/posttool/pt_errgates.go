package posttool

// pt_errgates.go: bash_compress slice 4a, the read-only branch's error gates
// before compression: bash_compress._looks_like_failure (failed_command) and
// bash_compress_hook._stdout_has_error_patterns (error_words), with
// bash_compress._strip_ansi and visibility_rule.is_search_match_line.

import (
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

var (
	ptAnsiOSC8 = pyx.LazyRe("\x1b\\]8;[^\x07]*\x07([^\x1b]*)\x1b\\]8;;\x07")
	ptAnsiCSI  = pyx.LazyRe("\x1b\\[[0-9;]*[a-zA-Z]")
)

// ptStripANSI is bash_compress._strip_ansi.
func ptStripANSI(s string) string {
	s = ptAnsiOSC8().ReplaceAllString(s, "${1}")
	return ptAnsiCSI().ReplaceAllString(s, "")
}

var (
	ptErrGateOnce                                 sync.Once
	ptCombinedErrRe, ptSearchMatchRe, ptPyFrameRe *regexp2.Regexp
	ptErrGateErr                                  error
)

func ptErrGateRegex() bool {
	ptErrGateOnce.Do(func() {
		parts := []string{`(?i:\berror\s*:)`, `(?i:\bfatal\s*:)`, `(?i:\bpanic\s*:)`, `(?:\bFAILED\b)`, `(?:\bTraceback\b)`,
			`(?i:\bfehler\s*:)`, `(?i:\berreur\s*:)`, `(?i:\berrore\s*:)`, `(?i:\bошибка\s*:)`,
			`(?:错误\s*[:：])`, `(?:錯誤\s*[:：])`, `(?:エラー\s*[:：])`, `(?:오류\s*[:：])`}
		var errs [3]error
		ptCombinedErrRe, errs[0] = pyx.ReCompile(strings.Join(parts, "|"), 0)
		ptSearchMatchRe, errs[1] = pyx.ReCompile(`^((?:[A-Za-z]:)?[^:\n]+):(\d+):(.*)$`, 0)
		ptPyFrameRe, errs[2] = pyx.ReCompile(`^\s*File\s+"[^"]+",\s+line\s+\d+`, 0)
		for _, e := range errs {
			if e != nil && ptErrGateErr == nil {
				ptErrGateErr = e
			}
		}
	})
	return ptErrGateErr == nil
}

// ptLooksLikeFailureBC is bash_compress._looks_like_failure(returncode, stderr).
func ptLooksLikeFailureBC(exitCode *int64, exitNonZero bool, stderr string) bool {
	if exitCode != nil && exitNonZero {
		return true
	}
	if stderr == "" {
		return false
	}
	re := ptThrashRegex()
	for _, p := range re.stderrPats {
		if pyx.ReSearch(p, stderr) != nil {
			return true
		}
	}
	return false
}

var ptSearchToolErrPrefixes = []string{"rg:", "grep:", "egrep:", "fgrep:", "ag:", "ack:", "git:", "fatal:", "error:", "warning:", "traceback"}

// ptIsSearchMatchLine is visibility_rule.is_search_match_line.
func ptIsSearchMatchLine(line string) bool {
	if line == "" {
		return false
	}
	low := pyx.Lower(strings.TrimLeftFunc(line, pyx.IsPySpace))
	if ptHasPrefixAny(low, ptSearchToolErrPrefixes) {
		return false
	}
	if pyx.ReMatch(ptPyFrameRe, line) != nil {
		return false
	}
	m := pyx.ReMatch(ptSearchMatchRe, line)
	if m == nil {
		return false
	}
	g, _, _, _ := pyx.PyreGroup(m, 1)
	fname := pyx.StripSpace(g)
	if fname == "" || (strings.Trim(fname, "0123456789") == "") {
		return false
	}
	if strings.Contains(fname, " ") && !strings.Contains(fname, "/") && !strings.Contains(fname, `\`) {
		return false
	}
	return true
}

// ptStdoutHasErrorPatterns is bash_compress_hook._stdout_has_error_patterns.
func ptStdoutHasErrorPatterns(stdout string, isSearch bool) bool {
	if stdout == "" || pyx.RuneLen(stdout) < 500 {
		return false
	}
	lines := pyx.SplitLines(stdout)
	threshold := float64(len(lines)) * 0.10
	n := 0
	for _, l := range lines {
		if isSearch && ptIsSearchMatchLine(l) {
			continue
		}
		if pyx.ReSearch(ptCombinedErrRe, l) != nil {
			n++
			if n >= 3 && float64(n) > threshold {
				return true
			}
		}
	}
	return n >= 3 && float64(n) > threshold
}

// ptReadOnlyErrorGate: for a read-only command, the gate the hook stops at
// before compression: ("failed_command" | "error_words", true), or ("", false)
// when it goes on to compress (or this port is not sure).
func ptReadOnlyErrorGate(command, stdout, stderr string, exitCode *int64, exitNonZero bool) (string, bool) {
	if !ptErrGateRegex() || ptThrashRegex() == nil {
		return "", false
	}
	if pyx.HookTextUnsure(stderr) {
		return "", false
	}
	if ptLooksLikeFailureBC(exitCode, exitNonZero, stderr) {
		return "failed_command", true
	}
	cleaned := ptStripANSI(stdout)
	if pyx.HookTextUnsure(cleaned) {
		return "", false
	}
	pattern, ok := ptDetectPattern(command)
	if !ok {
		return "", false
	}
	if ptStdoutHasErrorPatterns(cleaned, pattern == "search_results") {
		return "error_words", true
	}
	return "compress", false // certain: no error gate; compression follows
}
