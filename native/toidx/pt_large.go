package main

// pt_large.go: the two opt-in Bash extras that act once no compressor did:
// large_output_policy (TOKEN_OPTIMIZER_LARGE_OUTPUT=1: fold long repetitive
// runs of a big successful output) and post_run_classify.shadow_measure
// (TOKEN_OPTIMIZER_POST_RUN_CLASSIFY=shadow: log what would be removed).

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptLargeRegexps struct {
	excluded                          []*regexp2.Regexp
	gitDiff, failure, header, echo    *regexp2.Regexp
	timestamp, hexRun, path, numberRe *regexp2.Regexp
}

var ptLargeRegex = sync.OnceValue(func() *ptLargeRegexps {
	var firstErr error
	c := func(p string, fl int) *regexp2.Regexp {
		re, err := pyCompile(p, fl)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return re
	}
	const prefix = `(?:^|[;&|\n]|\|\||&&)\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*`
	r := &ptLargeRegexps{}
	for _, p := range []string{
		prefix + `(?:cat|nl|bat|less|g?sed|g?head|g?tail|g?awk|mawk|nawk|g?cut|jq|yq|column|sqlite3|psql)\b`,
		prefix + `(?:grep|rg)\b[^;&|\n]*\s-m\b`,
		prefix + `git\s+log\b[^;&|\n]*\s(?:-n\b|-\d+\b|--max-count\b)`,
		prefix + `git\s+show\b`,
		`<<-?\s*\S`,
		prefix + `(?:python3?(?:\.\d+)?\b[^;&|\n]*\s-c\b|node\b[^;&|\n]*\s-e\b)`,
	} {
		r.excluded = append(r.excluded, c(p, 0))
	}
	r.excluded = append(r.excluded, c(`\bLIMIT\s+\d+\b`, reI))
	r.gitDiff = c(prefix+`git\s+diff\b([^;&|\n]*)`, 0)
	r.failure = c(`(?:`+
		`command not found|No such file or directory|Permission denied|\bKilled\b|Segmentation fault|`+
		`^CONFLICT\s*\(|\s!\s+\[rejected\]|^fatal:|`+
		`^\s*Expected:|^\s*Received:|\bFAILED\b|^not ok\s+\d+|^---\s+FAIL:|panicked at|`+
		`error\[E\d+\]|\bTS\d{3,5}\b|^\s*-->\s*\S+:\d+|`+
		`OOMKilled|CrashLoopBackOff|exceeded its progress deadline|forces replacement|`+
		`\bFATAL\b|Traceback \(most recent call last\):|^\s*File \"[^\"]+\", line \d+|`+
		`exit code [1-9]\d*|exit status [1-9]\d*|\bAssertionError\b`+
		`)`, reM)
	r.header = c(`(?:`+
		`={3,}|^-{3,}(?:\s|$|-)|^diff --git\s+|^\+\+\+\s+[ab]/|^---\s+[ab]/|`+
		`^##\[(?:group|endgroup)\]|^(?:Step|Stage|Phase)\s+\d+(?:/\d+)?\b|`+
		`^\[(?:Step|Stage|Phase)\s+\d+|^#{1,3}\s+\S`+
		`)`, 0)
	r.echo = c(`(?:^|[;&\n]|&&|\|\|)\s*(?:echo|printf)\s+(?:-e\s+|-n\s+)?(?:'([^'\n]{2,120})'|\"([^\"\n]{2,120})\"|([A-Za-z0-9_=.:/#-]{3,120}))`, 0)
	r.timestamp = c(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`, 0)
	r.hexRun = c(`\b(?:0x)?[0-9a-fA-F]{7,64}\b`, 0)
	r.path = c(`(?:(?:/[\w.+-]+){2,}|[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)`, 0)
	r.numberRe = c(`\d+(?:\.\d+)?`, 0)
	if firstErr != nil {
		return nil
	}
	return r
})

// large_output_policy._ANSI_RE (narrower than bash_compress._strip_ansi).
var ptLargeANSI = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func ptLargeBinaryLike(text string) bool {
	if strings.Contains(text, "\x00") {
		return true
	}
	sample := ptLargeANSI.ReplaceAllString(pyHead(text, 4096), "")
	if sample == "" {
		return false
	}
	ctrl, bad := 0, 0
	for _, r := range sample {
		if r < 32 && r != '\t' && r != '\n' && r != '\r' {
			ctrl++
		}
		if r == '�' {
			bad++
		}
	}
	n := float64(pyStrLen(sample))
	return float64(ctrl)/n > 0.10 || float64(bad)/n > 0.15
}

// ptLargeExcluded is is_condition4_excluded.
func ptLargeExcluded(re *ptLargeRegexps, command string) bool {
	if pyStrip(command) == "" {
		return true
	}
	if _, err := ptShlexSplit(command); err != nil {
		return true
	}
	for _, p := range re.excluded {
		if pySearch(p, command) != nil {
			return true
		}
	}
	for _, m := range pyFindAll(re.gitDiff, command) {
		if args, _, _, _ := pyreGroup(m, 1); !strings.Contains(args, "--stat") {
			return true
		}
	}
	gate := ptGateRegex()
	return gate != nil && ptHasExplicitOutputLimit(gate, command)
}

// ptLargePreview is evaluate() up to preview_body ("" = pass the output raw).
func ptLargePreview(re *ptLargeRegexps, command, cleaned, key string) string {
	if len(cleaned) < 16384 {
		return ""
	}
	lines := pySplitlines(cleaned)
	total := len(lines)
	if total < 200 || pySearch(re.failure, cleaned) != nil {
		return ""
	}
	shapes := make([]string, total)
	for i, line := range lines {
		s := pyStrip(line)
		s = pySub(re.timestamp, s, func(*regexp2.Match) string { return "<TS>" }, 0)
		s = pySub(re.hexRun, s, func(*regexp2.Match) string { return "<HEX>" }, 0)
		s = pySub(re.path, s, func(*regexp2.Match) string { return "<PATH>" }, 0)
		s = pySub(re.numberRe, s, func(*regexp2.Match) string { return "<N>" }, 0)
		shapes[i] = pyHead(s, 80)
	}
	type run struct{ from, to int }
	var runs []run
	repeated := 0
	for i := 0; i < total; {
		j := i + 1
		for j < total && shapes[j] == shapes[i] && shapes[i] != "" {
			j++
		}
		if j-i >= 5 {
			runs = append(runs, run{i, j - 1})
			repeated += j - i
		}
		i = j
	}
	if len(runs) == 0 || float64(repeated)/float64(total) < 0.60 {
		return ""
	}
	markers := map[string]bool{}
	for _, m := range pyFindAll(re.echo, command) {
		val := ""
		for g := 1; g <= 3 && val == ""; g++ {
			val, _, _, _ = pyreGroup(m, g)
		}
		val = pyStrip(strings.ReplaceAll(val, `\n`, ""))
		if pyStrLen(val) >= 2 {
			markers[val] = true
		}
	}
	kept := make([]bool, total)
	for i := range kept {
		kept[i] = i < 40 || i >= total-40
		if !kept[i] {
			s := pyStrip(lines[i])
			kept[i] = s != "" && (markers[s] || pySearch(re.header, s) != nil)
		}
	}
	hide := map[int]int{} // first hidden line -> last hidden line
	for _, r := range runs {
		start := -1
		for i := r.from; i <= r.to; i++ {
			if !kept[i] {
				if start < 0 {
					start = i
				}
			} else if start >= 0 {
				if i-start >= 2 {
					kept[start] = true // one sample line per hidden run
					hide[start+1] = i - 1
				}
				start = -1
			}
		}
		if start >= 0 && r.to-start+1 >= 2 {
			kept[start] = true
			hide[start+1] = r.to
		}
	}
	if len(hide) == 0 {
		return ""
	}
	var out []string
	for i := 0; i < total; {
		if end, ok := hide[i]; ok {
			out = append(out, fmt.Sprintf(`[lines %d-%d hidden: %d lines matching "%s"; expand %s]`,
				i+1, end+1, end-i+1, strings.ReplaceAll(shapes[i], `"`, "'"), key))
			i = end + 1
			continue
		}
		out = append(out, lines[i])
		i++
	}
	return strings.Join(out, "\n")
}

// ptLargePlan is handle_post_tool_use; a nil job means the output stays raw.
// The caller has checked the opt-in, a zero exit and an empty stderr.
func ptLargePlan(command, stdout, sessionEnv string) (*ptBuildJob, bool) {
	if len(stdout) < 16384 || strings.Contains(stdout, "[Full result archived") || strings.Contains(stdout, "[bash_compress]") ||
		strings.Contains(stdout, "[large_output_policy:") || ptLargeBinaryLike(stdout) {
		return nil, true
	}
	re, eg := ptLargeRegex(), ptEmitGateRegex()
	if re == nil || eg == nil {
		return nil, false
	}
	if ptLargeExcluded(re, command) {
		return nil, true
	}
	cleaned := ptLargeANSI.ReplaceAllString(stdout, "")
	key := ptSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	preview := ptLargePreview(re, command, cleaned, key)
	if preview == "" {
		return nil, true
	}
	expand, ok := ptExpandCommand(key)
	if !ok {
		return nil, false
	}
	withPointer := ptBuildArchivePointer(preview, pyStrLen(stdout), expand)
	before := ptEstimateTokens(cleaned)
	saved := before - ptEstimateTokens(withPointer)
	if before <= 0 || saved < 500 || float64(saved)/float64(before) < 0.30 {
		return nil, true
	}
	sid := sessionEnv
	if sid == "" {
		sid = "unknown"
	}
	if !ptSessionIDOK(sid) {
		return nil, true // no archive for a session id like this: leave the output alone
	}
	if _, ok := redactCredentials(stdout, false); !ok {
		return nil, false
	}
	red, ok := redactCredentials(command, false)
	if !ok || !ptCompressionLogSure() {
		return nil, false
	}
	var zero int64
	j := &ptBuildJob{archive: true, sid: sid, key: key, feature: "large_output_policy", logCommand: pyHead(red, 100),
		cleaned: cleaned, stdout: stdout}
	j.candidate = ptGateOrNone(eg, stdout, withPointer, j.feature, "Bash", command, &zero, true)
	if j.candidate != "" {
		j.removedToks = max(0, ptTokensOf(cleaned)-ptTokensOf(j.candidate))
	}
	return j, true
}

// ptShadowPlan is shadow_measure for the effective command of a chain.
func ptShadowPlan(command, effective, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv string) (*ptCompressionEvent, bool) {
	if !ptErrGateRegex() {
		return nil, false
	}
	if ptLooksLikeFailureBC(exitCode, exitNonZero, stderr) {
		return nil, true
	}
	cleaned := ptStripANSI(stdout)
	if ptStdoutHasErrorPatterns(cleaned, false) {
		return nil, true
	}
	compressed, ok := ptCompressBash(effective, cleaned, exitCode, exitNonZero, stderr)
	if !ok {
		return nil, false
	}
	orig, comp := ptEstimateTokens(cleaned), ptEstimateTokens(compressed)
	if compressed == "" || compressed == cleaned || orig == 0 || 1.0-float64(comp)/float64(orig) < 0.10 {
		return nil, true
	}
	red, ok := redactCredentials(command, false)
	if !ok || !ptCompressionLogSure() {
		return nil, false
	}
	return &ptCompressionEvent{feature: "post_run_classify_shadow", sessionID: sessionEnv, commandPattern: pyHead(red, 100),
		tier: "opportunity", detail: "shadow", qualityPreserved: true, originalTokens: orig, compressedTokens: comp}, true
}
