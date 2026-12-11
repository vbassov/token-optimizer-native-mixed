package pyx

// pt_json.go: the hook payload as Python's json.loads sees it, and
// json.dumps output byte for byte.
//
// Values are decoded with encoding/json (UseNumber) into nil, bool, string,
// json.Number, []any and map[string]any. A payload this port could read
// differently from json.loads is refused (ptParsePayload ok=false) and the
// call goes to Python: lone surrogate escapes (Go turns them into U+FFFD,
// Python keeps them), nesting deep enough for Python's RecursionError, and
// whatever parseHookPayload already refuses.

import (
	"encoding/json"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const PtMaxDepth = 400 // json.loads recursion limit is ~1000 frames; stay well below

// PtSurrogatesPaired: every \uD800-\uDBFF escape is followed by a
// \uDC00-\uDFFF escape and every low one follows a high one.
func PtSurrogatesPaired(b []byte) bool {
	hex4 := func(i int) (int, bool) {
		if i+6 > len(b) || b[i] != '\\' || b[i+1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(b[i+2:i+6]), 16, 32)
		return int(v), err == nil
	}
	inStr := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			continue
		}
		switch c {
		case '"':
			inStr = false
		case '\\':
			if i+1 < len(b) && b[i+1] == 'u' {
				v, ok := hex4(i)
				if !ok {
					return false
				}
				if v >= 0xDC00 && v <= 0xDFFF {
					return false
				}
				if v >= 0xD800 && v <= 0xDBFF {
					w, ok := hex4(i + 6)
					if !ok || w < 0xDC00 || w > 0xDFFF {
						return false
					}
					i += 6
				}
				i += 5
			} else {
				i++
			}
		}
	}
	return true
}

func PtDepth(b []byte) int {
	depth, maxD, inStr := 0, 0, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			maxD = max(maxD, depth)
		case '}', ']':
			depth--
		}
	}
	return maxD
}

// RuneLen is len() of a Python str.
func RuneLen(s string) int { return utf8.RuneCountInString(s) }

// RuneHead is s[:n] in code points.
func RuneHead(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// RuneTail is s[-n:] in code points (n > 0).
func RuneTail(s string, n int) string {
	c := RuneLen(s)
	if n >= c {
		return s
	}
	return RuneSliceFrom(s, c-n)
}

// RuneSliceFrom is s[n:].
func RuneSliceFrom(s string, n int) string {
	if n <= 0 {
		return s
	}
	i := 0
	for j := range s {
		if i == n {
			return s[j:]
		}
		i++
	}
	return ""
}

// NumberIsInt: a JSON number json.loads turns into an int.
func NumberIsInt(n json.Number) bool {
	return !strings.ContainsAny(string(n), ".eE")
}

// IntRepr is str() of the int json.loads makes from n.
func IntRepr(n json.Number) string {
	var z big.Int
	if _, ok := z.SetString(string(n), 10); !ok {
		return string(n)
	}
	return z.String()
}

// FloatOf is float(literal) as json.loads computes it.
func FloatOf(n json.Number) float64 {
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f // ±Inf or 0, as Python's float()
		}
	}
	return f
}

// StrScalar is str(v) for None/bool/int/float/str; ok=false for
// containers (their repr is not reproduced here).
func StrScalar(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "None", true
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case string:
		return x, true
	case json.Number:
		if NumberIsInt(x) {
			return IntRepr(x), true
		}
		return FloatStr(FloatOf(x)), true
	}
	return "", false
}

// FloatStr is str(float) / repr(float).
func FloatStr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f != f:
		return "nan"
	}
	return Repr(f)
}

// StrOrEmpty is str(d.get(key) or ""): exact=false for a truthy container.
func StrOrEmpty(d map[string]any, key string) (string, bool) {
	v := d[key]
	if !PyTruthy(v) {
		return "", true
	}
	return StrScalar(v)
}

// JsonDumps is json.dumps(v, ensure_ascii=ensureASCII, sort_keys=sortKeys)
// with the default separators. Map keys come out sorted when sortKeys, else
// in Go's map order (callers that need insertion order use JsonObj).
func JsonDumps(v any, ensureASCII, sortKeys bool) string {
	var b strings.Builder
	JsonDumpTo(&b, v, ensureASCII, sortKeys)
	return b.String()
}

// JsonObj is a dict with insertion order, for records the port builds itself.
type JsonObj []JsonKV

type JsonKV struct {
	K string `json:"-"`
	V any    `json:"-"`
}

// JsonRaw is a pre-encoded JSON fragment.
type JsonRaw string

func JsonDumpTo(b *strings.Builder, v any, ea, sk bool) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		JsonDumpStr(b, x, ea)
	case JsonRaw:
		b.WriteString(string(x))
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		jsonDumpFloat(b, x)
	case json.Number:
		if NumberIsInt(x) {
			b.WriteString(IntRepr(x))
		} else {
			jsonDumpFloat(b, FloatOf(x))
		}
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			JsonDumpTo(b, e, ea, sk)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			JsonDumpStr(b, e, ea)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		if sk {
			sort.Strings(keys) // UTF-8 byte order == code point order
		}
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			JsonDumpStr(b, k, ea)
			b.WriteString(": ")
			JsonDumpTo(b, x[k], ea, sk)
		}
		b.WriteByte('}')
	case JsonObj:
		kvs := x
		if sk {
			kvs = append(JsonObj(nil), x...)
			sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
		}
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteString(", ")
			}
			JsonDumpStr(b, kv.K, ea)
			b.WriteString(": ")
			JsonDumpTo(b, kv.V, ea, sk)
		}
		b.WriteByte('}')
	default:
		panic("jsonDumps: unsupported type")
	}
}

func jsonDumpFloat(b *strings.Builder, f float64) {
	switch {
	case math.IsInf(f, 1):
		b.WriteString("Infinity")
	case math.IsInf(f, -1):
		b.WriteString("-Infinity")
	case f != f:
		b.WriteString("NaN")
	default:
		b.WriteString(Repr(f))
	}
}

const HexDigits = "0123456789abcdef"

// JsonDumpStr is json's string encoder (py_encode_basestring[_ascii]).
func JsonDumpStr(b *strings.Builder, s string, ea bool) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20:
				b.WriteString(`\u00`)
				b.WriteByte(HexDigits[r>>4])
				b.WriteByte(HexDigits[r&0xF])
			case ea && r > 0x7E && r != 0x7F || ea && r == 0x7F:
				if r >= 0x10000 {
					r -= 0x10000
					hi, lo := 0xD800+(r>>10), 0xDC00+(r&0x3FF)
					jsonEscapeU4(b, hi)
					jsonEscapeU4(b, lo)
				} else {
					jsonEscapeU4(b, r)
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

func jsonEscapeU4(b *strings.Builder, r rune) {
	b.WriteString(`\u`)
	b.WriteByte(HexDigits[(r>>12)&0xF])
	b.WriteByte(HexDigits[(r>>8)&0xF])
	b.WriteByte(HexDigits[(r>>4)&0xF])
	b.WriteByte(HexDigits[r&0xF])
}

func ValidJSON(b []byte) bool { return utf8.Valid(b) && json.Valid(b) }
