package posttool

// pt_emitgate.go: bash_compress slice 4b-1b, emit_safety_gate.gate_or_raw
// (classify_output, the replay-v2 "is anything critical hidden / is the
// hiding declared" check) for the Bash compression paths. Callers have
// checked the texts with pyx.UnicodeRisky.

import (
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

type ptEmitRe struct {
	cdPrefix, searchMatchLine, plainPath, searchDiag, expandCmd       *regexp2.Regexp
	critTraceback, critExit, critFailTest, critPanic, critError       *regexp2.Regexp
	critNonError, benignZero, declPlace, singleOmit, critSearchStrict *regexp2.Regexp
	token, linenoToken                                                *regexp2.Regexp
	declCount                                                         []*regexp2.Regexp
}

var (
	ptEGOnce sync.Once
	ptEG     *ptEmitRe
	ptAnsiEG = pyx.LazyRe("\x1b\\[[0-9;]*[A-Za-z]")
	ptDigits = pyx.LazyRe(`[0-9]+`)
)

func EmitGateRegex() *ptEmitRe {
	ptEGOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyx.ReCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		nouns := `(?:matches?|lines?|files?|rows?|records?|items?|entries|results?|notes?|chars?)`
		r := &ptEmitRe{
			cdPrefix:        c(`^(?:cd\s+\S+\s*(?:&&|;)\s*)+`, 0),
			searchMatchLine: c(`^(?:[A-Za-z]:)?[\w./@+-]+\.[A-Za-z0-9]{1,10}:\d+[:\-]`, 0),
			plainPath:       c(`^(?:[A-Za-z]:)?[\w./@+-]+/[\w./@+-]+\.[A-Za-z0-9]{1,10}$`, 0),
			searchDiag:      c(`^(?:grep|rg|egrep|fgrep|git|find|ag):\s+`, pyx.ReI),
			expandCmd:       c(`(?:measure\.py["']?\s+(?:--runtime\s+\S+\s+)?|(?:tokopt|`+platform.LegacyBinName+`)(?:\.exe)?["']?\s+)expand\s+([a-zA-Z0-9_-]{8,})`, 0), // + the binary form (ex_pointer.go), and its former name
			critTraceback: c(`traceback \(most recent call last\)|^\s*file ".+", line \d+|`+
				`^\s*at\s+\S+\s+\([^)]+:\d+:\d+\)|^goroutine \d+ \[`, pyx.ReI),
			critExit: c(`\b(?:exit(?:ed with)?|return(?:ed)?)\s+(?:code|status)\s+[1-9]\d*\b|`+
				`^error:\s*exit code\s+[1-9]\d*\b`, pyx.ReI),
			critFailTest: c(`^FAILED\b|^\s*FAIL(?:\s+[\w./-]+|:)|^--- FAIL:|`+
				`\b[1-9]\d*\s+failed\b|\bAssertionError\b|[✗✕✖]\s+`, 0),
			critPanic: c(`\b(?:fatal|panic|panicked|segfault|segmentation fault|core dumped|out of memory)\b`, pyx.ReI),
			critError: c(`(?:[A-Za-z_][A-Za-z0-9_]*(?:Error|Exception)\b|\b(?:error|errors|exception|failed|failure|failures)\b)`, pyx.ReI),
			critNonError: c(`(?:`+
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
			benignZero: c(`\b(?:0|no|zero|without)\s+(?:errors?|failures?|failed)\b|`+
				`\b(?:error_count|errors|failures|failed)\s*[:=]\s*0\b`, pyx.ReI),
			declPlace: c(`\b(?:in\s+[\w./@+-]+|lines?\s+\d+(?:\s*[-–]\s*\d+)?|rows?\s+\d+(?:\s*[-–]\s*\d+)?|`+
				`records?\s+\d+(?:\s*[-–]\s*\d+)?|middle|tail|head|after\s+line|remaining|section|`+
				`more\s+files?\s+with\s+matches|omitted\s+from|non-file\s+lines?|folder\(s\)|`+
				`between\s+head|capped)\b`, pyx.ReI),
			singleOmit: c(`\b(\d[\d,]*)\s+(?:more\s+lines?|(?:middle\s+)?lines?\s+(?:omitted|hidden|elided|collapsed|archived))\b`, pyx.ReI),
			critSearchStrict: c(`traceback \(most recent call last\)|^\s*file ".+", line \d+|`+
				`^\s*at\s+\S+\s+\([^)]+:\d+:\d+\)|^goroutine \d+ \[|`+
				`\b(?:exit(?:ed with)?|return(?:ed)?)\s+(?:code|status)\s+[1-9]\d*\b|`+
				`^error:\s*exit code\s+[1-9]\d*\b|`+
				`\b(?:fatal|panic|panicked|segfault|segmentation fault|core dumped|out of memory)\b`, pyx.ReI),
			token:       c(`[^\s,;:'"()\[\]{}]+`, 0),
			linenoToken: c(`(?:^|[:\s])(\d+):|:(\d+)\b`, 0),
		}
		for _, p := range []string{
			`\b(\d[\d,]*)\s+(?:more\s+)?(?:[\w/-]+\s+){0,3}` + nouns + `\s+(?:omitted|hidden|skipped|elided|truncated|collapsed|archived)\b`,
			`\b(\d[\d,]*)\s+more\s+(?:[\w/-]+\s+){0,2}` + nouns + `\b`,
			`\b(?:omitted|hidden|skipped|elided|collapsed|archived)\s+(\d[\d,]*)\s+(?:[\w/-]+\s+){0,2}` + nouns + `\b`,
			`\bshowing\s+(\d[\d,]*)\s+of\s+(\d[\d,]*)\b`,
			`\+(\d[\d,]*)\s+more\b`,
			`\b(\d[\d,]*)\s+of\s+(\d[\d,]*)\s+(?:lines?|matches?|rows?|records?|files?)\b`,
			`\[lines\s+\d+-\d+\s+hidden:\s*(\d[\d,]*)\s+lines\s+matching\b`,
		} {
			r.declCount = append(r.declCount, c(p, pyx.ReI))
		}
		if firstErr == nil {
			ptEG = r
		}
	})
	return ptEG
}

var ptSearchCmds = map[string]bool{"grep": true, "rg": true, "egrep": true, "fgrep": true, "ag": true, "find": true, "ls": true, "fd": true}

func ptIsSearchContext(re *ptEmitRe, feature, tool, command, comp string) bool {
	if tool == "Grep" || tool == "Glob" || ptIn(feature, "builtin_grep", "builtin_glob", "bash_search_noise_fold", "cmd_git_ls") {
		return true
	}
	if ptHasPrefixAny(comp, []string{"[Search results:", "[Grep ", "Grep files", "Glob files"}) {
		return true
	}
	if tool == "Bash" && command != "" {
		s := pyx.StripSpace(command)
		if m := pyx.ReMatch(re.cdPrefix, s); m != nil {
			s = pyx.RuneSliceFrom(s, m.RuneIndex+m.RuneLength)
		}
		words := strings.FieldsFunc(s, pyx.IsPySpace)
		if len(words) > 0 && (ptSearchCmds[words[0]] || (words[0] == "git" && len(words) > 1 && ptIn(words[1], "grep", "ls-files"))) {
			return true
		}
	}
	return false
}

type ptCompIndex struct {
	lines, prefix80, tokens map[string]bool
	lineno                  map[string][]string
}

func ptBuildCompIndex(re *ptEmitRe, comp string) *ptCompIndex {
	ix := &ptCompIndex{lines: map[string]bool{}, prefix80: map[string]bool{}, tokens: map[string]bool{}, lineno: map[string][]string{}}
	for _, raw := range pyx.SplitLines(comp) {
		s := pyx.StripSpace(raw)
		if s == "" {
			continue
		}
		ix.lines[s] = true
		if pyx.RuneLen(s) > 80 {
			ix.prefix80[pyx.RuneHead(s, 80)] = true
		}
		for _, m := range pyx.ReFindAll(re.token, s) {
			tok := m.String()
			ix.tokens[tok] = true
			if i := strings.LastIndex(tok, "/"); i >= 0 {
				ix.tokens[tok[i+1:]] = true
			}
			if i := strings.Index(tok, ":"); i >= 0 {
				head := tok[:i]
				if head != "" {
					ix.tokens[head] = true
					if j := strings.LastIndex(head, "/"); j >= 0 {
						ix.tokens[head[j+1:]] = true
					}
				}
			}
		}
		low := pyx.Lower(s)
		for _, m := range pyx.ReFindAll(re.linenoToken, s) {
			l, _, _, ok1 := pyx.PyreGroup(m, 1)
			if !ok1 || l == "" {
				l, _, _, _ = pyx.PyreGroup(m, 2)
			}
			if l == "" {
				continue
			}
			if len(ix.lineno[l]) < 8 {
				ix.lineno[l] = append(ix.lineno[l], low)
			}
		}
	}
	return ix
}

func ptLineVisible(re *ptEmitRe, line string, ix *ptCompIndex, isSearch bool, feature string) bool {
	if ix.lines[line] {
		return true
	}
	if pyx.RuneLen(line) > 80 && ix.prefix80[pyx.RuneHead(line, 80)] {
		return true
	}
	if pyx.ReMatch(re.searchMatchLine, line) != nil {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 {
			fname, lno, body := parts[0], parts[1], pyx.StripSpace(parts[2])
			base := fname
			if i := strings.LastIndex(fname, "/"); i >= 0 {
				base = fname[i+1:]
			}
			if cands, ok := ix.lineno[lno]; (ix.tokens[fname] || ix.tokens[base]) && ok {
				if body == "" {
					return true
				}
				key := pyx.Lower(pyx.RuneHead(body, 40))
				for _, cnd := range cands {
					if strings.Contains(cnd, key) {
						return true
					}
				}
			}
		}
	}
	last := line
	if i := strings.LastIndex(line, "/"); i >= 0 {
		last = line[i+1:]
	}
	if (pyx.ReMatch(re.plainPath, line) != nil || (isSearch && strings.Contains(line, "/") && !strings.Contains(line, " ")) || feature == "cmd_git_ls") && ix.tokens[last] {
		return true
	}
	if feature == "cmd_git_diff_stat" && strings.Contains(line, "|") {
		left, right, _ := strings.Cut(line, "|")
		fname := pyx.StripSpace(left)
		if i := strings.LastIndex(fname, "/"); i >= 0 {
			fname = fname[i+1:]
		}
		nums := ptDigits().FindAllString(right, -1)
		if fname != "" && ix.tokens[fname] && (len(nums) == 0 || ix.tokens[nums[0]]) {
			return true
		}
	}
	return false
}

func ptCriticalReasons(re *ptEmitRe, line string, isSearch, isGhList, hasSearchStrict bool) []string {
	low := pyx.Lower(line)
	if isGhList && strings.Contains(line, "\t") && (strings.Contains(low, "completed\tsuccess") || strings.Contains(low, "\tsuccess\t")) {
		return nil
	}
	if isSearch {
		if pyx.ReMatch(re.plainPath, line) != nil {
			return nil
		}
		if pyx.ReMatch(re.searchMatchLine, line) != nil {
			if !hasSearchStrict || pyx.ReSearch(re.critSearchStrict, line) == nil {
				return nil
			}
			var rs []string
			if pyx.ReSearch(re.critTraceback, line) != nil {
				rs = append(rs, "hidden_traceback")
			}
			if pyx.ReSearch(re.critExit, line) != nil {
				rs = append(rs, "hidden_exit_code")
			}
			if pyx.ReSearch(re.critPanic, line) != nil {
				rs = append(rs, "hidden_panic_fatal")
			}
			return rs
		}
		if !(pyx.ReMatch(re.searchDiag, line) != nil || (hasSearchStrict && pyx.ReSearch(re.critSearchStrict, line) != nil) ||
			pyx.ReSearch(re.critNonError, line) != nil) {
			return nil
		}
	}
	var rs []string
	if pyx.ReSearch(re.critTraceback, line) != nil {
		rs = append(rs, "hidden_traceback")
	}
	if pyx.ReSearch(re.critExit, line) != nil {
		rs = append(rs, "hidden_exit_code")
	}
	if pyx.ReSearch(re.critFailTest, line) != nil {
		rs = append(rs, "hidden_failing_test")
	}
	if pyx.ReSearch(re.critPanic, line) != nil {
		rs = append(rs, "hidden_panic_fatal")
	}
	if len(rs) == 0 && pyx.ReSearch(re.critNonError, line) != nil {
		rs = append(rs, "hidden_error")
	}
	if len(rs) == 0 && pyx.ReSearch(re.critError, line) != nil && pyx.ReSearch(re.benignZero, line) == nil {
		rs = append(rs, "hidden_error")
	}
	return rs
}

func ptCommaInt(s string) int {
	n, _ := strconv.Atoi(strings.ReplaceAll(s, ",", ""))
	return n
}

func ptCheckDeclaration(re *ptEmitRe, comp string, hiddenNonempty, hiddenRaw int, requireExpand bool) []string {
	var rs []string
	if requireExpand && pyx.ReSearch(re.expandCmd, comp) == nil {
		rs = append(rs, "missing_expand_cmd")
	}
	var counts []int
	for _, rx := range re.declCount {
		for _, m := range pyx.ReFindAll(rx, comp) {
			g1, _, _, _ := pyx.PyreGroup(m, 1)
			if g2, _, _, ok := pyx.PyreGroup(m, 2); ok && rx.GetGroupNumbers()[len(rx.GetGroupNumbers())-1] >= 2 {
				counts = append(counts, max(0, ptCommaInt(g2)-ptCommaInt(g1)))
			} else {
				counts = append(counts, ptCommaInt(g1))
			}
		}
	}
	allZero := true
	for _, c := range counts {
		if c != 0 {
			allZero = false
		}
	}
	switch {
	case len(counts) == 0:
		rs = append(rs, "missing_hidden_count")
	case allZero && hiddenNonempty > 0:
		rs = append(rs, "inaccurate_hidden_count")
	default:
		single := MatchStrs(re.singleOmit, comp, 1)
		low := pyx.Lower(comp)
		breakdown := false
		for _, k := range []string{"more matches", "more files", "folded noisy", "[git log:"} {
			if strings.Contains(low, k) {
				breakdown = true
			}
		}
		if len(single) == 1 && !breakdown && len(counts) == 1 {
			claimed := ptCommaInt(single[0])
			tol := max(3, int(0.15*float64(max(hiddenNonempty, hiddenRaw))))
			if ptAbs(claimed-hiddenRaw) > tol && ptAbs(claimed-hiddenNonempty) > tol {
				rs = append(rs, "inaccurate_hidden_count")
			}
		}
	}
	if pyx.ReSearch(re.declPlace, comp) == nil {
		rs = append(rs, "missing_hidden_place")
	}
	return rs
}

func ptAbs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// ClassifyOutput is emit_safety_gate.classify_output: ok = VISIBLE_OK or
// RECOVERABLE_DECLARED; reasons sorted.
func ClassifyOutput(re *ptEmitRe, original, compressed, feature, tool, command string, exitCode *int64, requireExpand bool) (bool, []string) {
	if original == "" || compressed == "" {
		return true, nil
	}
	if ptIn(feature, "rerun_dedupe", "crossturn_dedup") {
		for _, s := range []string{"identical to previous run", "identical to your previous", "same as previous run", "same as your previous"} {
			if strings.Contains(compressed, s) {
				return true, nil
			}
		}
	}
	if feature == "bash_reread_unchanged" && strings.Contains(compressed, "is unchanged since your earlier full read in this session") {
		return true, nil
	}
	comp := compressed
	if strings.Contains(compressed, "\x1b") {
		comp = ptAnsiEG().ReplaceAllString(compressed, "")
	}
	compLow := pyx.Lower(comp)
	ix := ptBuildCompIndex(re, comp)
	isSearch := ptIsSearchContext(re, feature, tool, command, comp)
	isGhList := feature == "cmd_gh_list" || (tool == "Bash" && strings.HasPrefix(pyx.StripSpace(command), "gh "))
	hasANSI := strings.Contains(original, "\x1b")
	hasSearchStrict := true
	if isSearch {
		hasSearchStrict = pyx.ReSearch(re.critSearchStrict, original) != nil
	}
	crit := map[string]bool{}
	hidden := 0
	origLines := pyx.SplitLines(original)
	for _, raw := range origLines {
		line := raw
		if hasANSI {
			line = ptAnsiEG().ReplaceAllString(line, "")
		}
		line = pyx.StripSpace(line)
		if line == "" || ptLineVisible(re, line, ix, isSearch, feature) {
			continue
		}
		hidden++
		rs := ptCriticalReasons(re, line, isSearch, isGhList, hasSearchStrict)
		if len(rs) == 0 {
			continue
		}
		if strings.Contains(comp, line) || (pyx.RuneLen(line) > 80 && strings.Contains(comp, pyx.RuneHead(line, 80))) {
			continue
		}
		core := line
		if i := strings.Index(line, ": "); i >= 0 {
			core = line[i+2:]
		}
		core = pyx.StripSpace(pyx.RuneHead(core, 60))
		if !(core != "" && pyx.RuneLen(core) >= 12 && strings.Contains(compLow, pyx.Lower(core))) {
			for _, r := range rs {
				crit[r] = true
			}
		}
	}
	if exitCode != nil && *exitCode != 0 && hidden > 0 {
		ec := strconv.FormatInt(*exitCode, 10)
		if !strings.Contains(compLow, "exit code "+ec) && !strings.Contains(compLow, "exit status "+ec) {
			crit["hidden_exit_code"] = true
		}
	}
	if len(crit) > 0 {
		var out []string
		for r := range crit {
			out = append(out, r)
		}
		sort.Strings(out)
		return false, out
	}
	if hidden == 0 {
		return true, nil
	}
	hiddenRaw := max(hidden, len(origLines)-len(pyx.SplitLines(comp)))
	decl := ptCheckDeclaration(re, comp, hidden, hiddenRaw, requireExpand)
	return len(decl) == 0, decl
}

// ptGateOrRaw is emit_safety_gate.gate_or_raw.
func ptGateOrRaw(re *ptEmitRe, original, compressed, feature, tool, command string, exitCode *int64, requireExpand bool) string {
	if compressed == "" || compressed == original {
		return original
	}
	if ok, _ := ClassifyOutput(re, original, compressed, feature, tool, command, exitCode, requireExpand); ok {
		return compressed
	}
	return original
}
