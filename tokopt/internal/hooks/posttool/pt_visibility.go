package posttool

// pt_visibility.go: bash_compress slice 4b-1, the shared safety layers:
// visibility_rule (is_error_or_failure_line, find_missing_critical_lines,
// compress_generic_exact, enforce_visibility_and_exact_hidden,
// enforce_baseline_safe), preserved_reinject, bash_compress._unicode_safe_head
// and archive_result.build_archive_pointer. Callers have checked the texts
// with pyx.UnicodeRisky (the patterns use Unicode \b, \w, \s and
// re.I on non-ASCII words).

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

type ptVisRegexps struct {
	exceptionName, nonzeroExit, strictError, generalError, benignZero, nonErrorFailure, strictPanic *regexp2.Regexp
	fastStrict, genericOmit, diffMore, anyDeclaredHide, warnWord, warningLine, pyFrame              *regexp2.Regexp
}

var (
	ptVisOnce sync.Once
	ptVisRe   *ptVisRegexps
)

func VisRegex() *ptVisRegexps {
	ptVisOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyx.ReCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptVisRegexps{
			pyFrame:       c(`^\s*File\s+"[^"]+",\s+line\s+\d+`, 0),
			exceptionName: c(`\b[A-Z][A-Za-z0-9_]*(?:Error|Exception|Fault|Panic|Failure)\b`, 0),
			nonzeroExit: c(`(?i)(?:`+
				`\bexit(?:ed)?(?:\s+with)?(?:\s+(?:code|status))?\s*[:=]?\s*[1-9]\d*\b|`+
				`\breturn(?:ed)?\s+(?:exit\s+)?(?:code|status)\s*[:=]?\s*[1-9]\d*\b|`+
				`\bexit[_-]?(?:code|status)\s*[:=]\s*[1-9]\d*\b|`+
				`\bprocess\s+completed\s+with\s+exit\s+code\s+[1-9]\d*\b`+
				`)`, 0),
			strictError: c(`(?:`+
				`Traceback \(most recent call last\):|`+
				`^\s*File \"[^\"]+\", line \d+|`+
				`^\s+at\s+\S+\s*\([^)]+:\d+|`+
				`^Caused by:|`+
				`^\s*goroutine \d+|`+
				`##\[error\]|`+
				`\bpanicked at\b|`+
				`(?i:\b(?:panic|fatal(?:\s+error)?)\s*:)|`+
				`^\s*--- FAIL:\s+|`+
				"^FAIL\\t\\S+|"+
				`^test .+? \.\.\. FAILED\s*$|`+
				`^\s*not ok \d+\s+-|`+
				`^\s*[X✗✖]\s+`+
				`)`, 0),
			generalError: c(`(?:`+
				`##\[(?:error|warning)\]|`+
				`(?i:\b(?:error|errors|err!|fatal|panic|panicked|fail|failed|failing|`+
				`failure|failures|exception|traceback|segfault|aborted|oomkilled|`+
				`crashloopbackoff|imagepullbackoff|evicted|unhealthy|timed\s+out|timeout|`+
				`permission\s+denied|access\s+denied|connection\s+refused)\b)|`+
				`^\s*E\s+(?:assert\b|[A-Z][A-Za-z0-9_]*(?:Error|Exception))|`+
				`(?i:\b(?:fehler|erreur|errore|ошибка|fout|fel|virhe|hiba|hata|erro|blad|l`+"\u1ed7"+`i)\s*[:：])|`+
				`错误\s*[:：]|錯誤\s*[:：]|エラー\s*[:：]|오류\s*[:：]|`+
				"\u0e02\u0e49\u0e2d\u0e1c\u0e34\u0e14\u0e1e\u0e25\u0e32\u0e14|"+
				"\u05e9\u05d2\u05d9\u05d0\u05d4|"+
				"\u062e\u0637\u0623|"+
				"\u062e\u0637\u0627"+
				`)`, 0),
			benignZero: c(`\b(?:0|no|zero|without)\s+(?:errors?|failures?|failed)\b|`+
				`\b(?:error_count|errors|failures|failed)\s*[:=]\s*0\b`, pyx.ReI),
			nonErrorFailure: c(`(?:`+
				`(?i:\bcommand\s+not\s+found\b)|`+
				`(?i:\bno\s+such\s+file\s+or\s+directory\b)|`+
				`^CONFLICT\b|(?i:\bmerge\s+conflict\b)|`+
				`\[rejected\]|`+
				`^\s*Killed(?:\s|$|:)|\bKilled:\s*\d+|`+
				`(?i:\bexceeded\s+its\s+progress\s+deadline\b)|`+
				`(?i:\bno\s+space\s+left\s+on\s+device\b)|`+
				`(?i:\baddress\s+already\s+in\s+use\b)|`+
				`(?i:\bread-only\s+file\s+system\b)|`+
				`(?i:\bcannot\s+(?:access|open|create|remove)\b)|`+
				`(?i:\b(?:could|unable)\s+to\s+resolve\b)`+
				`)`, 0),
			strictPanic: c(`\b(?:fatal|panic|panicked|segfault|segmentation fault|core dumped|out of memory)\b`, pyx.ReI),
			fastStrict: c(`traceback|file \"|at \S+\s*\(|caused by:|goroutine \d+|##\[error\]|`+
				`panicked|panic|fatal|segfault|segmentation fault|core dumped|out of memory|`+
				"--- fail:|fail\\t|\\.\\.\\. failed|not ok \\d+|exit|return", pyx.ReI),
			genericOmit: c(`(?m)^\.\.\.\s+(\d+)\s+lines?\s+omitted(?:\s*\([^)]*\))?\s*\.\.\.$`, 0),
			diffMore:    c(`(?m)^\.\.\.\s+\((\d+)\s+more\s+lines,\s+([^)]+)\)$`, 0),
			anyDeclaredHide: c(`(?i)(?:`+
				`\.\.\.\s*\(?\d+\s+(?:more\s+)?(?:lines?|matches?|files?|items?|entries|stack frames|non-file lines|preamble lines|extra lines)\b|`+
				`\b\d+\s+(?:more\s+)?(?:lines?|matches?|files?|items?|entries)\s+(?:omitted|hidden|archived|truncated)\b|`+
				`\[Folded noisy matches:\s*\d+|`+
				`\[large_output_policy:\s*\d+\s+of\s+\d+\s+lines\s+hidden|`+
				`plus\s+\d+\s+more\s+files\s+with\s+matches`+
				`)`, 0),
			warnWord:    c(`(?i)\bwarn(?:ing)?s?\b`, 0),
			warningLine: c(`(?i)\bwarn(?:ing)?s?\b|\b[A-Za-z]+Warning\b`, 0),
		}
		if firstErr == nil {
			ptVisRe = r
		}
	})
	return ptVisRe
}

func ptBlank(s string) bool { return pyx.StripSpace(s) == "" }

// ptIsStrictCriticalLine is visibility_rule.is_strict_critical_line.
func ptIsStrictCriticalLine(re *ptVisRegexps, line string) bool {
	if ptBlank(line) {
		return false
	}
	return pyx.ReSearch(re.strictError, line) != nil || pyx.ReSearch(re.nonzeroExit, line) != nil || pyx.ReSearch(re.strictPanic, line) != nil
}

// IsErrorOrFailureLine is visibility_rule.is_error_or_failure_line.
func IsErrorOrFailureLine(re *ptVisRegexps, line string, strictOnly, includeFrames bool) bool {
	if ptBlank(line) {
		return false
	}
	if !includeFrames && pyx.ReMatch(re.pyFrame, line) != nil {
		return false
	}
	if pyx.ReSearch(re.exceptionName, line) != nil || pyx.ReSearch(re.nonzeroExit, line) != nil ||
		pyx.ReSearch(re.strictError, line) != nil || pyx.ReSearch(re.nonErrorFailure, line) != nil {
		return true
	}
	if strictOnly || pyx.ReSearch(re.benignZero, line) != nil {
		return false
	}
	return pyx.ReSearch(re.generalError, line) != nil
}

// ptFormatLineRange is format_line_range.
func ptFormatLineRange(nums []int) string {
	if len(nums) == 0 {
		return ""
	}
	lo, hi := nums[0], nums[0]
	for _, n := range nums {
		lo, hi = min(lo, n), max(hi, n)
	}
	if lo == hi {
		return fmt.Sprintf("line %d", lo)
	}
	return fmt.Sprintf("lines %d-%d", lo, hi)
}

// ptFormatLineRanges is format_line_ranges.
func ptFormatLineRanges(nums []int) string {
	if len(nums) == 0 {
		return ""
	}
	set := map[int]bool{}
	var u []int
	for _, n := range nums {
		if !set[n] {
			set[n] = true
			u = append(u, n)
		}
	}
	sort.Ints(u)
	var parts []string
	start, prev := u[0], u[0]
	flush := func() {
		if start == prev {
			parts = append(parts, fmt.Sprintf("line %d", start))
		} else {
			parts = append(parts, fmt.Sprintf("lines %d-%d", start, prev))
		}
	}
	for _, n := range u[1:] {
		if n == prev+1 {
			prev = n
			continue
		}
		flush()
		start, prev = n, n
	}
	flush()
	return strings.Join(parts, ", ")
}

func ptLineSet(text string) map[string]bool {
	set := map[string]bool{}
	for _, l := range pyx.SplitLines(text) {
		set[l] = true
		set[pyx.StripSpace(l)] = true
	}
	return set
}

type ptNumLine struct {
	N    int
	Line string
}

// FindMissingCritical is find_missing_critical_lines.
func FindMissingCritical(re *ptVisRegexps, raw, compressed string, isSearch, strictOnly bool) []ptNumLine {
	if raw == "" {
		return nil
	}
	hasStrict := pyx.ReSearch(re.fastStrict, raw) != nil
	set := ptLineSet(compressed)
	var missing []ptNumLine
	for i, line := range pyx.SplitLines(raw) {
		st := pyx.StripSpace(line)
		if st == "" {
			continue
		}
		if isSearch && ptIsSearchMatchLine(line) {
			if !hasStrict || !ptIsStrictCriticalLine(re, line) {
				continue
			}
		} else if !IsErrorOrFailureLine(re, line, strictOnly, true) {
			continue
		}
		if set[line] || set[st] {
			continue
		}
		if !strings.Contains(compressed, line) && !strings.Contains(compressed, st) {
			missing = append(missing, ptNumLine{i + 1, line})
		}
	}
	return missing
}

// ptCompressGenericExact is compress_generic_exact(text, head_n, tail_n).
func ptCompressGenericExact(re *ptVisRegexps, text string, headN, tailN int) string {
	lines := pyx.SplitLines(text)
	type item struct {
		rendered   string
		start, end int
	}
	var col []item
	runVal, runSet, runStart, runCount := "", false, 1, 0
	flush := func(end int) {
		if !runSet {
			return
		}
		r := runVal
		if runCount > 1 {
			r = fmt.Sprintf("%s  (x%d)", runVal, runCount)
		}
		col = append(col, item{r, runStart, end})
	}
	for i, ln := range lines {
		idx := i + 1
		if runSet && ln == runVal {
			runCount++
			continue
		}
		flush(idx - 1)
		runVal, runSet, runStart, runCount = ln, true, idx, 1
	}
	flush(len(lines))
	if len(col) <= headN+tailN {
		out := make([]string, len(col))
		for i, it := range col {
			out[i] = it.rendered
		}
		return strings.Join(out, "\n")
	}
	head, tail, middle := col[:headN], col[len(col)-tailN:], col[headN:len(col)-tailN]
	var kept []string
	var omitted []int
	for _, it := range middle {
		if IsErrorOrFailureLine(re, it.rendered, false, true) || pyx.ReSearch(re.warnWord, it.rendered) != nil {
			kept = append(kept, it.rendered)
		} else {
			for n := it.start; n <= it.end; n++ {
				omitted = append(omitted, n)
			}
		}
	}
	var out []string
	for _, it := range head {
		out = append(out, it.rendered)
	}
	if len(omitted) > 0 {
		ranges := ptFormatLineRanges(omitted)
		if len(kept) > 0 {
			out = append(out, fmt.Sprintf("... %d lines omitted (%s; kept %d error/warning lines) ...", len(omitted), ranges, len(kept)))
			out = append(out, kept...)
		} else {
			out = append(out, fmt.Sprintf("... %d lines omitted (%s) ...", len(omitted), ranges))
		}
	} else if len(kept) > 0 {
		out = append(out, kept...)
	}
	for _, it := range tail {
		out = append(out, it.rendered)
	}
	return strings.Join(out, "\n")
}

func ptHiddenNos(rawLines []string, shown string) []int {
	set := ptLineSet(shown)
	var hidden []int
	for i, ln := range rawLines {
		st := pyx.StripSpace(ln)
		if st != "" && !set[ln] && !set[st] {
			hidden = append(hidden, i+1)
		}
	}
	return hidden
}

// ptReplaceMatch replaces the rune span of m in s.
func ptReplaceMatch(s string, m *regexp2.Match, repl string) string {
	rs := []rune(s)
	return string(rs[:m.RuneIndex]) + repl + string(rs[m.RuneIndex+m.RuneLength:])
}

// ptEnforceVisibility is enforce_visibility_and_exact_hidden.
func ptEnforceVisibility(re *ptVisRegexps, raw, compressed string, isSearch, skipHidden bool) string {
	if raw == "" || compressed == "" || compressed == raw {
		return compressed
	}
	result := compressed
	if missing := FindMissingCritical(re, raw, result, isSearch, false); len(missing) > 0 {
		var ls []string
		for _, m := range missing {
			ls = append(ls, m.Line)
		}
		result += "\n" + strings.Join(ls, "\n")
	}
	if skipHidden {
		return result
	}
	hidden := ptHiddenNos(pyx.SplitLines(raw), result)
	if len(hidden) == 0 {
		return result
	}
	exact := len(hidden)
	ranges := ptFormatLineRanges(hidden)
	if m := pyx.ReSearch(re.genericOmit, result); m != nil {
		g, _, _, _ := pyx.PyreGroup(m, 1)
		declared, _ := strconv.Atoi(g)
		whole := m.String()
		after := whole
		if i := strings.Index(whole, "omitted"); i >= 0 {
			after = whole[i+len("omitted"):]
		}
		if declared != exact || !strings.Contains(after, "line") {
			result = ptReplaceMatch(result, m, fmt.Sprintf("... %d lines omitted (%s) ...", exact, ranges))
		}
		return result
	}
	if m := pyx.ReSearch(re.diffMore, result); m != nil {
		g, _, _, _ := pyx.PyreGroup(m, 1)
		declared, _ := strconv.Atoi(g)
		stats, _, _, _ := pyx.PyreGroup(m, 2)
		if declared != exact || !strings.Contains(stats, "lines ") {
			result = ptReplaceMatch(result, m, fmt.Sprintf("... (%d more lines, %s, %s)", exact, ranges, stats))
		}
		return result
	}
	if pyx.ReSearch(re.anyDeclaredHide, result) == nil {
		result += fmt.Sprintf("\n... %d lines omitted (%s) ...", exact, ranges)
	}
	return result
}

// ptUnicodeSafeHead is bash_compress._unicode_safe_head.
func ptUnicodeSafeHead(text string, limit int) string {
	rs := []rune(text)
	cut := min(max(0, limit), len(rs))
	if cut == len(rs) {
		return text
	}
	safe := 0
	for b := 1; b <= cut; b++ {
		f := rs[b]
		attaches := unicode.In(f, unicode.Mn, unicode.Mc, unicode.Me, unicode.Cf) || (f >= 0x1F3FB && f <= 0x1F3FF)
		if !attaches && rs[b-1] != 0x200D {
			safe = b
		}
	}
	return string(rs[:safe])
}

// BuildArchivePointer is archive_result.build_archive_pointer with the
// expand command already rendered (refetch_fingerprint.expand_command).
func BuildArchivePointer(preview string, originalChars int, expandCmd string) string {
	return preview + "\n\n[Full result archived (" + pyx.Thousands(originalChars) + " chars) — saved to disk, not lost.\n" +
		"Do NOT re-run the original tool to get this data — read the saved copy by running this in Bash:\n" +
		"    " + expandCmd + "\n]"
}

// ccVisibleChars is the longest Bash output Claude Code shows whole; a longer
// one is replaced by a short stub.
const ccVisibleChars = 30_000

// ptEnforceBaselineSafe is enforce_baseline_safe(text, raw, archive_key)
// with Claude Code's 30,000 / 2,200 character thresholds; pointer is
// build_archive_pointer("", len(raw), key) ("" when there is no key).
func ptEnforceBaselineSafe(re *ptVisRegexps, text, raw string, haveKey bool, pointer string, isSearch bool, stub int) string {
	const threshold = ccVisibleChars // bash_compress passes CC_PERSISTED_OUTPUT_STUB_CHARS (2206) as stub
	rawLen, textLen := pyx.RuneLen(raw), pyx.RuneLen(text)
	capChars := stub
	if rawLen <= threshold {
		capChars = rawLen
	}
	if textLen <= capChars || text == raw {
		return text
	}
	if rawLen <= threshold {
		return raw
	}
	rawLines := pyx.SplitLines(raw)
	var crit []string
	for _, ln := range rawLines {
		if ptBlank(ln) {
			continue
		}
		if isSearch && ptIsSearchMatchLine(ln) {
			if ptIsStrictCriticalLine(re, ln) {
				crit = append(crit, ln)
			}
			continue
		}
		if IsErrorOrFailureLine(re, ln, false, true) {
			crit = append(crit, ln)
		}
	}
	if !haveKey {
		if len(crit) > 0 {
			return raw
		}
		return ptUnicodeSafeHead(text, capChars)
	}
	if pointer == "" || pyx.RuneLen(pointer) >= capChars {
		return raw
	}
	body := text
	if i := strings.Index(body, "\n\n[Full result archived ("); i >= 0 {
		body = body[:i]
	}
	budget := capChars - pyx.RuneLen(pointer)
	if !strings.Contains(body, "\n") && len(crit) == 0 {
		return ptUnicodeSafeHead(body, budget) + pointer
	}
	critBlock := strings.Join(crit, "\n")
	headBudget := budget - 96
	if critBlock != "" {
		headBudget -= pyx.RuneLen(critBlock) + 1
	}
	if headBudget < 80 {
		return raw
	}
	var kept []string
	used := 0
	for _, ln := range pyx.SplitLines(body) {
		add := pyx.RuneLen(ln)
		if len(kept) > 0 {
			add++
		}
		if used+add > headBudget {
			break
		}
		kept = append(kept, ln)
		used += add
	}
	if len(kept) == 0 && len(crit) == 0 {
		return raw
	}
	preview := strings.Join(kept, "\n")
	if len(crit) > 0 {
		var missing []string
		for _, ln := range crit {
			if !strings.Contains(preview, ln) && !strings.Contains(preview, pyx.StripSpace(ln)) {
				missing = append(missing, ln)
			}
		}
		if len(missing) > 0 {
			if preview != "" {
				preview += "\n"
			}
			preview += strings.Join(missing, "\n")
		}
	}
	if hidden := ptHiddenNos(rawLines, preview); len(hidden) > 0 {
		if preview != "" {
			preview += "\n"
		}
		preview += fmt.Sprintf("... %d lines omitted (%s) ...", len(hidden), ptFormatLineRange(hidden))
	}
	cand := preview + pointer
	if pyx.RuneLen(cand) > capChars {
		return raw
	}
	return cand
}

// ptFindPriorityLines is preserved_reinject.find_priority_lines with
// bash_compress._ERROR_STDERR_PATTERNS + _FOREIGN_ERROR_PATTERNS.
func ptFindPriorityLines(re *ptVisRegexps, text string, errPats []*regexp2.Regexp, isSearch bool) map[int]bool {
	out := map[int]bool{}
	for i, line := range pyx.SplitLines(text) {
		if isSearch && ptIsSearchMatchLine(line) {
			continue
		}
		hit := pyx.ReSearch(re.warningLine, line) != nil
		for _, p := range errPats {
			if hit {
				break
			}
			hit = pyx.ReSearch(p, line) != nil
		}
		if hit || IsErrorOrFailureLine(re, line, false, true) {
			out[i] = true
		}
	}
	return out
}

func ptSortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// ptReinject is preserved_reinject.reinject.
func ptReinject(compressed, cleaned string, preserved, priority map[int]bool, summarizer bool) string {
	capN := max(1, min(20, len(pyx.SplitLines(compressed))/5))
	orig := pyx.SplitLines(cleaned)
	present := map[string]bool{}
	for _, l := range pyx.SplitLines(compressed) {
		present[l] = true
	}
	order := ptSortedKeys(priority)
	other := map[int]bool{}
	for k := range preserved {
		if !priority[k] {
			other[k] = true
		}
	}
	order = append(order, ptSortedKeys(other)...)
	var appended []string
	injected, skipped := 0, 0
	for _, idx := range order {
		if idx >= len(orig) {
			continue
		}
		line := orig[idx]
		if present[line] {
			continue
		}
		if !priority[idx] {
			if summarizer && strings.Contains(compressed, pyx.StripSpace(line)) {
				continue
			}
			if injected >= capN {
				skipped++
				continue
			}
			injected++
		}
		appended = append(appended, line)
		present[line] = true
	}
	if len(appended) == 0 {
		return compressed
	}
	if skipped > 0 {
		appended = append(appended, fmt.Sprintf("... %d more credential-bearing lines archived in full original (retrieve via expand key) ...", skipped))
	}
	return compressed + "\n" + strings.Join(appended, "\n")
}
