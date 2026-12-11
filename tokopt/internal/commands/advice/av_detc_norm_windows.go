//go:build windows

package advice

// av_detc_norm_windows.go: deterministic_candidates.py normalisation, inline
// scripts, check-command classification and tool-call keys (_KeyMaker).
//
// Every pattern is the Python raw string verbatim, compiled by pyre (the
// Python-re layer over regexp2), so \w \d \s \b keep Python's Unicode meaning
// and lookarounds/backreferences work. Text reaches these patterns only after
// credential redaction, whose port refuses (hands off) any text holding
// characters whose classification may differ between Go's and CPython's
// Unicode tables (pyx.UnicodeRisky), so the classes agree on everything they see.

import (
	"crypto/sha1"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

const (
	detcInlineSnippetChars = 60   // INLINE_SNIPPET_CHARS
	detcPromptKeyChars     = 300  // PROMPT_KEY_CHARS
	detcInlineReadChars    = 8000 // INLINE_READ_CHARS
	detcCmdMemoMax         = 20000
)

const detcCheckPrefix = `^(?:[A-Za-z_][A-Za-z0-9_]*=\S+\s+)*` +
	`(?:(?:uv|poetry|pipenv|pdm|hatch|rye)\s+run\s+|npx\s+|pnpx\s+|bunx\s+|pnpm\s+exec\s+|yarn\s+|` +
	`python3?(?:\.\d+)?\s+-m\s+|py\s+-3\s+-m\s+)?`

type detcRegexps struct {
	heredoc, quoted, envSecret, email, winPath, posixPath  *regexp2.Regexp
	uuid, datetime, clock, hash, token, number, cdPrefix   *regexp2.Regexp
	ws, envAssign, segSplit, heredocFull, word, interpTok  *regexp2.Regexp
	slash1, slashes, pyFamily, trailingDigits              *regexp2.Regexp
	nodeFlag, rubyFlag, shellFlag                          *regexp2.Regexp
	check, formatCheck, mutating, nonMutating, makeRe      *regexp2.Regexp
	trailingRedirect, chunkSplit, pipeSplit, makeWordSplit *regexp2.Regexp
	sleepSeg                                               *regexp2.Regexp
}

var (
	detcReOnce sync.Once
	detcReVal  *detcRegexps
	detcReErr  string
)

// detcRe compiles the module's patterns once (a pattern pyre cannot translate
// exactly hands off instead of matching differently).
func detcRe() *detcRegexps {
	detcReOnce.Do(func() {
		r := &detcRegexps{}
		c := func(dst **regexp2.Regexp, src string, flags int) {
			re, err := pyx.ReCompile(src, flags)
			if err != nil && detcReErr == "" {
				detcReErr = src
			}
			*dst = re
		}
		c(&r.heredoc, `<<-?\s*['\"]?\w+`, 0)
		c(&r.quoted, `"(?:[^"\\]|\\.)*"|\'[^\']*\'`, 0)
		c(&r.envSecret, `\b([A-Za-z][A-Za-z0-9_]*(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PWD|CREDENTIAL)[A-Za-z0-9_]*)`+
			`=(?:\[CREDENTIAL REDACTED[^\]]*\]|\"[^\"]*\"|'[^']*'|\S+)`, pyx.ReI)
		c(&r.email, `(?<![\w.+-])(?!git@)[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`, 0)
		c(&r.winPath, `(?<![\w\\])(?:[A-Za-z]:[\\/]+|\\{2,}[^\s\\/\"'|;&<>()]+[\\/]+)(?:[^\s\\/\"'|;&<>()]+[\\/]+)*[^\s\\/\"'|;&<>()]*`, 0)
		c(&r.posixPath, `(?<![\w/.\-:<>$\\])(?:~|\$\{?HOME\}?)?/(?!(?:dev|proc|sys)/)(?:[^\s/\"'|;&<>()=]+/+)+[^\s/\"'|;&<>()=]+`, 0)
		c(&r.uuid, `\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`, 0)
		c(&r.datetime, `\b\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2})?)?\b`, 0)
		c(&r.clock, `\b\d{1,2}:\d{2}:\d{2}\b`, 0)
		c(&r.hash, `\b(?=[0-9a-f]*\d)(?=[0-9a-f]*[a-f])[0-9a-f]{7,64}\b`, 0)
		c(&r.token, `\b(?=[A-Za-z0-9_\-]*\d)(?=[A-Za-z0-9_\-]*[A-Za-z])[A-Za-z0-9_\-]{24,}\b`, 0)
		c(&r.number, `(?<![A-Za-z0-9])\d+(?:\.\d+)*(?![A-Za-z0-9])`, 0)
		c(&r.cdPrefix, `^(?:cd\s+\S+\s*(?:&&|;)\s*)+`, 0)
		c(&r.ws, `\s+`, 0)
		c(&r.envAssign, `^[A-Za-z_][A-Za-z0-9_]*=`, 0)
		c(&r.segSplit, `&&|\|\||;|\|`, 0)
		c(&r.heredocFull, `<<<|<<(-?)\s*(['\"]?)(\w+)\2`, 0)
		c(&r.word, `\s*(\"(?:[^\"\\]|\\.)*\"|'[^']*'|\S+)`, 0)
		c(&r.interpTok, `(?:^|(?<=[\s;&|(]))((?:\S*[\\/])?[A-Za-z][A-Za-z0-9._]*)(?=\s)`, 0)
		c(&r.slash1, `[\\/]`, 0)
		c(&r.slashes, `[\\/]+`, 0)
		c(&r.pyFamily, `^(?:python|pypy)[\d.]*$`, 0)
		c(&r.trailingDigits, `[\d.]+$`, 0)
		c(&r.nodeFlag, `-[ep]+`, 0)
		c(&r.rubyFlag, `-[A-Za-z]*[eE][A-Za-z]*`, 0)
		c(&r.shellFlag, `-[A-Za-z]*c[A-Za-z]*`, 0)
		c(&r.check, detcCheckPrefix+
			`(?:pytest|py\.test|tox|nox|unittest|flake8|mypy|pyright|pylint|tsc|eslint|jest|vitest|mocha|`+
			`playwright\s+test|golangci-lint|rspec|rubocop|phpunit|`+
			`(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:test|t|build|lint|typecheck|type-check|check|tsc|ci|test:\S+|lint:\S+|build:\S+|check:\S+)|`+
			`cargo\s+(?:test|build|check|clippy|nextest)|`+
			`go\s+(?:test|build|vet)|`+
			`(?:\./)?gradlew?\s+(?:test|build|check|\S*test\S*)|mvnw?\s+(?:test|verify|package|compile)|`+
			`dotnet\s+(?:test|build)|swift\s+(?:test|build)|`+
			`bundle\s+exec\s+(?:rspec|rake\s+test|rubocop)|rake\s+test|`+
			`ruff(?:\s+check)?|`+
			`(?:\./|bash\s+|sh\s+)[^\s]*(?:test|check|lint)[^\s]*)(?=\s|$)`, 0)
		c(&r.formatCheck, detcCheckPrefix+`(?:black|isort|prettier|biome(?:\s+(?:check|ci))?|ruff\s+format|cargo\s+fmt)(?=\s|$)`, 0)
		c(&r.mutating, `(?:^|\s)(?:--fix|--write|--apply|--unsafe-fixes|-w|--update-snapshots?|-u)(?=\s|$)`, 0)
		c(&r.nonMutating, `(?:^|\s)(?:--check|--diff|-check|--dry-run)(?=\s|$)`, 0)
		c(&r.makeRe, `^(?:[A-Za-z_][A-Za-z0-9_]*=\S+\s+)*g?make(?P<rest>(?:\s+\S+)*)$`, 0)
		c(&r.trailingRedirect, `\s*(?:\d?>\s*/dev/null|2>&1|&>\s*\S+)\s*$`, 0)
		c(&r.chunkSplit, `\s*(?:&&|;)\s*`, 0)
		c(&r.pipeSplit, `(?<!\|)\|(?!\|)`, 0)
		c(&r.makeWordSplit, `[-_:./]+`, 0)
		c(&r.sleepSeg, `(?:^|&&|\|\||;|\|)\s*sleep(?=\s|$)`, 0)
		detcReVal = r
	})
	if detcReErr != "" {
		pyx.PtQFail("deterministic_candidates pattern not translated: " + detcReErr)
	}
	return detcReVal
}

func detcConst(s string) func(*regexp2.Match) string {
	return func(*regexp2.Match) string { return s }
}

// detcGroup is m.group(n) ("" for an unmatched group).
func detcGroup(m *regexp2.Match, n int) string {
	s, _, _, _ := pyx.PyreGroup(m, n)
	return s
}

// detcLower is str.lower() for text compared against ASCII names: U+0130 is
// the one character whose lowercase is two characters (the final-sigma rule
// cannot make an ASCII name match).
func detcLower(s string) string {
	if strings.ContainsRune(s, 0x130) {
		s = strings.ReplaceAll(s, "İ", "i̇")
	}
	return strings.ToLower(s)
}

// detcLowerOut is str.lower() for text that ends up in a key or example.
func detcLowerOut(s string) string {
	if pyx.UnicodeRisky(s) {
		pyx.PtQFail("deterministic_candidates: str.lower() of case-risky text")
	}
	if !strings.ContainsRune(s, 'Σ') {
		return detcLower(s)
	}
	// CPython's final-sigma rule: ς after a cased letter with none following,
	// case-ignorable characters skipped on both sides; σ otherwise.
	rs := []rune(s)
	casedAt := func(i, step int) bool {
		for ; i >= 0 && i < len(rs); i += step {
			if !detcCaseIgnorable(rs[i]) {
				return unicode.In(rs[i], unicode.Lu, unicode.Ll, unicode.Lt,
					unicode.Other_Uppercase, unicode.Other_Lowercase)
			}
		}
		return false
	}
	var b strings.Builder
	from := 0
	for i, r := range rs {
		if r != 'Σ' {
			continue
		}
		b.WriteString(detcLower(string(rs[from:i])))
		if casedAt(i-1, -1) && !casedAt(i+1, 1) {
			b.WriteRune('ς')
		} else {
			b.WriteRune('σ')
		}
		from = i + 1
	}
	b.WriteString(detcLower(string(rs[from:])))
	return b.String()
}

// detcCaseIgnorable is Unicode's Case_Ignorable property.
func detcCaseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'.:··՟״‘’․‧︓﹒﹕＇．：", r)
}

// detcLastSplit is re.split(pattern, s)[-1].
func detcLastSplit(re *regexp2.Regexp, s string) string {
	parts := pyx.ReSplit(re, s)
	return parts[len(parts)-1]
}

// ---- Normalisation ------------------------------------------------------------------

// detcScrubSyntax is credential_patterns.scrub_command_syntax(text, _SHAPE_MARKS).
func detcScrubSyntax(text string) string {
	e, err := redact.RdEngineGet()
	if err != nil {
		pyx.PtQFail("deterministic_candidates: command-syntax patterns unavailable")
	}
	const (
		creds  = "<creds>"
		arg    = "<arg>"
		secret = "<secret>"
		usr    = "<user>"
	)
	rs := []rune(text)
	var failed bool
	step := func(re *regexp2.Regexp, repl func(m *regexp2.Match) string) {
		out, err := pyx.PyreSubRunes(re, rs, repl, 0)
		if err != nil {
			failed = true
			return
		}
		rs = out
	}
	step(e.UrlUserinfo, func(m *regexp2.Match) string { return detcGroup(m, 1) + creds + "@" })
	step(e.PipedEcho, func(m *regexp2.Match) string {
		return detcGroup(m, 1) + detcGroup(m, 2) + arg + detcGroup(m, 4) + "|"
	})
	step(e.UserFlag, func(m *regexp2.Match) string {
		value := strings.Trim(detcGroup(m, 3), "\"'")
		if !strings.Contains(value, ":") {
			return m.String()
		}
		fm, ferr := pyx.PyreFullmatchRunes(e.UidGid, []rune(value))
		if ferr != nil {
			failed = true
		} else if fm != nil {
			return m.String()
		}
		return detcGroup(m, 1) + detcGroup(m, 2) + creds
	})
	step(e.SecretFlag, func(m *regexp2.Match) string { return detcGroup(m, 1) + detcGroup(m, 2) + secret })
	step(e.NetUseBefore, func(m *regexp2.Match) string { return detcGroup(m, 1) + secret })
	step(e.NetUseAfter, func(m *regexp2.Match) string { return detcGroup(m, 1) + secret })
	step(e.WinPass, func(m *regexp2.Match) string { return detcGroup(m, 1) + secret })
	step(e.WinUser, func(m *regexp2.Match) string { return detcGroup(m, 1) + usr })
	step(e.BareUserinfo, func(m *regexp2.Match) string { return creds + "@" })
	if failed {
		pyx.PtQFail("deterministic_candidates: command-syntax scrub failed")
	}
	return string(rs)
}

// detcScrubSecrets is scrub_command_secrets(text).
func detcScrubSecrets(text string) string {
	text = detcScrubSyntax(text)
	return pyx.ReSub(detcRe().email, text, detcConst("<email>"), 0)
}

// detcPathPlaceholder is _path_to_placeholder(match).
func detcPathPlaceholder(m *regexp2.Match) string {
	t := strings.TrimRight(m.String(), `\/`)
	base := ""
	if t != "" {
		base = detcLastSplit(detcRe().slashes, t)
	}
	if base != "" {
		return "<dir>/" + base
	}
	return "<dir>"
}

// detcBlankLiterals is _blank_literals(text, max_chars).
func detcBlankLiterals(text string, maxChars int) string {
	re := detcRe()
	text = pyx.RuneHead(text, maxChars*4)
	text = pyx.StripSpace(pyx.ReSub(re.ws, text, detcConst(" "), 0))
	text = pyx.ReSub(re.envSecret, text, func(m *regexp2.Match) string { return detcGroup(m, 1) + "=<secret>" }, 0)
	text = detcScrubSecrets(text)
	text = pyx.ReSub(re.quoted, text, func(m *regexp2.Match) string {
		if m.Length > 80 {
			return "<str:long>"
		}
		return "<str>"
	}, 0)
	text = pyx.ReSub(re.winPath, text, detcPathPlaceholder, 0)
	text = pyx.ReSub(re.posixPath, text, detcPathPlaceholder, 0)
	text = pyx.ReSub(re.uuid, text, detcConst("<uuid>"), 0)
	text = pyx.ReSub(re.datetime, text, detcConst("<date>"), 0)
	text = pyx.ReSub(re.clock, text, detcConst("<time>"), 0)
	text = pyx.ReSub(re.hash, text, detcConst("<hash>"), 0)
	text = pyx.ReSub(re.token, text, detcConst("<token>"), 0)
	text = pyx.ReSub(re.number, text, detcConst("<n>"), 0)
	text = pyx.ReSub(re.cdPrefix, text, detcConst(""), 0)
	return pyx.RuneHead(text, maxChars)
}

// detcNormalise is normalise_command(text, max_chars=maxChars) for a str.
func detcNormalise(text string, maxChars int) string {
	text = pyx.RuneHead(text, maxChars*4)
	if m := pyx.ReSearch(detcRe().heredoc, text); m != nil && m.Index > 0 {
		text = pyx.RuneSlice(text, 0, m.Index)
	}
	return detcBlankLiterals(text, maxChars)
}

// ---- Inline scripts ------------------------------------------------------------------

var detcInterpreters = map[string]bool{
	"python": true, "py": true, "pypy": true, "node": true, "nodejs": true, "ruby": true, "perl": true,
	"php": true, "bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "deno": true, "bun": true,
	"rscript": true, "pwsh": true, "powershell": true,
}

var detcLaunchWrappers = map[string]bool{
	"sudo": true, "env": true, "command": true, "exec": true, "time": true, "nohup": true, "uv": true,
	"poetry": true, "pipenv": true, "pdm": true, "hatch": true, "rye": true, "run": true,
}

// detcInterpFamily is _interp_family(word).
func detcInterpFamily(word string) string {
	re := detcRe()
	base := detcLower(detcLastSplit(re.slash1, word))
	if strings.HasSuffix(base, ".exe") {
		base = base[:len(base)-4]
	}
	if pyx.ReMatch(re.pyFamily, base) != nil {
		base = pyx.ReSub(re.trailingDigits, base, detcConst(""), 0)
	}
	if detcInterpreters[base] {
		return base
	}
	return ""
}

// detcInlineFlag is _inline_flag(family, flag).
func detcInlineFlag(family, flag string) bool {
	re := detcRe()
	low := detcLower(flag)
	switch family {
	case "node", "nodejs":
		return low == "--eval" || low == "--print" || pyx.ReFullmatch(re.nodeFlag, flag) != nil
	case "ruby", "perl":
		return pyx.ReFullmatch(re.rubyFlag, flag) != nil
	case "php":
		return flag == "-r"
	case "rscript":
		return flag == "-e"
	case "pwsh", "powershell":
		return low == "-c" || low == "-command"
	case "deno", "bun":
		return false
	}
	return pyx.ReFullmatch(re.shellFlag, flag) != nil
}

// detcLauncherOfSegment is _launcher_of_segment(segment).
func detcLauncherOfSegment(segment string) string {
	re := detcRe()
	for _, tok := range strings.FieldsFunc(segment, pyx.IsPySpace) {
		if pyx.ReMatch(re.envAssign, tok) != nil || detcLaunchWrappers[detcLower(tok)] || strings.HasPrefix(tok, "-") {
			continue
		}
		return detcInterpFamily(tok)
	}
	return ""
}

// detcUnquote is _unquote(body).
func detcUnquote(body string) string {
	rs := []rune(body)
	if len(rs) >= 2 && rs[0] == rs[len(rs)-1] && (rs[0] == '"' || rs[0] == '\'') {
		return string(rs[1 : len(rs)-1])
	}
	return body
}

func detcMatchAt(re *regexp2.Regexp, rs []rune, pos int) *regexp2.Match {
	m, err := pyx.PyreMatchAt(re, rs, pos)
	if err != nil {
		pyx.PtQFail("deterministic_candidates: match failed")
	}
	return m
}

// detcSplitInline is split_inline_script(text); ok=false is None.
func detcSplitInline(text string) (head, body string, ok bool) {
	re := detcRe()
	rs := []rune(text)
	ms, err := pyx.PyreFindAllRunes(re.interpTok, rs)
	if err != nil {
		pyx.PtQFail("deterministic_candidates: finditer failed")
	}
	for _, m := range ms {
		family := detcInterpFamily(detcGroup(m, 1))
		if family == "" {
			continue
		}
		pos := m.Index + m.Length
		for {
			w := detcMatchAt(re.word, rs, pos)
			if w == nil {
				break
			}
			flag := detcGroup(w, 1)
			if !strings.HasPrefix(flag, "-") || flag == "-" || flag == "--" {
				break
			}
			pos = w.Index + w.Length
			if detcInlineFlag(family, flag) {
				if b := detcMatchAt(re.word, rs, pos); b != nil {
					g, bs, be, _ := pyx.PyreGroup(b, 1)
					bd := detcUnquote(g)
					if pyx.StripSpace(bd) != "" {
						return string(rs[:bs]) + `""` + string(rs[be:]), bd, true
					}
				}
				break
			}
		}
	}
	h, err := pyx.PyreFindAt(re.heredocFull, rs, 0)
	if err != nil {
		pyx.PtQFail("deterministic_candidates: search failed")
	}
	if h == nil {
		return "", "", false
	}
	if detcLauncherOfSegment(detcLastSplit(re.segSplit, string(rs[:h.Index]))) == "" {
		return "", "", false
	}
	hend := h.Index + h.Length
	if h.String() == "<<<" {
		b := detcMatchAt(re.word, rs, hend)
		if b == nil {
			return "", "", false
		}
		g, bs, be, _ := pyx.PyreGroup(b, 1)
		bd := detcUnquote(g)
		if pyx.StripSpace(bd) == "" {
			return "", "", false
		}
		return string(rs[:bs]) + `""` + string(rs[be:]), bd, true
	}
	nl := -1
	for i := hend; i < len(rs); i++ {
		if rs[i] == '\n' {
			nl = i
			break
		}
	}
	if nl < 0 {
		return "", "", false
	}
	tag := detcGroup(h, 3)
	var lines []string
	for _, line := range strings.Split(string(rs[nl+1:]), "\n") {
		if pyx.StripSpace(line) == tag {
			break
		}
		lines = append(lines, line)
	}
	bd := strings.Join(lines, "\n")
	if pyx.StripSpace(bd) == "" {
		return "", "", false
	}
	return string(rs[:hend]), bd, true
}

// detcScriptFingerprint is inline_script_fingerprint(body).
func detcScriptFingerprint(body string) string {
	sum := sha1.Sum([]byte(detcBlankLiterals(body, 4000)))
	return hex.EncodeToString(sum[:])[:10]
}

// detcScriptSnippet is inline_script_snippet(body).
func detcScriptSnippet(body string) string {
	flat := detcScrubSecrets(pyx.StripSpace(pyx.ReSub(detcRe().ws, body, detcConst(" "), 0)))
	if pyx.RuneLen(flat) <= detcInlineSnippetChars {
		return flat
	}
	return posttool.StripSpaceRight(pyx.RuneHead(flat, detcInlineSnippetChars)) + "..."
}

// ---- Check-command classification ----------------------------------------------------

var detcMakeOKWords = map[string]bool{
	"test": true, "tests": true, "check": true, "lint": true, "build": true, "verify": true, "ci": true,
	"typecheck": true, "all": true, "compile": true,
}

var detcFilterCmds = map[string]bool{
	"tail": true, "head": true, "grep": true, "wc": true, "tee": true, "cat": true, "sed": true, "awk": true,
	"cut": true, "sort": true, "uniq": true, "tr": true,
}

var detcTrivialSegments = map[string]bool{"true": true, "echo": true, ":": true, "exit": true}

// detcIsCheckSegment is _is_check_segment(seg).
func detcIsCheckSegment(seg string) bool {
	re := detcRe()
	seg = pyx.StripSpace(seg)
	for {
		n := pyx.ReSub(re.trailingRedirect, seg, detcConst(""), 0)
		if n == seg {
			break
		}
		seg = n
	}
	if seg == "" {
		return false
	}
	if mk := pyx.ReMatch(re.makeRe, seg); mk != nil {
		rest := ""
		if g := mk.GroupByName("rest"); g != nil && len(g.Captures) > 0 {
			rest = g.String()
		}
		for _, w := range strings.FieldsFunc(rest, pyx.IsPySpace) {
			if strings.HasPrefix(w, "-") || strings.Contains(w, "=") {
				continue
			}
			hit := false
			for _, part := range pyx.ReSplit(re.makeWordSplit, detcLower(w)) {
				if detcMakeOKWords[part] {
					hit = true
					break
				}
			}
			if !hit {
				return false
			}
		}
		return true
	}
	if pyx.ReMatch(re.formatCheck, seg) != nil {
		return pyx.ReSearch(re.nonMutating, seg) != nil && pyx.ReSearch(re.mutating, seg) == nil
	}
	if pyx.ReMatch(re.check, seg) != nil {
		return pyx.ReSearch(re.mutating, seg) == nil
	}
	return false
}

// detcIsCheckCommand is is_check_command(cmd).
func detcIsCheckCommand(cmd string) bool {
	re := detcRe()
	norm := pyx.ReSub(re.cdPrefix, pyx.StripSpace(pyx.ReSub(re.ws, cmd, detcConst(" "), 0)), detcConst(""), 0)
	if norm == "" {
		return false
	}
	found := false
	for _, chunk := range pyx.ReSplit(re.chunkSplit, norm) {
		parts := pyx.ReSplit(re.pipeSplit, chunk)
		for i := range parts {
			parts[i] = pyx.StripSpace(parts[i])
		}
		head, filters := parts[0], parts[1:]
		if head == "" {
			continue
		}
		if detcTrivialSegments[strings.FieldsFunc(head, pyx.IsPySpace)[0]] {
			continue
		}
		if !detcIsCheckSegment(head) {
			return false
		}
		for _, f := range filters {
			if f == "" || !detcFilterCmds[strings.FieldsFunc(f, pyx.IsPySpace)[0]] {
				return false
			}
		}
		found = true
	}
	return found
}

// ---- Tool-call keys ---------------------------------------------------------------------

var detcBookkeeping = map[string]bool{
	"TodoWrite": true, "TaskCreate": true, "TaskUpdate": true, "TaskList": true, "TaskGet": true,
	"TaskOutput": true, "TaskStop": true, "ExitPlanMode": true, "EnterPlanMode": true, "AskUserQuestion": true,
	"ToolSearch": true, "SendMessage": true, "ListAgents": true, "ReadNotifications": true,
}

// detcNtSplitextExt is ntpath.splitext(p)[1] for a name without separators.
func detcNtSplitextExt(p string) string {
	sep := max(strings.LastIndex(p, `\`), strings.LastIndex(p, "/"))
	dot := strings.LastIndex(p, ".")
	if dot > sep {
		for fi := sep + 1; fi < dot; fi++ {
			if p[fi] != '.' {
				return p[dot:]
			}
		}
	}
	return ""
}

// detcExtOf is _ext_of(path).
func detcExtOf(v any) string {
	s, ok := v.(string)
	if !ok || s == "" {
		return "?"
	}
	base := detcLastSplit(detcRe().slashes, strings.TrimRight(s, `\/`))
	if ext := detcNtSplitextExt(base); ext != "" {
		return detcLowerOut(ext)
	}
	if base != "" {
		return detcLowerOut(base)
	}
	return "?"
}

// detcOr is Python's `a or b`.
func detcOr(vals ...any) any {
	for _, v := range vals[:len(vals)-1] {
		if pyx.PtQTruthy(v) {
			return v
		}
	}
	return vals[len(vals)-1]
}

// detcStrOr is str(v or "").
func detcStrOr(v any) string {
	if !pyx.PtQTruthy(v) {
		return ""
	}
	return pyx.PtQStr(v)
}

// detcRedactor is Redactor(redact_credentials). A redaction this port cannot
// reproduce hands off (Python's fail-closed path withholds every example,
// which only happens when redaction raises: a custom pattern file that failed
// to load, also a hand-off here).
type detcRedactor struct {
	x       *analytics.AvCtx
	used    bool
	firstAt int // len(stderr buffer) when Python would have written its first status lines
}

func (r *detcRedactor) redact(text string) string {
	if !r.used {
		if redact.CustomRedactionInPlay() || !quality.PtRedactStatusSure() {
			msg, blocked := redact.RdCustomProblem()
			if !blocked {
				msg = "the redaction status file cannot be written"
			}
			pyx.PtQFail("deterministic_candidates: " + msg)
		}
		r.used = true
		r.firstAt = r.x.C.Err.Len()
	}
	out, ok := redact.RedactCredentials(text, false)
	if !ok {
		pyx.PtQFail("deterministic_candidates: redaction this port cannot reproduce")
	}
	return out
}

// redactForCut is path_privacy.redact_for_cut(text, limit, margin,
// redact=self.redact, strict=True): redacted before the caller's cut. A
// failure raises (hands off), as redact itself does.
func (r *detcRedactor) redactForCut(text string, limit, margin int) string {
	out, ok := redact.RdRedactForCutStrict(text, limit, margin, func(s string) (string, bool) { return r.redact(s), true })
	if !ok {
		pyx.PtQFail("deterministic_candidates: redaction this port cannot reproduce")
	}
	return out
}

type detcCmdHit struct {
	key, shape string
	chk        bool
	lit        string
}

// detcKeys is _KeyMaker.
type detcKeys struct {
	red  *detcRedactor
	memo map[string]detcCmdHit
}

// command is _KeyMaker.command(raw).
func (k *detcKeys) command(raw string) detcCmdHit {
	if hit, ok := k.memo[raw]; ok {
		return hit
	}
	re := detcRe()
	clean := pyx.RuneHead(k.red.redactForCut(raw, detcInlineReadChars, redact.RdCutMargin), detcInlineReadChars)
	var key, shape string
	if head, body, ok := detcSplitInline(clean); ok {
		norm := detcNormalise(head, 600)
		key = "B:" + norm + "#" + detcScriptFingerprint(body)
		shape = "Bash: " + norm + " [script: " + detcScriptSnippet(body) + "]"
	} else {
		norm := detcNormalise(clean, 600)
		key, shape = "B:"+norm, "Bash: "+norm
	}
	lit := pyx.ReSub(re.cdPrefix, pyx.StripSpace(pyx.ReSub(re.ws, clean, detcConst(" "), 0)), detcConst(""), 0)
	hit := detcCmdHit{key, shape, detcIsCheckCommand(clean), lit}
	if len(k.memo) < detcCmdMemoMax {
		k.memo[raw] = hit
	}
	return hit
}

// prompt is _KeyMaker.prompt(raw).
func (k *detcKeys) prompt(raw string) string {
	return detcNormalise(pyx.RuneHead(k.red.redactForCut(raw, 1500, redact.RdCutMargin), 1500), detcPromptKeyChars)
}

// generic is _KeyMaker.generic(name, inp).
func (k *detcKeys) generic(name string, inp pyx.JsonObj) (string, string) {
	keys := make([]string, 0, len(inp))
	for _, kv := range inp {
		keys = append(keys, kv.K)
	}
	sort.Strings(keys) // UTF-8 byte order is code point order
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		v, _ := pyx.JsonObjGet(inp, key)
		switch x := v.(type) {
		case bool:
			if x {
				parts = append(parts, key+"=true")
			} else {
				parts = append(parts, key+"=false")
			}
		case string:
			parts = append(parts, key+"="+detcNormalise(pyx.RuneHead(k.red.redactForCut(x, 300, 600), 300), 60))
		case nil:
			parts = append(parts, key+"=<NoneType>")
		case []any:
			parts = append(parts, key+"=<list>")
		case pyx.JsonObj:
			parts = append(parts, key+"=<dict>")
		default: // int / float (json.Number, float64)
			parts = append(parts, key+"=<n>")
		}
	}
	body := pyx.RuneHead(strings.Join(parts, ","), 160)
	return "O:" + name + "(" + body + ")", name + "(" + body + ")"
}

type detcBuilt struct {
	key, shape, kind, promptKey string
	chk                         bool
	lit                         string
}

// build is _KeyMaker.build(name, inp).
func (k *detcKeys) build(name string, inp pyx.JsonObj) detcBuilt {
	get := func(key string) any { return pyx.PtQGet(inp, key, nil) }
	switch name {
	case "Bash":
		cmd, ok := get("command").(string)
		if !ok || pyx.StripSpace(cmd) == "" {
			return detcBuilt{key: "B:?", shape: "Bash: ?", kind: "bash", lit: "?"}
		}
		h := k.command(cmd)
		return detcBuilt{key: h.key, shape: h.shape, kind: "bash", chk: h.chk, lit: h.lit}
	case "Read", "NotebookRead":
		ext := detcExtOf(detcOr(get("file_path"), get("path"), get("notebook_path")))
		return detcBuilt{key: "R:" + ext, shape: "Read *" + ext, kind: "read"}
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		ext := detcExtOf(detcOr(get("file_path"), get("path"), get("notebook_path")))
		return detcBuilt{key: "E:" + name + ":" + ext, shape: name + " *" + ext, kind: "edit"}
	case "Grep":
		pat := detcNormalise(k.red.redact(pyx.RuneHead(detcStrOr(get("pattern")), 200)), 80)
		scope := ""
		if s, ok := detcOr(get("glob"), get("type"), "").(string); ok && s != "" {
			scope = detcExtOf(s)
		}
		return detcBuilt{key: "G:" + pat + "|" + scope, shape: pyx.StripSpace(`Grep "` + pat + `" ` + scope), kind: "grep"}
	case "Glob":
		pat := detcNormalise(k.red.redact(pyx.RuneHead(detcStrOr(get("pattern")), 200)), 80)
		return detcBuilt{key: "L:" + pat, shape: "Glob " + pat, kind: "glob"}
	case "Agent", "Task":
		prompt, ok := detcOr(get("prompt"), get("message"), get("task"), get("description"), "").(string)
		if !ok {
			prompt = ""
		}
		pk := k.prompt(prompt)
		return detcBuilt{key: "A:" + pk, shape: "Agent: " + pk, kind: "agent", promptKey: pk}
	}
	key, shape := k.generic(name, inp)
	return detcBuilt{key: key, shape: shape, kind: "other"}
}
