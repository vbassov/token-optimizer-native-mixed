package redact

// redact_custom.go: credential_patterns._custom_state() without Python.
//
// What is ported (Python names in brackets):
//
//   - the Claude home [runtime_env.claude_home]: an unset CLAUDE_CONFIG_DIR is
//     <home>/.claude; a set one must be an absolute, existing, non-symlink
//     directory that resolves to itself, spelled exactly as the OS spells it
//     (anything else makes Python warn on stderr, expand "~", or print a
//     different path: hand off);
//   - the pattern file location [_resolve_custom_patterns_path]:
//     TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE, else the "env" block of the Claude
//     home's settings.json [runtime_env.settings_env_value], else
//     <home>/token-optimizer/redact-patterns.json; "~" and %VAR% / $VAR /
//     ${VAR} are expanded as ntpath does (redact_path.go);
//   - the load [_load_custom_patterns]: the file checks, at most 200 entries
//     (the rest dropped with an error line), every entry compiled
//     [_compile_custom_entry] with Python's rejection rules (a rejected entry
//     is skipped and recorded, the others load), the duplicate check, and the
//     safety probe [_run_safety_probe]: verdicts cached for the file's hash are
//     used, otherwise the probe runs in process under the same time budget
//     (redact_probe.go) and its verdicts are cached by WriteStatus;
//   - the side effects of the first _custom_state() call of a process
//     [_persist_custom_status, then one stderr line per error], done by
//     WriteStatus, which also writes the probe cache when this process
//     measured the verdicts [_cache_probe_verdicts].
//
// What still makes CustomLoad return a reason (callers hand off or withhold
// the write):
//
//   - RdWhyCustomFailed: a failed load, Python's RedactionConfigError (a
//     missing or unreadable explicit file, a stat error, a file over 1 MB,
//     undecodable bytes, bad JSON, no "patterns" list, a relative path).
//     Python withholds every redacted write then; the hand-off keeps that
//     fail-closed (with no interpreter the hook does nothing at all);
//   - RdWhyCustom: a state this port cannot reproduce exactly: a regex pyre
//     refuses that Python may accept (inline (?a)/(?L), \N{...},
//     empty-body repeats, case-insensitive backreferences, ... unless the
//     ReDoS lint rejects the entry anyway), a label that is not valid UTF-8,
//     a JSON document or settings value this port does not
//     follow, an unusual path spelling, or an internal regex error.
//
// CustomProblem says which of these it was, for a clear error.
//
// A custom pattern is only accepted when pyx.ReCompile's translation is exact (see
// pyre.go). Lookarounds, backreferences, named groups and the
// `keep` group are translated by pyre; possessive quantifiers and atomic
// groups are Python 3.11+ syntax pyre either translates exactly or refuses.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

const (
	rdCustomDefaultLabel = "custom pattern"
	rdCustomMaxFile      = 1_048_576
	rdCustomMaxPatterns  = 200
	rdCustomMaxRegex     = 1000
	rdCustomMaxLabel     = 60
	rdPatternsFile       = "redact-patterns.json"
	rdStatusFile         = "redact-patterns-status.json"
	rdProbeCacheFile     = "redact-probe-cache.json"

	// Why CustomLoad cannot answer (also the hand-off reason names).
	WhyHome           = "claude_config_dir"
	RdWhyCustom       = "custom_redact"        // a state this port cannot reproduce exactly
	RdWhyCustomFailed = "custom_redact_failed" // RedactionConfigError: fail closed
	RdWhyStatus       = "redact_status"

	rdPyUnicodeFlag = 32 // re.UNICODE: set on every str pattern
)

// rdBenignSample is credential_patterns._BENIGN_SAMPLE.
const rdBenignSample = "The quick brown fox jumps over the lazy dog while the server hums.\n" +
	"def compute_total(items):\n" +
	"    return sum(item.price for item in items)\n" +
	"See https://docs.example.com/setup for the install guide and notes.\n" +
	"User alice@example.com ran 3 reports at 12:30 and logged off.\n" +
	"warning: retry 2 of 5 in worker-7, elapsed 481 ms\n"

// rdCustomState is one load: where the status file goes, the compiled patterns
// in Python's order, and what Python records about it.
type rdCustomState struct {
	Dir        string // <claude home>/token-optimizer
	Source     string // str(path): the pattern file, whether or not it exists; "" = None
	failure    string // state.failure of a failed load (then patterns is empty); "" = None
	Sha        string // sha256 of the file bytes read; "" = None
	Patterns   []Pattern
	Duplicates int
	Rejected   int
	Errors     []string    // state.errors, in Python's order
	Probed     []rdVerdict // verdicts this process measured (not in the cache file yet); nil = none
}

// reject is _reject_entry.
func (st *rdCustomState) reject(msg string) {
	st.Errors = append(st.Errors, msg)
	st.Rejected++
}

// rdCandidate is one entry that compiled and is not a duplicate.
type rdCandidate struct {
	index       int // 1-based entry number
	pat         Pattern
	labelUnsure bool // the label is one this port cannot place exactly (matters only if loaded)
}

// CustomProblem is the clear error for callers that must keep a write
// withheld: blocked=true when the custom patterns cannot be applied.
func CustomProblem() (msg string, blocked bool) {
	var rdCustomDetail string // which entry made the load refuse
	_, why := customLoad(&rdCustomDetail)
	if why == "" {
		return "", false
	}
	what := "the custom redaction setup could not be read"
	switch why {
	case RdWhyCustomFailed:
		what = "the custom redaction file failed to load"
	case RdWhyCustom:
		what = "the custom redaction file uses something this version cannot run"
	case WhyHome:
		what = "CLAUDE_CONFIG_DIR could not be resolved"
	}
	if rdCustomDetail != "" {
		what += " (" + rdCustomDetail + ")"
	}
	return "[Token Optimizer] " + what + "; nothing that needs redaction is written until it is fixed.", true
}

// fail is _fail: the load failed, for a reason Python records. The exception
// text Python appends to a stat, read or parse failure is reduced to the class.
func (st *rdCustomState) fail(msg string) (*rdCustomState, string) {
	st.failure = msg
	st.Errors = append(st.Errors, msg)
	return st, RdWhyCustomFailed
}

// CustomLoad is _load_custom_patterns. why is "" when st is exact;
// otherwise one of the rdWhy* names and the caller must not redact natively
// (for RdWhyCustomFailed st holds the failure for the status file).
// It writes nothing (the safety probe, when it has to run, runs in memory).
// Safe to call from several goroutines at once.
func CustomLoad() (st *rdCustomState, why string) {
	var detail string
	return customLoad(&detail)
}

// customLoad is CustomLoad; *rdCustomDetail says which entry made it refuse.
func customLoad(rdCustomDetail *string) (st *rdCustomState, why string) {
	home, why := ClaudeHome()
	if why != "" {
		return nil, why
	}
	dir := filepath.Join(home, "token-optimizer")
	path, explicit, why := CustomPath(home)
	if why == RdWhyCustomFailed {
		// path is the setting as written here. state.source is only the
		// environment variable, not a value read from settings.json.
		st = &rdCustomState{Dir: dir, Source: pyx.StripSpace(os.Getenv(CustomEnv))}
		return st.fail(CustomEnv + " must be an absolute path (after ~ and env expansion), got " + pyx.ReprStr(path))
	}
	if why != "" {
		return nil, why
	}
	st = &rdCustomState{Dir: dir, Source: path}
	*rdCustomDetail = path
	fi, err := os.Stat(path)
	switch {
	case err == nil && fi.Mode().IsRegular():
	case explicit:
		if err != nil && !os.IsNotExist(err) {
			return st.fail("could not stat file (OSError)")
		}
		return st.fail(CustomEnv + " points to a path that is missing or not a regular file")
	case err == nil || os.IsNotExist(err): // is_file() is False: nothing to load
		return st, ""
	default:
		return nil, RdWhyCustom // is_file() may swallow this error or raise it
	}
	if fi.Size() > rdCustomMaxFile {
		return st.fail("file is larger than 1 MB; not loaded")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return st.fail("could not read file (OSError)")
	}
	sum := sha256.Sum256(raw)
	st.Sha = hex.EncodeToString(sum[:])
	body := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) // decode("utf-8-sig")
	if !utf8.Valid(body) {
		return st.fail("could not parse file (UnicodeDecodeError)")
	}
	data, err := pyx.Loads(string(body))
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			return nil, RdWhyCustom
		}
		return st.fail("could not parse file (JSONDecodeError)")
	}
	top, _ := data.(pyx.Dict)
	pv, _ := pyx.DictGet(top, "patterns")
	entries, ok := pv.([]any)
	if !ok {
		return st.fail(`top level must be an object with a "patterns" list`)
	}
	if len(entries) > rdCustomMaxPatterns {
		st.Errors = append(st.Errors, fmt.Sprintf("%d patterns listed; only the first %d are used",
			len(entries), rdCustomMaxPatterns))
		entries = entries[:rdCustomMaxPatterns]
	}
	type key struct {
		src   string
		flags int
	}
	seen := map[key]bool{}
	builtin := map[key]bool{}
	for _, b := range Builtins {
		builtin[key{b.Src, rdPyUnicodeFlag | b.Flags}] = true
	}
	var cands []rdCandidate
	for i, entry := range entries {
		where := "entry " + strconv.Itoa(i+1)
		r := rdCompileEntry(entry)
		switch {
		case r.unsure:
			*rdCustomDetail = where + " of " + path
			return nil, RdWhyCustom
		case r.reject != "":
			st.reject(where + ": " + r.reject)
			continue
		}
		k := key{r.pat.Src, r.pat.Flags}
		if builtin[k] || seen[k] {
			st.Duplicates++
			continue
		}
		seen[k] = true
		cands = append(cands, rdCandidate{index: i + 1, pat: r.pat, labelUnsure: r.labelUnsure})
	}
	if len(cands) == 0 {
		return st, ""
	}
	// _run_safety_probe: cached verdicts for this content, else measure now.
	verdicts, probed, ok := rdSafetyVerdicts(dir, st.Sha, cands)
	if !ok {
		return nil, RdWhyCustom
	}
	st.Probed = probed
	for _, c := range cands {
		v, present := verdicts[c.index]
		msg, rejected := rdVerdictText(v, present)
		if rejected {
			st.reject("entry " + strconv.Itoa(c.index) + ": " + msg)
			continue
		}
		if c.labelUnsure {
			*rdCustomDetail = "label of entry " + strconv.Itoa(c.index) + " of " + path
			return nil, RdWhyCustom
		}
		st.Patterns = append(st.Patterns, c.pat)
	}
	return st, ""
}

// ClaudeHome is platform.ClaudeHome for redaction, which fails closed: a
// CLAUDE_CONFIG_DIR that is set but not usable (where platform.ClaudeHome falls back
// to ~/.claude) leaves the custom patterns unknown (WhyHome), and so does a
// missing profile folder (RdWhyStatus).
func ClaudeHome() (home, why string) {
	cfg, err := platform.ClaudeConfigDir()
	if err != nil {
		return "", WhyHome
	}
	if cfg != "" {
		return cfg, ""
	}
	h, ok := platform.UserHome()
	if !ok {
		return "", RdWhyStatus
	}
	return filepath.Join(h, ".claude"), ""
}

// CustomPath is _resolve_custom_patterns_path: the file and whether the user
// named it. why is RdWhyCustomFailed when Python fails the load (a relative
// path) and RdWhyCustom when the answer depends on something this port does
// not follow.
func CustomPath(home string) (path string, explicit bool, why string) {
	def := filepath.Join(home, "token-optimizer", rdPatternsFile)
	raw := pyx.StripSpace(os.Getenv(CustomEnv))
	if raw == "" {
		v, sure := rdSettingsEnv(home, CustomEnv)
		if !sure {
			return "", false, RdWhyCustom
		}
		raw = v
	}
	if raw == "" {
		return def, false, ""
	}
	if len(raw) >= 2 && raw[0] == raw[len(raw)-1] && (raw[0] == '"' || raw[0] == '\'') {
		raw = pyx.StripSpace(raw[1 : len(raw)-1])
	}
	if raw == "" {
		return def, false, ""
	}
	p, why := rdExpandPath(raw)
	if why == RdWhyCustomFailed {
		return raw, true, why // the failure message quotes the setting
	}
	if why != "" {
		return "", true, why
	}
	return p, true, ""
}

// rdPlainAbsPath: an absolute path that pathlib prints back unchanged (and
// that names the file Go opens with the same spelling).
func rdPlainAbsPath(p string) bool {
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) || p != filepath.Clean(p) || !filepath.IsAbs(p) {
		return false
	}
	if len(p) < 4 || p[1] != ':' || p[2] != '\\' || !(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		return false
	}
	if strings.ContainsAny(p[2:], "/<>:\"|?*") {
		return false
	}
	last := p[len(p)-1]
	return last != '.' && last != ' '
}

// rdSettingsEnv is runtime_env.settings_env_value(name): sure=false when the
// answer depends on something this port does not reproduce.
func rdSettingsEnv(home, name string) (val string, sure bool) {
	p := filepath.Join(home, "settings.json")
	st, err := os.Stat(p)
	if err != nil {
		return "", os.IsNotExist(err)
	}
	if !st.Mode().IsRegular() || st.Size() > rdCustomMaxFile {
		return "", true
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) {
		return "", true // UnicodeDecodeError, swallowed
	}
	v, err := pyx.Loads(string(data))
	if err != nil {
		return "", !errors.Is(err, pyx.ErrPyJSONUnsure)
	}
	obj, ok := v.(pyx.Dict)
	if !ok {
		return "", true
	}
	ev, _ := pyx.DictGet(obj, "env")
	env, ok := ev.(pyx.Dict)
	if !ok {
		return "", true
	}
	nv, present := pyx.DictGet(env, name)
	if !present || !pyx.TruthyAny(nv) {
		return "", true
	}
	s, isStr := nv.(string)
	if !isStr {
		return "", false // str(value): not followed
	}
	return pyx.StripSpace(s), true
}

// rdEntry is the outcome of _compile_custom_entry up to the duplicate check.
type rdEntry struct {
	pat         Pattern
	reject      string // Python's rejection text after "entry N: "; "" = compiled
	unsure      bool   // this port cannot tell what Python does with the entry
	labelUnsure bool   // compiled, but the label is one this port cannot place exactly
}

// rdCompileEntry is _compile_custom_entry up to the duplicate check, in
// Python's order of checks. The pattern's flags field holds Python's
// pat.flags (UNICODE plus I, M, S).
func rdCompileEntry(entry any) rdEntry {
	rej := func(msg string) rdEntry { return rdEntry{reject: msg} }
	var regex any
	label, ic := rdCustomDefaultLabel, false
	switch e := entry.(type) {
	case string:
		regex = e
	case pyx.Dict:
		regex, _ = pyx.DictGet(e, "regex")
		lv, _ := pyx.DictGet(e, "label")
		label = rdCleanLabel(lv)
		if iv, present := pyx.DictGet(e, "ignore_case"); present {
			b, isBool := iv.(bool)
			if !isBool {
				return rej("ignore_case must be true or false")
			}
			ic = b
		}
	default:
		return rej(`must be a string or an object with a "regex" key`)
	}
	src, isStr := regex.(string)
	if !isStr || pyx.StripSpace(src) == "" {
		return rej("regex is missing or empty")
	}
	if utf8.RuneCountInString(src) > rdCustomMaxRegex {
		return rej("regex longer than " + strconv.Itoa(rdCustomMaxRegex) + " characters")
	}
	re, flags, err := rdCompileCustom(src, ic)
	if err != nil {
		// For a non-ASCII source pyre's error does not prove Python's compile
		// fails too (a Unicode group name): never drop the pattern on it.
		if msg, invalid := rdPyreInvalid(err); invalid && pyx.PtQASCII(src) {
			return rej("invalid regex (" + msg + ")")
		}
		// pyre refuses a construct Python may accept. Whatever Python's
		// compile and empty-match checks say, the lint rejects this source
		// afterwards, so the entry is rejected either way.
		if lint := rdRedosLintMsg(src); lint != "" {
			return rej("unsafe regex — " + lint)
		}
		return rdEntry{unsure: true}
	}
	m, err := pyx.PyreSearchFrom(re, []rune{}, 0, false)
	if err != nil {
		return rdEntry{unsure: true}
	}
	if m != nil {
		return rej("regex matches empty text")
	}
	if lint := rdRedosLintMsg(src); lint != "" {
		return rej("unsafe regex — " + lint)
	}
	broad, ok := rdBroadness(re)
	if !ok {
		return rdEntry{unsure: true}
	}
	if broad != "" {
		return rej(broad)
	}
	return rdEntry{
		pat: Pattern{Label: label, Src: src, Flags: flags, Re: re,
			Keep: re.GroupNumberFromName("keep") >= 0},
		// The label lands in the redacted text: it must be valid UTF-8 (an
		// unpaired surrogate is not). Letters newer than Unicode 15.0 are
		// fine: the mask of redact_mask.go avoids every label's runes.
		labelUnsure: !utf8.ValidString(label),
	}
}

// rdPyreInvalidMsgs are the pyre errors raised only for sources CPython's
// sre_parse rejects too (for an ASCII pattern): the entry is an invalid regex,
// not a construct pyre merely declines. Prefix match on pyre's message.
var rdPyreInvalidMsgs = []string{
	"bad escape (end of pattern)",
	`bad escape \`,
	"unbalanced parenthesis",
	"nothing to repeat",
	"multiple repeat",
	"min repeat greater than max repeat",
	"unterminated character set",
	"bad character range",
	"missing ", // "), unterminated subpattern", "), unterminated comment", "group name", ">", ")"
	"unknown group name",
	"bad group name",
	"invalid group reference",
	"cannot refer to an open group",
	"unknown extension ?",
	"incomplete escape",
	"octal escape out of range",
	"redefinition of group name",
	"unexpected end of pattern",
	"bad group number",
	"conditional backref with more than two branches",
}

// rdPyreInvalid reports whether err (from rdCompileCustom) means re.compile
// raises re.error, with pyre's message (Python's adds " at position N").
func rdPyreInvalid(err error) (string, bool) {
	if !errors.Is(err, pyx.ErrPyreUnsupported) {
		return "", false
	}
	msg := strings.TrimPrefix(err.Error(), pyx.ErrPyreUnsupported.Error()+": ")
	for _, p := range rdPyreInvalidMsgs {
		if strings.HasPrefix(msg, p) {
			return msg, true
		}
	}
	return "", false
}

// rdCompileCustom is re.compile(regex, re.I if ic else 0) through pyre,
// also returning pat.flags (UNICODE plus the effective I, M and S bits).
func rdCompileCustom(regex string, ic bool) (*regexp2.Regexp, int, error) {
	fl := 0
	if ic {
		fl = pyx.ReI
	}
	src, p, err := pyx.PyreTranslate(regex, fl)
	if err != nil {
		return nil, 0, err
	}
	re, err := pyx.Re2Compile(src)
	if err != nil {
		return nil, 0, fmt.Errorf("pyre: regexp2 rejected the translation of %q: %w", regex, err)
	}
	if err := pyx.PyreCheckGroups(re, p); err != nil {
		return nil, 0, err
	}
	re.MatchTimeout = rdMatchTimeout // as the built-ins (redact.go)
	return re, rdPyUnicodeFlag | p.Flags&(pyx.ReI|pyx.ReM|pyx.ReS|pyx.ReX), nil
}

// rdCleanLabel is _clean_label.
func rdCleanLabel(v any) string {
	s, ok := v.(string)
	if !ok {
		return rdCustomDefaultLabel
	}
	var b strings.Builder
	for _, r := range s {
		if r == '[' || r == ']' || r <= 0x1f || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	label := pyx.StripSpace(b.String())
	label = pyx.StripSpace(pyx.RuneHead(strings.Join(pyx.SplitSpace(label), " "), rdCustomMaxLabel))
	if label == "" {
		return rdCustomDefaultLabel
	}
	return label
}

// rdBroadness is _broadness_error: the rejection text ("" = fine); ok=false
// when the regex could not be run (Python would report "could not be
// evaluated safely", but here that is an internal error, not Python's).
func rdBroadness(re *regexp2.Regexp) (string, bool) {
	sample := []rune(rdBenignSample)
	ms, err := pyx.PyreFindAllRunes(re, sample)
	if err != nil {
		return "", false
	}
	covered, limit := 0, float64(len(sample))*0.5
	for _, m := range ms {
		width := m.RuneLength
		if g := m.GroupByName("keep"); g != nil && len(g.Captures) > 0 {
			width -= g.RuneLength
		}
		if width <= 1 {
			return "matches single characters; too broad to be a credential shape", true
		}
		covered += width
		if float64(covered) > limit {
			return "matches most of an ordinary paragraph; too broad to be a credential shape", true
		}
	}
	return "", true
}

// ---- _redos_lint ---------------------------------------------------------------

type rdLintBranch struct {
	first string // "" = None
	empty bool
}

type rdLintFrame struct {
	inner    bool
	branches []rdLintBranch
	first    string // "" = None
	awaiting bool
	empty    bool
}

func rdNewLintFrame() *rdLintFrame { return &rdLintFrame{awaiting: true, empty: true} }

// rdQuantifierAt is _quantifier_at for an ASCII source: the quantifier's
// length (0 = none) and whether it is unbounded.
func rdQuantifierAt(src string, i int) (int, bool) {
	n := len(src)
	if i >= n {
		return 0, false
	}
	switch src[i] {
	case '*', '+', '?':
		j := i + 1
		if j < n && src[j] == '?' {
			j++
		}
		return j - i, src[i] != '?'
	case '{':
		j := i + 1
		d1 := j
		for j < n && src[j] >= '0' && src[j] <= '9' {
			j++
		}
		if j == d1 {
			return 0, false
		}
		comma, d2 := false, 0
		if j < n && src[j] == ',' {
			comma = true
			j++
			s := j
			for j < n && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			d2 = j - s
		}
		if j >= n || src[j] != '}' {
			return 0, false
		}
		j++
		if j < n && src[j] == '?' {
			j++
		}
		return j - i, comma && d2 == 0
	}
	return 0, false
}

const (
	LintNested = "nested unbounded quantifiers can backtrack exponentially " +
		"(a repeated group containing *, + or {n,})"
	RdLintAlternation = "a repeated alternation with overlapping or empty branches can backtrack exponentially"
)

// RedosLint is _redos_lint != None: true when the lint rejects src.
func RedosLint(src string) bool { return rdRedosLintMsg(src) != "" }

// rdRedosLintMsg is _redos_lint: the error text, "" = None. src is walked byte
// by byte; a branch's first character is the whole rune.
func rdRedosLintMsg(src string) string {
	stack := []*rdLintFrame{rdNewLintFrame()}
	i, n := 0, len(src)
	for i < n {
		ch := src[i]
		cur := stack[len(stack)-1]
		switch {
		case ch == '\\':
			if i+1 >= n {
				return ""
			}
			nxt, size := utf8.DecodeRuneInString(src[i+1:])
			if cur.awaiting && !strings.ContainsRune("AbBZGz", nxt) {
				if strings.ContainsRune("dDsSwW", nxt) {
					cur.first = ""
				} else {
					cur.first = string(nxt)
				}
				cur.awaiting, cur.empty = false, false
			}
			i += 1 + size
			continue
		case ch == '[':
			j := i + 1
			if j < n && src[j] == '^' {
				j++
			}
			if j < n && src[j] == ']' {
				j++
			}
			for j < n {
				if src[j] == '\\' {
					j++
				} else if src[j] == ']' {
					break
				}
				j++
			}
			if cur.awaiting {
				cur.first = ""
				cur.awaiting, cur.empty = false, false
			}
			i = min(j+1, n)
			continue
		case ch == '(':
			rest := src[i:]
			if strings.HasPrefix(rest, "(?P=") || strings.HasPrefix(rest, "(?#") {
				end := strings.IndexByte(rest, ')')
				if cur.awaiting && strings.HasPrefix(rest, "(?P=") {
					cur.first = ""
					cur.awaiting, cur.empty = false, false
				}
				if end < 0 {
					i = n
				} else {
					i += end + 1
				}
				continue
			}
			if l := rdInlineFlagsLen(rest); l > 0 {
				i += l
				continue
			}
			switch {
			case strings.HasPrefix(rest, "(?P<"):
				gt := strings.IndexByte(rest, '>')
				if gt < 0 {
					i = n
				} else {
					i += gt + 1
				}
			case strings.HasPrefix(rest, "(?<=") || strings.HasPrefix(rest, "(?<!"):
				i += 4
			case strings.HasPrefix(rest, "(?"):
				j := i + 2
				for j < n && strings.IndexByte("aiLmsux-", src[j]) >= 0 {
					j++
				}
				if j < n && src[j] == ':' {
					i = j + 1
				} else {
					i += 3
				}
			default:
				i++
			}
			stack = append(stack, rdNewLintFrame())
			continue
		case ch == '|':
			cur.branches = append(cur.branches, rdLintBranch{cur.first, cur.empty})
			cur.first = ""
			cur.awaiting, cur.empty = true, true
			i++
			continue
		case ch == ')':
			if len(stack) <= 1 {
				i++
				continue
			}
			done := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			done.branches = append(done.branches, rdLintBranch{done.first, done.empty})
			qlen, unbounded := rdQuantifierAt(src, i+1)
			if qlen == 0 && i+1 < n && src[i+1] == '?' {
				qlen = 1
			}
			if unbounded {
				if done.inner {
					return LintNested
				}
				firsts := map[string]bool{}
				count := 0
				for _, b := range done.branches {
					if b.empty {
						return RdLintAlternation
					}
					if b.first != "" {
						count++
						firsts[b.first] = true
					}
				}
				if len(firsts) != count {
					return RdLintAlternation
				}
			}
			parent := stack[len(stack)-1]
			if done.inner || qlen > 0 {
				parent.inner = true
			}
			if parent.awaiting {
				parent.first = ""
				parent.awaiting, parent.empty = false, false
			}
			i += 1 + qlen
			continue
		case strings.IndexByte("*+?{", ch) >= 0:
			if qlen, unbounded := rdQuantifierAt(src, i); qlen > 0 {
				if unbounded {
					cur.inner = true
				}
				i += qlen
				continue
			}
		}
		if cur.awaiting {
			if strings.IndexByte("^$.", ch) < 0 {
				r, _ := utf8.DecodeRuneInString(src[i:])
				cur.first = string(r)
			} else {
				cur.first = ""
			}
			cur.awaiting, cur.empty = false, false
		}
		i++
	}
	return ""
}

// rdInlineFlagsLen is the length of a leading "(?aiLmsux)" (0 = none).
func rdInlineFlagsLen(s string) int {
	if !strings.HasPrefix(s, "(?") {
		return 0
	}
	j := 2
	for j < len(s) && strings.IndexByte("aiLmsux", s[j]) >= 0 {
		j++
	}
	if j > 2 && j < len(s) && s[j] == ')' {
		return j + 1
	}
	return 0
}

// ---- per-process state used by redact ---------------------------------------

var rdCustomMemo struct {
	mu  sync.Mutex
	sig string
	st  *rdCustomState
	why string
	set bool
}

// CustomCached is the process-wide _custom_state(): loaded once per
// environment (a different environment, as in tests, loads again).
func CustomCached() (*rdCustomState, string) {
	sig := strings.Join([]string{os.Getenv(CustomEnv), os.Getenv("CLAUDE_CONFIG_DIR"),
		os.Getenv("USERPROFILE"), os.Getenv("HOME")}, "\x00")
	m := &rdCustomMemo
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.set || m.sig != sig {
		m.st, m.why = CustomLoad()
		m.sig, m.set = sig, true
	}
	return m.st, m.why
}

// CustomReset forgets the loaded state (tests that rewrite the files).
func CustomReset() {
	rdCustomMemo.mu.Lock()
	rdCustomMemo.set = false
	rdCustomMemo.mu.Unlock()
	rdMemoReset()
}

// rdStatusMaxErrors is the errors[:20] cut of _persist_custom_status.
const rdStatusMaxErrors = 20

// rdStatusBody is json.dumps(payload, indent=2) of _persist_custom_status.
func rdStatusBody(st *rdCustomState, now time.Time) string {
	orNull := func(s string) string {
		if s == "" {
			return "null"
		}
		return PyJSONString(s)
	}
	var b strings.Builder
	b.WriteString("{\n  \"source\": ")
	b.WriteString(orNull(st.Source))
	b.WriteString(",\n  \"sha256\": ")
	b.WriteString(orNull(st.Sha))
	b.WriteString(",\n  \"active\": " + strconv.FormatBool(st.failure == ""))
	b.WriteString(",\n  \"failure\": " + orNull(st.failure))
	b.WriteString(",\n  \"patterns_loaded\": ")
	b.WriteString(strconv.Itoa(len(st.Patterns)))
	b.WriteString(",\n  \"entries_rejected\": ")
	b.WriteString(strconv.Itoa(st.Rejected))
	b.WriteString(",\n  \"duplicates_skipped\": ")
	b.WriteString(strconv.Itoa(st.Duplicates))
	b.WriteString(",\n  \"errors\": ")
	errs := st.Errors
	if len(errs) > rdStatusMaxErrors {
		errs = errs[:rdStatusMaxErrors]
	}
	if len(errs) == 0 {
		b.WriteString("[]")
	} else {
		b.WriteString("[")
		for i, e := range errs {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("\n    ")
			b.WriteString(PyJSONString(e))
		}
		b.WriteString("\n  ]")
	}
	b.WriteString(",\n  \"updated_at\": ")
	b.WriteString(PyJSONString(PyISOUTC(now)))
	b.WriteString("\n}")
	return b.String()
}

// rdPopWarning is credential_patterns.pop_redaction_warning(): the notice that
// custom redaction is off, once per pattern-file content ("" afterwards, or
// when nothing is wrong). A pattern this port cannot run is told the same way.
func rdPopWarning() string {
	st, why := CustomLoad()
	home, homeWhy := ClaudeHome()
	if why == "" || homeWhy != "" {
		return "" // without a home there is nowhere to remember it was said
	}
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	var msg, key string
	if why == RdWhyCustomFailed {
		source := st.Source
		if source == "" {
			source = "None"
		}
		msg = "[Token Optimizer] Custom credential redaction is INACTIVE: " + st.failure +
			" (file: " + source + "). Tool outputs and file contents are not being written " +
			"to local caches until the pattern file is fixed or removed."
		if key = st.Sha; key == "" {
			key = sum(source + "|" + st.failure)
		}
	} else {
		msg, _ = CustomProblem()
		path, _, _ := CustomPath(home)
		raw, _ := os.ReadFile(path)
		key = sum(why + "|" + string(raw))
	}
	dir := filepath.Join(home, "token-optimizer")
	flag := filepath.Join(dir, "redact-warning-"+key[:16]+".flag")
	if _, err := os.Stat(flag); err == nil {
		return ""
	}
	if os.MkdirAll(dir, 0o777) == nil {
		_ = os.WriteFile(flag, []byte("warned\r\n"), 0o666) // write_text on Windows
	}
	return msg
}

// HandOffNotice runs where a hook skips a call: a broken redaction pattern
// file is told to the user once, and then the notice is the hook's only output.
func HandOffNotice(out io.Writer) {
	if msg := rdPopWarning(); msg != "" {
		_, _ = io.WriteString(out, pyx.Dumps(pyx.Dict{{K: "systemMessage", V: msg}}, true, false)+"\n")
	}
}

// WarnOut is where _warn prints (sys.stderr); tests replace it.
var WarnOut io.Writer = os.Stderr

// WriteStatus mirrors the side effects of the first
// credential_patterns._custom_state() call of a process, in Python's order:
// the probe cache when this process measured the verdicts
// [_cache_probe_verdicts, inside _load_custom_patterns], the status file
// <claude home>/token-optimizer/redact-patterns-status.json
// [_persist_custom_status], then one stderr line per state.errors entry.
// It returns false when CustomLoad gives a reason (the caller hands off or
// withholds the write); a failed load is still recorded, once per process.
// Write errors are swallowed as in Python. The status file is written in text
// mode (Path.write_text), so on Windows every "\n" becomes "\r\n".
func WriteStatus(now time.Time) bool {
	st, why := CustomLoad()
	switch why {
	case "":
		rdReportLoad(st, now)
		return true
	case RdWhyCustomFailed:
		rdFailedOnce.Do(func() { rdReportLoad(st, now) })
	}
	return false
}

var rdFailedOnce sync.Once

func rdReportLoad(st *rdCustomState, now time.Time) {
	if st.Probed != nil {
		rdCacheProbeVerdicts(st.Dir, st.Sha, st.Probed, now)
	}
	rdPersistStatus(st, now)
	source := st.Source
	if source == "" {
		source = "None"
	}
	for _, e := range st.Errors {
		_, _ = io.WriteString(WarnOut, "[token-optimizer] custom redaction patterns ("+source+"): "+e+"\n")
	}
}

// rdPersistStatus is _persist_custom_status (best effort).
func rdPersistStatus(st *rdCustomState, now time.Time) {
	body := strings.ReplaceAll(rdStatusBody(st, now), "\n", "\r\n")
	path := filepath.Join(st.Dir, rdStatusFile)
	if rdStatusCurrent(path, body) {
		return
	}
	if err := os.MkdirAll(st.Dir, 0o777); err != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, body, 0o666)
}

// rdStatusFresh: a status file that says the same as body, apart from its
// updated_at, and was written less than this long ago is left as it is. Every
// hook process wrote it (an atomic write per process); nothing in the plugin
// reads it, it is there for a person checking the custom pattern state, and
// any change of that state (source, hash, counts, errors) is still written at
// once. updated_at then lags the latest load by under a minute.
const rdStatusFresh = 60 * time.Second

// rdStatusCurrent: path is a regular file written within rdStatusFresh whose
// content equals body up to the updated_at value.
func rdStatusCurrent(path, body string) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > int64(len(body))+64 {
		return false
	}
	if age := time.Since(fi.ModTime()); age < 0 || age >= rdStatusFresh {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	const key = `"updated_at": "`
	old := string(raw)
	i, j := strings.LastIndex(old, key), strings.LastIndex(body, key)
	if i < 0 || j < 0 || old[:i] != body[:j] {
		return false
	}
	// The rest of the old file must be only the value and the closing brace.
	tail := old[i+len(key):]
	k := strings.IndexByte(tail, '"')
	return k >= 0 && tail[k:] == "\"\r\n}" && !strings.ContainsAny(tail[:k], "\r\n\\")
}
