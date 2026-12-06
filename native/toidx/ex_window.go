package main

// ex_window.go: archive_window.py (bounded reads over an archived tool
// result) for `toidx expand`. All offsets are 0-based rune (code point)
// offsets into the stored response, as in Python; line numbers are 1-based and
// lines split on "\n" only.

import (
	"math/big"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	exDefaultWindowChars  = 6000
	exMaxMatchWindowChars = 8000
	exDefaultMatchContext = 3
	exMaxMatchContext     = 50
	exMaxMatchWindows     = 10
	exIntMax              = int64(1) << 62
)

// exSpecError is archive_window.SpecError: a bounded-read request that cannot
// be satisfied (printed as "[Error] <msg>" on stderr, exit 1).
type exSpecError struct{ msg string }

func (e exSpecError) Error() string { return e.msg }

// exReadSpec is archive_window.ReadSpec.
type exReadSpec struct {
	kind    string // "chars" | "lines" | "match"
	start   int64
	chars   int64
	lines   string
	pattern string
	context int64
	skip    int64
}

// exWindow is archive_window.Window.
type exWindow struct {
	text         string
	start, end   int
	lineStart    int
	lineEnd      int
	totalChars   int
	totalLines   int
	hasPrev      bool
	hasNext      bool
	clipped      bool
	matchedLines []int
	groupIndex   int
	groupTotal   int
}

// exPyInt is int(s, 10) for an ASCII str: surrounding whitespace, one sign,
// digits with single underscores between digits. ok=false is Python's
// ValueError (an invalid literal, or more than 4300 digits). A non-ASCII
// str may hold other Unicode digits, which this port does not judge.
func exPyInt(s string) (*big.Int, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ptQFail("int() of a non-ASCII str")
		}
	}
	s = pyStrip(s)
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return nil, false
	}
	digits := make([]byte, 0, len(s))
	prevDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits = append(digits, c)
			prevDigit = true
		case c == '_':
			if !prevDigit || i+1 >= len(s) || s[i+1] < '0' || s[i+1] > '9' {
				return nil, false
			}
			prevDigit = false
		default:
			return nil, false
		}
	}
	if len(digits) > 4300 {
		return nil, false
	}
	n, ok := new(big.Int).SetString(string(digits), 10)
	if !ok {
		return nil, false
	}
	if neg {
		n.Neg(n)
	}
	return n, true
}

// exBoundedInt is archive_window._bounded_int.
func exBoundedInt(value, flag string, lo, hi int64) (int64, error) {
	n, ok := exPyInt(value)
	if !ok {
		return 0, exSpecError{"--" + flag + " wants an integer, got " + pyReprStr(value)}
	}
	if n.Cmp(big.NewInt(lo)) < 0 || n.Cmp(big.NewInt(hi)) > 0 {
		return 0, exSpecError{"--" + flag + " must be between " + big.NewInt(lo).String() + " and " +
			big.NewInt(hi).String() + ", got " + n.String()}
	}
	return n.Int64(), nil
}

// exSpecFromFlags is archive_window.spec_from_flags: nil (and no error) for an
// empty flag map. flags maps the bare flag name to its string value.
func exSpecFromFlags(flags map[string]string) (*exReadSpec, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	var unknown []string
	for k := range flags {
		switch k {
		case "lines", "start", "chars", "match", "context", "skip":
		default:
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		for i := range unknown {
			unknown[i] = "--" + unknown[i]
		}
		return nil, exSpecError{"unknown expand option(s): " + strings.Join(unknown, ", ")}
	}
	_, hasLines := flags["lines"]
	_, hasChars := flags["chars"]
	if _, s := flags["start"]; s {
		hasChars = true
	}
	_, hasMatch := flags["match"]
	n := 0
	for _, b := range []bool{hasLines, hasChars, hasMatch} {
		if b {
			n++
		}
	}
	if n > 1 {
		return nil, exSpecError{"--lines, --start/--chars and --match are mutually exclusive"}
	}
	for _, f := range []string{"context", "skip"} {
		if _, ok := flags[f]; ok && !hasMatch {
			return nil, exSpecError{"--" + f + " requires --match"}
		}
	}
	if hasMatch && pyStrip(flags["match"]) == "" {
		return nil, exSpecError{"--match needs a non-empty pattern"}
	}
	if hasLines {
		return &exReadSpec{kind: "lines", lines: flags["lines"]}, nil
	}
	get := func(name string, def int64) string {
		if v, ok := flags[name]; ok {
			return v
		}
		return big.NewInt(def).String()
	}
	if hasMatch {
		ctx, err := exBoundedInt(get("context", exDefaultMatchContext), "context", 0, exMaxMatchContext)
		if err != nil {
			return nil, err
		}
		skip, err := exBoundedInt(get("skip", 0), "skip", 0, exIntMax)
		if err != nil {
			return nil, err
		}
		return &exReadSpec{kind: "match", pattern: flags["match"], context: ctx, skip: skip}, nil
	}
	start, err := exBoundedInt(get("start", 0), "start", 0, exIntMax)
	if err != nil {
		return nil, err
	}
	chars, err := exBoundedInt(get("chars", exDefaultWindowChars), "chars", 1, exIntMax)
	if err != nil {
		return nil, err
	}
	return &exReadSpec{kind: "chars", start: start, chars: chars}, nil
}

// exText is a stored response with its line table (_split_lines): offsets[i]
// starts line i, offsets[len-1] == len(text) is the end sentinel.
type exText struct {
	runes   []rune
	offsets []int
}

func exNewText(s string) *exText {
	t := &exText{runes: []rune(s), offsets: []int{0}}
	start := 0
	for i, r := range t.runes {
		if r == '\n' {
			t.offsets = append(t.offsets, i+1)
			start = i + 1
		}
	}
	if start < len(t.runes) {
		t.offsets = append(t.offsets, len(t.runes))
	}
	return t
}

func (t *exText) nLines() int { return len(t.offsets) - 1 }

func (t *exText) line(i int) string { return string(t.runes[t.offsets[i]:t.offsets[i+1]]) }

// lineOf is _line_of: the 0-based index of the line holding char pos (clamped).
func (t *exText) lineOf(pos int) int {
	i := sort.Search(len(t.offsets), func(k int) bool { return t.offsets[k] > pos }) - 1
	n := t.nLines()
	if i > n-1 {
		i = n - 1
	}
	if i < 0 {
		i = 0
	}
	return i
}

func (t *exText) window(start, end int, hasPrev, hasNext bool) exWindow {
	last := end - 1
	if last < start {
		last = start
	}
	return exWindow{
		text: string(t.runes[start:end]), start: start, end: end,
		lineStart: t.lineOf(start) + 1, lineEnd: t.lineOf(last) + 1,
		totalChars: len(t.runes), totalLines: t.nLines(),
		hasPrev: hasPrev, hasNext: hasNext,
	}
}

// exLineCount is archive_window.line_count.
func exLineCount(s string) int { return exNewText(s).nLines() }

// exCharWindow is archive_window.char_window.
func (t *exText) charWindow(start, length int64) (exWindow, error) {
	total := int64(len(t.runes))
	if start < 0 {
		return exWindow{}, exSpecError{"--start must be >= 0"}
	}
	if length < 1 {
		return exWindow{}, exSpecError{"--chars must be >= 1"}
	}
	if start >= total {
		return exWindow{}, exSpecError{"--start " + big.NewInt(start).String() + " is past the end (" +
			big.NewInt(total).String() + " chars)"}
	}
	end := total
	if length < total-start {
		end = start + length
	}
	return t.window(int(start), int(end), start > 0, end < total), nil
}

var exLineSpecRe = regexp.MustCompile(`^([0-9]+)(?:(?::([0-9]*))|(?:-([0-9]*)))?$`)

// exLineWindow is archive_window.line_window.
func (t *exText) lineWindow(spec string) (exWindow, error) {
	s := pyStrip(spec)
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ptQFail("--lines with a non-ASCII character (\\d matches other digits)")
		}
	}
	m := exLineSpecRe.FindStringSubmatch(s)
	if m == nil {
		return exWindow{}, exSpecError{"--lines wants A, A:B or A-B (1-based; trailing B optional = to EOF)"}
	}
	first, _ := new(big.Int).SetString(m[1], 10)
	nLines := t.nLines()
	if first.Sign() < 1 {
		return exWindow{}, exSpecError{"--lines are 1-based; the first line must be >= 1"}
	}
	nBig := big.NewInt(int64(nLines))
	if nLines == 0 || first.Cmp(nBig) > 0 {
		return exWindow{}, exSpecError{"--lines " + first.String() + ": is past the end (" + nBig.String() + " lines)"}
	}
	hasSep := strings.ContainsAny(s, ":-")
	lastN := first
	if hasSep {
		tail := m[2]
		if tail == "" {
			tail = m[3]
		}
		if tail == "" {
			lastN = nBig
		} else {
			lastN, _ = new(big.Int).SetString(tail, 10)
		}
		if lastN.Cmp(first) < 0 {
			return exWindow{}, exSpecError{"--lines end " + lastN.String() + " is before start " + first.String()}
		}
		if lastN.Cmp(nBig) > 0 {
			lastN = nBig
		}
	}
	f, l := int(first.Int64()), int(lastN.Int64())
	return t.window(t.offsets[f-1], t.offsets[l], f > 1, l < nLines), nil
}

// exMatchWindows is archive_window.match_windows: literal-substring context
// windows after skip groups, plus the total group count.
func (t *exText) matchWindows(pattern string, context, skip int64, limit int) ([]exWindow, int) {
	n := t.nLines()
	if n == 0 || pattern == "" {
		return nil, 0
	}
	var matched []int
	for i := 0; i < n; i++ {
		if strings.Contains(t.line(i), pattern) {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		return nil, 0
	}
	gap := int(2*context + 1)
	groups := [][]int{{matched[0]}}
	for _, idx := range matched[1:] {
		g := groups[len(groups)-1]
		if idx-g[len(g)-1] <= gap {
			groups[len(groups)-1] = append(g, idx)
		} else {
			groups = append(groups, []int{idx})
		}
	}
	var out []exWindow
	if skip < int64(len(groups)) {
		from := int(skip)
		to := from + limit
		if to > len(groups) {
			to = len(groups)
		}
		for gpos, group := range groups[from:to] {
			lo := max(0, group[0]-int(context))
			hi := min(n-1, group[len(group)-1]+int(context))
			ws, we := t.offsets[lo], t.offsets[hi+1]
			clipped := we-ws > exMaxMatchWindowChars
			if clipped {
				ws, we = t.clipToMatches(group, pattern)
			}
			w := t.window(ws, we, false, false)
			w.clipped = clipped
			for _, i := range group {
				w.matchedLines = append(w.matchedLines, i+1)
			}
			w.groupIndex = from + gpos + 1
			w.groupTotal = len(groups)
			out = append(out, w)
		}
	}
	return out, len(groups)
}

// clipToMatches is _clip_to_matches: a <= 8000 char range centred on the
// group's matches.
func (t *exText) clipToMatches(group []int, needle string) (int, int) {
	total := len(t.runes)
	first := t.line(group[0])
	spanS := t.offsets[group[0]]
	if i := strings.Index(first, needle); i >= 0 {
		spanS += utf8.RuneCountInString(first[:i])
	}
	lastLine := t.line(group[len(group)-1])
	lastEnd := utf8.RuneCountInString(lastLine)
	if i := strings.LastIndex(lastLine, needle); i >= 0 {
		lastEnd = utf8.RuneCountInString(lastLine[:i]) + utf8.RuneCountInString(needle)
	}
	spanE := t.offsets[group[len(group)-1]] + lastEnd
	spanLen := max(1, spanE-spanS)
	if spanLen >= exMaxMatchWindowChars {
		return spanS, min(total, spanS+exMaxMatchWindowChars)
	}
	pad := (exMaxMatchWindowChars - spanLen) / 2
	ws := max(0, spanS-pad)
	we := min(total, ws+exMaxMatchWindowChars)
	ws = max(0, we-exMaxMatchWindowChars)
	return ws, we
}
