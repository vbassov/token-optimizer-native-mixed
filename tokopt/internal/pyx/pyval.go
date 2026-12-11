package pyx

// Python semantics for values decoded from transcript JSON.
//
// Values come from valyala/fastjson (a reusable, allocation-light parser);
// nil means "key absent". Every line is first checked with encoding/json's
// strict validator, so fastjson only ever sees valid JSON.
//
// The ports in turns.go and session.go only handle the common, well-formed
// shapes. Anything whose Python behavior is not replicated exactly here
// (numbers written as strings, lone surrogates, integers beyond 2^53,
// non-standard timestamps...) calls fb(), which abandons the native result
// for that file so Python computes it instead.

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/valyala/fastjson"
)

type FallbackErr struct{ Reason string }

func Fb(reason string) { panic(FallbackErr{reason}) }

type Val = *fastjson.Value

// Jkind: 0 absent, 'n' null, 't' true, 'f' false, '"' string, '[' array,
// '{' object, '0' number.
func Jkind(v Val) byte {
	if v == nil {
		return 0
	}
	switch v.Type() {
	case fastjson.TypeNull:
		return 'n'
	case fastjson.TypeTrue:
		return 't'
	case fastjson.TypeFalse:
		return 'f'
	case fastjson.TypeString:
		return '"'
	case fastjson.TypeArray:
		return '['
	case fastjson.TypeObject:
		return '{'
	}
	return '0'
}

func IsStr(v Val) bool { return Jkind(v) == '"' }

func IsObj(v Val) bool { return Jkind(v) == '{' }

func IsArr(v Val) bool { return Jkind(v) == '[' }

// IsNone: Python None (key absent, or JSON null).
func IsNone(v Val) bool { k := Jkind(v); return k == 0 || k == 'n' }

// Get is dict.get(key) on a decoded object: json.loads keeps the LAST of
// duplicate keys, fastjson's Get the first, so scan them all.
func Get(v Val, key string) Val {
	if v == nil || v.Type() != fastjson.TypeObject {
		return nil
	}
	o, _ := v.Object()
	var found Val
	o.Visit(func(k []byte, item *fastjson.Value) {
		if string(k) == key {
			found = item
		}
	})
	return found
}

// getObj is `x.get(key)` where x is known to be a dict or {} (absent).
func Items(v Val) []*fastjson.Value {
	if v == nil || v.Type() != fastjson.TypeArray {
		return nil
	}
	a, _ := v.Array()
	return a
}

func numFloat(v Val) float64 {
	if n, err := v.Int64(); err == nil {
		return float64(n)
	}
	var buf [48]byte
	f, err := strconv.ParseFloat(string(v.MarshalTo(buf[:0])), 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f // ±Inf on overflow, 0 on underflow, like Python's float()
		}
		Fb("number")
	}
	return f
}

// Truthy is Python's bool() of the decoded value; absent counts as None.
func Truthy(v Val) bool {
	switch Jkind(v) {
	case 0, 'n', 'f':
		return false
	case 't':
		return true
	case '"':
		b, _ := v.StringBytes()
		return len(b) > 0
	case '[':
		a, _ := v.Array()
		return len(a) > 0
	case '{':
		o, _ := v.Object()
		return o.Len() > 0
	}
	return numFloat(v) != 0
}

// OrVal is Python's `a or b`.
func OrVal(a, b Val) Val {
	if Truthy(a) {
		return a
	}
	return b
}

const MaxExactInt = 1 << 53

// SafeInt is runtime._safe_int: int(float(value or 0)), 0 on garbage.
func SafeInt(v Val) int64 {
	if !Truthy(v) {
		return 0
	}
	switch Jkind(v) {
	case 't':
		return 1
	case '"':
		Fb("numeric string") // float("...") parsing rules are not ported
	case '[', '{':
		return 0 // float() raises TypeError -> 0
	}
	if n, err := v.Int64(); err == nil && n >= -MaxExactInt && n <= MaxExactInt {
		return n
	}
	f := numFloat(v)
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return 0 // int(inf) raises OverflowError -> 0
	}
	t := math.Trunc(f)
	if math.Abs(t) > MaxExactInt {
		Fb("integer beyond 2^53")
	}
	return int64(t)
}

// FloatValid is `math.isfinite(float(v)) and float(v) >= 0` with a raised
// TypeError/OverflowError mapped to false (runtime._valid_context_usage).
func FloatValid(v Val) bool {
	switch Jkind(v) {
	case 0, 'n', '[', '{':
		return false
	case 't', 'f':
		return true
	case '"':
		Fb("numeric string")
	}
	f := numFloat(v)
	return !math.IsInf(f, 0) && !math.IsNaN(f) && f >= 0
}

// StrVal decodes a JSON string. Lone surrogate escapes reach it only as
// their stand-ins (CheckLine, countedParse), so fastjson's unescape matches
// Python's character for character.
func StrVal(v Val) string {
	b, _ := v.StringBytes()
	return string(b)
}

func StrEq(v Val, s string) bool {
	if !IsStr(v) {
		return false
	}
	b, _ := v.StringBytes()
	return string(b) == s
}

// StrKey is str(value) for a value used as a dict key or an id: only real
// strings are supported natively.
func StrKey(v Val) string {
	if !IsStr(v) {
		Fb("non-string id")
	}
	return StrVal(v)
}

// CheckLine rejects lines the fastjson path must not interpret: invalid
// JSON or UTF-8 (verbatim copies of uncertain source lines). It returns the
// line to parse: lone surrogate escapes become their stand-ins
// (json_surrogate.go), and the caller makes sure none reaches its result.
func CheckLine(m *SurMasker, b []byte) []byte {
	if !ValidJSON(b) {
		Fb("unparsed projection line")
	}
	b, ok := m.Line(b)
	if !ok {
		Fb("surrogate escape")
	}
	return b
}

// RawJSON re-encodes a value as JSON for output: numbers keep their exact
// literal, strings are re-escaped without HTML escaping, key order and
// duplicates are kept (json.loads resolves them the same way).
func RawJSON(dst []byte, v Val) []byte {
	switch Jkind(v) {
	case 0, 'n':
		return append(dst, "null"...)
	case 't':
		return append(dst, "true"...)
	case 'f':
		return append(dst, "false"...)
	case '"':
		b, _ := v.StringBytes()
		return appendStr(dst, string(b))
	case '0':
		return v.MarshalTo(dst)
	case '[':
		dst = append(dst, '[')
		for i, it := range Items(v) {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = RawJSON(dst, it)
		}
		return append(dst, ']')
	}
	o, _ := v.Object()
	dst = append(dst, '{')
	first := true
	o.Visit(func(k []byte, item *fastjson.Value) {
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = appendStr(dst, string(k))
		dst = append(dst, ':')
		dst = RawJSON(dst, item)
	})
	return append(dst, '}')
}

// RawOrNullV copies a value out of the parser (which reuses its memory).
func RawOrNullV(v Val) []byte { return RawJSON(nil, v) }

// IsPySpace is str.isspace() for one character.
func IsPySpace(c rune) bool {
	switch {
	case c >= 0x09 && c <= 0x0d, c >= 0x1c && c <= 0x20, c == 0x85, c == 0xa0,
		c == 0x1680, c >= 0x2000 && c <= 0x200a, c == 0x2028, c == 0x2029,
		c == 0x202f, c == 0x205f, c == 0x3000:
		return true
	}
	return false
}

func StripSpaceLeft(s string) string {
	for i, c := range s {
		if !IsPySpace(c) {
			return s[i:]
		}
	}
	return ""
}

// DT is an aware datetime from datetime.fromisoformat.
type DT struct {
	Us                     int64 // UTC epoch microseconds
	off                    int   // UTC offset in seconds
	y, mo, d, h, mi, s, fr int   // wall clock fields as written, fr in microseconds
}

func Digits(s string, i, n int) (int, bool) {
	if i+n > len(s) {
		return 0, false
	}
	v := 0
	for _, c := range s[i : i+n] {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// ParseISO accepts exactly YYYY-MM-DDTHH:MM:SS[.fff|.ffffff](Z|±HH:MM),
// the shape Claude Code writes. ok=false means "not this shape": the caller
// must fall back, because Python's fromisoformat accepts many more forms.
func ParseISO(s string) (DT, bool) {
	var t DT
	var ok bool
	if len(s) < 20 || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return t, false
	}
	if t.y, ok = Digits(s, 0, 4); !ok {
		return t, false
	}
	if t.mo, ok = Digits(s, 5, 2); !ok {
		return t, false
	}
	if t.d, ok = Digits(s, 8, 2); !ok {
		return t, false
	}
	if t.h, ok = Digits(s, 11, 2); !ok {
		return t, false
	}
	if t.mi, ok = Digits(s, 14, 2); !ok {
		return t, false
	}
	if t.s, ok = Digits(s, 17, 2); !ok {
		return t, false
	}
	i := 19
	if s[i] == '.' {
		n := 0
		for i+1+n < len(s) && s[i+1+n] >= '0' && s[i+1+n] <= '9' {
			n++
		}
		if n != 3 && n != 6 {
			return t, false
		}
		v, _ := Digits(s, i+1, n)
		if n == 3 {
			v *= 1000
		}
		t.fr = v
		i += 1 + n
	}
	rest := s[i:]
	switch {
	case rest == "Z":
		t.off = 0
	case len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':':
		hh, ok1 := Digits(rest, 1, 2)
		mm, ok2 := Digits(rest, 4, 2)
		if !ok1 || !ok2 || hh > 23 || mm > 59 {
			return t, false
		}
		t.off = hh*3600 + mm*60
		if rest[0] == '-' {
			t.off = -t.off
		}
	default:
		return t, false
	}
	if t.y < 1 || t.mo < 1 || t.mo > 12 || t.d < 1 || t.h > 23 || t.mi > 59 || t.s > 59 {
		return t, false
	}
	wall := time.Date(t.y, time.Month(t.mo), t.d, t.h, t.mi, t.s, t.fr*1000, time.UTC)
	if wall.Day() != t.d || wall.Month() != time.Month(t.mo) {
		return t, false // e.g. Feb 30
	}
	t.Us = wall.UnixMicro() - int64(t.off)*1_000_000
	return t, true
}

// IsoTS parses a timestamp value that Python would try to parse
// (truthy str); a str outside the supported shape falls back.
func IsoTS(v Val) DT {
	t, ok := ParseISO(StrVal(v))
	if !ok {
		Fb("timestamp shape")
	}
	return t
}

// isoformat is datetime.isoformat() of a parsed aware datetime.
func (t DT) Isoformat() string {
	b := make([]byte, 0, 32)
	pad := func(v, n int) {
		s := strconv.Itoa(v)
		for len(s) < n {
			s = "0" + s
		}
		b = append(b, s...)
	}
	pad(t.y, 4)
	b = append(b, '-')
	pad(t.mo, 2)
	b = append(b, '-')
	pad(t.d, 2)
	b = append(b, 'T')
	pad(t.h, 2)
	b = append(b, ':')
	pad(t.mi, 2)
	b = append(b, ':')
	pad(t.s, 2)
	if t.fr != 0 {
		b = append(b, '.')
		pad(t.fr, 6)
	}
	off := t.off
	if off < 0 {
		b = append(b, '-')
		off = -off
	} else {
		b = append(b, '+')
	}
	pad(off/3600, 2)
	b = append(b, ':')
	pad(off%3600/60, 2)
	return string(b)
}

// timestamp is datetime.timestamp(): microseconds / 10**6, correctly rounded.
func (t DT) Timestamp() float64 { return float64(t.Us) / 1e6 }

// SecondsBetween is (a - b).total_seconds().
func SecondsBetween(a, b DT) float64 { return float64(a.Us-b.Us) / 1e6 }

// DivideNearest is CPython's divide_nearest (round half to even).
func DivideNearest(m, n int64) int64 {
	q, r := m/n, m%n
	if r < 0 {
		q--
		r += n
	}
	twice := 2 * r
	if twice > n || (twice == n && q%2 != 0) {
		q++
	}
	return q
}

// RpDigitValue is the decimal value of an Nd digit: Unicode encodes every
// decimal digit set as a contiguous run from zero to nine (runs may abut, as
// the mathematical digits do, always in whole sets of ten).
func RpDigitValue(r rune) int {
	if r <= '9' {
		return int(r - '0')
	}
	start := r
	for unicode.IsDigit(start - 1) {
		start--
	}
	return int(r-start) % 10
}

// SsDmnUniversalNewlines is text-mode reading's newline translation.
func SsDmnUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// UpsFmtAny is the f-string rendering of a JSON scalar.
func UpsFmtAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if b, ok := v.(bool); ok {
		if b {
			return "True"
		}
		return "False"
	}
	if v == nil {
		return "None"
	}
	return PtQStr(v)
}

// UpsRepr is repr(s) for a str, with Python's quote choice and escapes. A
// byte that is not valid UTF-8 is what os.fsdecode's surrogateescape keeps as
// U+DC80..U+DCFF, so it prints as \udcXX.
func UpsRepr(s string) string {
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for i, r := range s {
		if r == utf8.RuneError {
			if _, n := utf8.DecodeRuneInString(s[i:]); n == 1 {
				b.WriteString(`\udc` + hex2(int(s[i])))
				continue
			}
		}
		switch {
		case r == q || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + hex2(int(r)))
		case r < 0x7f:
			b.WriteRune(r)
		default:
			if unicode.IsPrint(r) {
				b.WriteRune(r)
			} else if r < 0x100 {
				b.WriteString(`\x` + hex2(int(r)))
			} else if r < 0x10000 {
				b.WriteString(`\u` + HexN(int(r), 4))
			} else {
				b.WriteString(`\U` + HexN(int(r), 8))
			}
		}
	}
	b.WriteRune(q)
	return b.String()
}

func HexN(v, n int) string {
	const digits = "0123456789abcdef"
	out := make([]byte, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = digits[v&15]
		v >>= 4
	}
	return string(out)
}

func hex2(v int) string { return HexN(v, 2) }

// UpsScalarText is str(value or "") for the scalars a sidecar holds.
func UpsScalarText(v any) string {
	if !PtQTruthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return PtQStr(v)
}

// Sum is CPython 3.12+ sum() of floats from start 0 (Neumaier compensation).
func Sum(xs []float64) float64 {
	f, c := 0.0, 0.0
	for _, x := range xs {
		t := float64(f + x)
		if math.Abs(f) >= math.Abs(x) {
			c = float64(c + float64(float64(f-t)+x))
		} else {
			c = float64(c + float64(float64(x-t)+f))
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f = float64(f + c)
	}
	return f
}
