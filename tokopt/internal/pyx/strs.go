package pyx

// strs.go: string helpers with Python's semantics: str.strip / split /
// splitlines, truthiness, ASCII tests, integer formatting, the token estimate,
// UTF-8 decoding with replacement and the ISO timestamp of datetime.now().

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CmDecodeUTF8Replace is bytes.decode("utf-8", errors="replace") (one U+FFFD per
// maximal ill-formed subpart, as CPython does).
func CmDecodeUTF8Replace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		var need int
		lo, hi := byte(0x80), byte(0xBF)
		switch {
		case c >= 0xC2 && c <= 0xDF:
			need = 1
		case c == 0xE0:
			need, lo = 2, 0xA0
		case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
			need = 2
		case c == 0xED:
			need, hi = 2, 0x9F
		case c == 0xF0:
			need, lo = 3, 0x90
		case c >= 0xF1 && c <= 0xF3:
			need = 3
		case c == 0xF4:
			need, hi = 3, 0x8F
		default:
			out.WriteString("�")
			i++
			continue
		}
		j := i + 1
		ok := true
		for k := 0; k < need; k++ {
			if j >= len(b) {
				ok = false
				break
			}
			l, h := byte(0x80), byte(0xBF)
			if k == 0 {
				l, h = lo, hi
			}
			if b[j] < l || b[j] > h {
				ok = false
				break
			}
			j++
		}
		if ok {
			out.Write(b[i:j])
		} else {
			out.WriteString("�")
		}
		i = j
	}
	return out.String()
}

func StripSpace(s string) string {
	s = StripSpaceLeft(s)
	for len(s) > 0 {
		r, n := utf8.DecodeLastRuneInString(s)
		if !IsPySpace(r) {
			break
		}
		s = s[:len(s)-n]
	}
	return s
}

// PyTruthy is bool() of a json.loads value (decoded with UseNumber).
func PyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case json.Number:
		// int(...) / float(...) of the literal: overflow is inf (truthy),
		// underflow is 0.0 (falsy), exactly what ParseFloat reports.
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
				return f != 0 || math.IsInf(f, 0)
			}
			return true
		}
		return f != 0
	}
	return true
}

func PtASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// PtASCIIDigits: the matched \d+ is plain ASCII (int() of other Unicode
// digits is not reproduced). nonZero reports int(s) != 0.
func PtASCIIDigits(s string) (ok, nonZero bool) {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false, false
		}
	}
	return s != "", strings.TrimLeft(s, "0") != ""
}

// PtEstimateTokens is token_estimate.estimate_tokens.
func PtEstimateTokens(text string) int64 {
	if text == "" {
		return 0
	}
	n, cjk, ascii := 0, 0, true
	for _, r := range text {
		n++
		if r >= 0x80 {
			ascii = false
		}
		if r >= 0x3040 && r <= 0x30FF || r >= 0x3400 && r <= 0x4DBF || r >= 0x4E00 && r <= 0x9FFF ||
			r >= 0xAC00 && r <= 0xD7A3 || r >= 0xF900 && r <= 0xFAFF || r >= 0xFF00 && r <= 0xFFEF ||
			r >= 0x20000 && r <= 0x2FA1F {
			cjk++
		}
	}
	if ascii {
		return max(1, int64(math.Ceil(float64(n)/3.3)))
	}
	return max(1, int64(math.Ceil(float64(n-cjk)/3.3))+int64(math.Ceil(float64(cjk)*1.0)))
}

// PtPyNowISO is datetime.now().isoformat() (local, naive).
func PtPyNowISO(t time.Time) string {
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + LeftPad6(us)
	}
	return s
}

func LeftPad6(n int) string {
	s := "000000" + Itoa(n)
	return s[len(s)-6:]
}

func Itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func SplitSpace(s string) []string { return strings.FieldsFunc(s, IsPySpace) }

// SplitLines is str.splitlines().
func SplitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// PtQPyLower is str.lower() (hook_text.go).
func PtQPyLower(s string) string { return HookLower(s) }

func Itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// PtThousands is format(n, ",").
func PtThousands(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
