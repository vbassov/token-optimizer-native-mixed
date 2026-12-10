package main

// rp_fmt.go: Python's format-spec mini-language for the report commands
// (measure.py report, snapshot, compare, savings, trends, compression-stats,
// cache-report, session-cost and the keep-warm reports print f-strings).
//
//	rpF(v, spec) is format(v, spec) for an int, float, bool or str value:
//	[[fill]align][sign][0][width][,][.precision][type], type one of
//	d f F % s or none.
//
// Anything outside that subset (another type letter, "_" grouping, "#",
// a container value) hands off through ptQFail.

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

type rpSpec struct {
	fill      rune
	align     byte // 0, '<', '>', '^', '='
	sign      byte // 0, '+', '-', ' '
	zero      bool
	width     int
	comma     bool
	prec      int // -1 = none
	typ       byte
	hasFill   bool
	hasAlign  bool
	precGiven bool
}

func rpParseSpec(spec string) rpSpec {
	s := rpSpec{fill: ' ', prec: -1}
	r := []rune(spec)
	i := 0
	isAlign := func(c rune) bool { return c == '<' || c == '>' || c == '^' || c == '=' }
	if len(r) >= 2 && isAlign(r[1]) {
		s.fill, s.align, s.hasFill, s.hasAlign = r[0], byte(r[1]), true, true
		i = 2
	} else if len(r) >= 1 && isAlign(r[0]) {
		s.align, s.hasAlign = byte(r[0]), true
		i = 1
	}
	if i < len(r) && (r[i] == '+' || r[i] == '-' || r[i] == ' ') {
		s.sign = byte(r[i])
		i++
	}
	if i < len(r) && r[i] == '#' {
		ptQFail("format spec with #")
	}
	if i < len(r) && r[i] == '0' {
		s.zero = true
		i++
	}
	start := i
	for i < len(r) && r[i] >= '0' && r[i] <= '9' {
		i++
	}
	if i > start {
		s.width, _ = strconv.Atoi(string(r[start:i]))
	}
	if i < len(r) && r[i] == ',' {
		s.comma = true
		i++
	}
	if i < len(r) && r[i] == '_' {
		ptQFail("format spec with _ grouping")
	}
	if i < len(r) && r[i] == '.' {
		i++
		start = i
		for i < len(r) && r[i] >= '0' && r[i] <= '9' {
			i++
		}
		if i == start {
			ptQFail("format spec precision")
		}
		s.prec, _ = strconv.Atoi(string(r[start:i]))
		s.precGiven = true
	}
	if i < len(r) {
		s.typ = byte(r[i])
		i++
	}
	if i != len(r) {
		ptQFail("format spec " + spec)
	}
	switch s.typ {
	case 0, 'd', 'f', 'F', '%', 's':
	default:
		ptQFail("format type " + string(s.typ))
	}
	if s.zero && !s.hasAlign {
		s.fill, s.align = '0', '='
	}
	return s
}

// rpF is format(v, spec).
func rpF(v any, spec string) string {
	s := rpParseSpec(spec)
	switch x := v.(type) {
	case string:
		if s.typ != 0 && s.typ != 's' || s.sign != 0 || s.comma {
			ptQFail("format of a str with a numeric spec")
		}
		if s.precGiven {
			x = runeHead(x, s.prec)
		}
		return rpPad(x, s, '<')
	case bool:
		if spec == "" {
			if x {
				return "True"
			}
			return "False"
		}
		if x {
			return rpF(int64(1), spec)
		}
		return rpF(int64(0), spec)
	case int:
		return rpF(int64(x), spec)
	case json.Number, pyNum:
		n, _ := ptQNumOf(x)
		return rpF(n.value(), spec)
	case int64:
		switch s.typ {
		case 'f', 'F', '%':
			return rpFormatFloat(pyI(x).float(), s)
		case 's':
			ptQFail("format of an int with s")
		}
		if s.precGiven {
			ptQFail("format of an int with a precision")
		}
		neg := x < 0
		digits := strconv.FormatUint(uint64(x), 10)
		if neg {
			digits = strconv.FormatUint(uint64(-x), 10)
			if x == math.MinInt64 {
				digits = "9223372036854775808"
			}
		}
		if s.comma {
			digits = rpGroup(digits)
		}
		return rpPadNum(digits, neg, s)
	case float64:
		if s.typ == 'd' || s.typ == 's' {
			ptQFail("format of a float with d or s")
		}
		if s.typ == 0 && !s.precGiven {
			if s.comma {
				ptQFail("format of a float with , and no type")
			}
			r := pyFloatStr(math.Abs(x))
			return rpPadNum(r, math.Signbit(x) && !math.IsNaN(x), s)
		}
		return rpFormatFloat(x, s)
	}
	ptQFail("format of an unexpected type")
	return ""
}

func rpFormatFloat(f float64, s rpSpec) string {
	prec := s.prec
	if prec < 0 {
		prec = 6
	}
	if s.typ == 0 { // a precision and no type: like 'g' with at least one digit
		ptQFail("format of a float with a precision and no type")
	}
	suffix := ""
	if s.typ == '%' {
		f = f * 100
		suffix = "%"
	}
	neg := math.Signbit(f) && !math.IsNaN(f)
	var body string
	switch {
	case math.IsNaN(f):
		body = "nan"
	case math.IsInf(f, 0):
		body = "inf"
	default:
		body = strconv.FormatFloat(math.Abs(f), 'f', prec, 64)
	}
	if s.typ == 'F' {
		body = strings.ToUpper(body)
	}
	if s.comma && !math.IsNaN(f) && !math.IsInf(f, 0) {
		intPart, frac, hasFrac := strings.Cut(body, ".")
		body = rpGroup(intPart)
		if hasFrac {
			body += "." + frac
		}
	}
	return rpPadNum(body+suffix, neg, s)
}

// rpGroup puts a comma between each group of three digits.
func rpGroup(digits string) string {
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	for i := 0; i < len(digits); i++ {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(digits[i])
	}
	return b.String()
}

func rpPadNum(body string, neg bool, s rpSpec) string {
	sign := ""
	switch {
	case neg:
		sign = "-"
	case s.sign == '+':
		sign = "+"
	case s.sign == ' ':
		sign = " "
	}
	if s.align == '=' {
		n := s.width - utf8.RuneCountInString(sign) - utf8.RuneCountInString(body)
		if n > 0 {
			if s.zero && s.comma && s.fill == '0' {
				ptQFail("zero padding with grouping")
			}
			body = strings.Repeat(string(s.fill), n) + body
		}
		return sign + body
	}
	return rpPad(sign+body, s, '>')
}

func rpPad(text string, s rpSpec, def byte) string {
	n := s.width - utf8.RuneCountInString(text)
	if n <= 0 {
		return text
	}
	align := s.align
	if align == 0 {
		align = def
	}
	fill := string(s.fill)
	switch align {
	case '<':
		return text + strings.Repeat(fill, n)
	case '^':
		left := n / 2
		return strings.Repeat(fill, left) + text + strings.Repeat(fill, n-left)
	case '=':
		ptQFail("= alignment of a str")
	}
	return strings.Repeat(fill, n) + text
}

// rpStr is str(v) as an f-string prints a scalar.
func rpStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return x
	}
	return ptQStr(v)
}

// ---- dict helpers ----------------------------------------------------------------------------

// rpGet is d.get(key, def) on a dict (jsonObj); a value that is not a dict
// raises AttributeError in Python: hand off.
func rpGet(d any, key string, def any) any {
	switch x := d.(type) {
	case jsonObj:
		if v, ok := jsonObjGet(x, key); ok {
			return v
		}
		return def
	case nil:
		ptQFail(".get on None")
	}
	ptQFail(".get on a value that is not a dict")
	return nil
}

// rpIdx is d[key]: a missing key or a non-dict raises: hand off.
func rpIdx(d any, key string) any {
	o, ok := d.(jsonObj)
	if !ok {
		ptQFail("subscript of a value that is not a dict")
	}
	v, has := jsonObjGet(o, key)
	if !has {
		ptQFail("KeyError " + key)
	}
	return v
}

// rpOr is `a or b`.
func rpOr(a, b any) any {
	if ptQTruthy(a) {
		return a
	}
	return b
}

// rpDict is `x or {}` for a value that must then be a dict.
func rpDict(v any) jsonObj {
	if !ptQTruthy(v) {
		return jsonObj{}
	}
	o, ok := v.(jsonObj)
	if !ok {
		ptQFail("value that is not a dict")
	}
	return o
}

// rpList is `x or []` for a value that must then be a list.
func rpList(v any) []any {
	if !ptQTruthy(v) {
		return nil
	}
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	ptQFail("value that is not a list")
	return nil
}

// rpNum is v as a number for arithmetic (TypeError otherwise: hand off).
func rpNum(v any) pyNum { return ptQMustNum(v) }

// rpFloat is float(v or 0).
func rpFloat(v any) float64 {
	if !ptQTruthy(v) {
		return 0
	}
	f, kind := pyFloatAny(v)
	if kind != pyFloatOK {
		ptQFail("float() raises")
	}
	return f
}

// rpInt is int(v or 0) for a number (or a numeric str).
func rpInt(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case string:
		n, valid, sure := pyIntStr(x)
		if !valid || !sure {
			ptQFail("int() of a str")
		}
		return n
	}
	n := ptQMustNum(v)
	if n.isF {
		return pyTruncInt(n.f)
	}
	return n.i
}

// rpLen is len(v) of a list, dict or str.
func rpLen(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case []string:
		return len(x)
	case jsonObj:
		return len(x)
	case string:
		return runeLen(x)
	}
	ptQFail("len() of an unexpected type")
	return 0
}

// rpPlural is ” if n == 1 else 's'.
func rpPlural(n int64) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// rpWordsepRe is textwrap.TextWrapper.wordsep_re (CPython 3.12), without re.VERBOSE.
const rpWordsepRe = `([\t\n\x0b\x0c\r ]+` +
	`|(?<=[\w!"'&.,?])-{2,}(?=\w)` +
	`|[^\t\n\x0b\x0c\r ]+?(?:-(?:(?<=[^\d\W]{2}-)|(?<=[^\d\W]-[^\d\W]-))(?=[^\d\W]-?[^\d\W])` +
	`|(?=[\t\n\x0b\x0c\r ]|\Z)` +
	`|(?<=[\w!"'&.,?])(?=-{2,}\w)))`

var rpWordsep struct {
	once sync.Once
	re   *regexp2.Regexp
}

// rpWrap is textwrap.wrap(text, width) with the default options.
func rpWrap(text string, width int) []string {
	rpWordsep.once.Do(func() { rpWordsep.re, _ = reCompile(rpWordsepRe, 0) })
	if rpWordsep.re == nil {
		ptQFail("textwrap word separator pattern")
	}
	if pyUnicodeRisky(text) {
		ptQFail("textwrap of text with new unicode characters")
	}
	// _munge_whitespace: expandtabs(8), then every whitespace char becomes a space.
	if strings.ContainsRune(text, '\t') {
		ptQFail("textwrap of text with tabs")
	}
	text = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\x0b', '\x0c', '\r':
			return ' '
		}
		return r
	}, text)
	var chunks []string
	for _, c := range reSplit(rpWordsep.re, text) {
		if c != "" {
			chunks = append(chunks, c)
		}
	}
	isWS := func(s string) bool { return stripSpace(s) == "" }
	var lines []string
	for len(chunks) > 0 {
		var cur []string
		curLen := 0
		if isWS(chunks[0]) && len(lines) > 0 {
			chunks = chunks[1:]
		}
		for len(chunks) > 0 {
			l := runeLen(chunks[0])
			if curLen+l > width {
				break
			}
			cur = append(cur, chunks[0])
			chunks = chunks[1:]
			curLen += l
		}
		if len(chunks) > 0 && runeLen(chunks[0]) > width { // _handle_long_word
			spaceLeft := width - curLen
			if width < 1 {
				spaceLeft = 1
			}
			chunk := chunks[0]
			end := spaceLeft
			if runeLen(chunk) > spaceLeft {
				head := []rune(chunk)[:spaceLeft]
				if h := strings.LastIndex(string(head), "-"); h >= 0 {
					hr := utf8.RuneCountInString(string(head)[:h])
					if hr > 0 && strings.Trim(string(head)[:h], "-") != "" {
						end = hr + 1
					}
				}
			}
			cur = append(cur, runeHead(chunk, end))
			chunks[0] = runeSliceFrom(chunk, end)
		}
		if len(cur) > 0 && isWS(cur[len(cur)-1]) {
			cur = cur[:len(cur)-1]
		}
		if len(cur) > 0 {
			lines = append(lines, strings.Join(cur, ""))
		}
	}
	return lines
}
