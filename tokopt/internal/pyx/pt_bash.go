package pyx

import (
	"math"
	"strings"
	"time"
)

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
