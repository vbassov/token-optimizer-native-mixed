package codesum

// sm_unparse_lit.go: the literal side of ast.unparse (CPython 3.12): repr() of
// str / bytes / int / float / complex, the unparser's quote-picking string writer
// (_str_literal_helper) and str.isprintable with the Unicode 15.0.0 tables of
// CPython 3.12 (Go's own unicode package follows a newer Unicode edition).

import (
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// smuInfStr is ast._INFSTR: "1e" + repr(sys.float_info.max_10_exp + 1).
const smuInfStr = "1e309"

// smuMaxStrDigits is sys.get_int_max_str_digits(): str(int) raises ValueError
// past this many decimal digits.
const smuMaxStrDigits = 4300

// smuReprInt is repr(int); ok=false where CPython raises (too many digits).
func smuReprInt(i *big.Int) (string, bool) {
	if i == nil {
		return "0", true
	}
	if i.IsInt64() {
		return strconv.FormatInt(i.Int64(), 10), true
	}
	// 2**14300 > 10**4304: no need to format a number that is certainly too long
	if i.BitLen() > 14300 {
		return "", false
	}
	s := i.String()
	digits := len(s)
	if s[0] == '-' {
		digits--
	}
	if digits > smuMaxStrDigits {
		return "", false
	}
	return s, true
}

// smuReprFloat is repr(float) with ast's substitutions: inf -> 1e309,
// nan -> (1e309-1e309).
func smuReprFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return smuInfStr
	case math.IsInf(f, -1):
		return "-" + smuInfStr
	case math.IsNaN(f):
		return "(" + smuInfStr + "-" + smuInfStr + ")"
	}
	return pyx.Repr(f)
}

// smuReprImag is repr(complex(0.0, f)) with the same substitutions: the
// imaginary part in 'r' format without the ".0" float repr adds, then "j".
func smuReprImag(f float64) string {
	s := smuReprFloat(f)
	if !math.IsInf(f, 0) && !math.IsNaN(f) {
		s = strings.TrimSuffix(s, ".0")
	}
	return s + "j"
}

// smuReprBytes is repr(bytes).
func smuReprBytes(b []byte) string {
	q := byte('\'')
	hasSingle, hasDouble := false, false
	for _, c := range b {
		if c == '\'' {
			hasSingle = true
		} else if c == '"' {
			hasDouble = true
		}
	}
	if hasSingle && !hasDouble {
		q = '"'
	}
	var sb strings.Builder
	sb.Grow(len(b) + 3)
	sb.WriteByte('b')
	sb.WriteByte(q)
	for _, c := range b {
		switch {
		case c == q || c == '\\':
			sb.WriteByte('\\')
			sb.WriteByte(c)
		case c == '\t':
			sb.WriteString(`\t`)
		case c == '\n':
			sb.WriteString(`\n`)
		case c == '\r':
			sb.WriteString(`\r`)
		case c < 0x20 || c >= 0x7f:
			smuWriteHex(&sb, 'x', rune(c), 2)
		default:
			sb.WriteByte(c)
		}
	}
	sb.WriteByte(q)
	return sb.String()
}

const smuHexDigits = "0123456789abcdef"

func smuWriteHex(sb *strings.Builder, letter byte, r rune, width int) {
	sb.WriteByte('\\')
	sb.WriteByte(letter)
	for shift := (width - 1) * 4; shift >= 0; shift -= 4 {
		sb.WriteByte(smuHexDigits[(r>>uint(shift))&0xF])
	}
}

// smuDecodeRune decodes one code point of a Python str held as Go bytes: UTF-8,
// plus lone surrogates as 3-byte surrogatepass sequences (ED A0..BF 80..BF).
// r = -1 marks a byte that is neither (it is copied through as is).
func smuDecodeRune(s string, i int) (rune, int) {
	c := s[i]
	if c < utf8.RuneSelf {
		return rune(c), 1
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	if r != utf8.RuneError || size != 1 {
		return r, size
	}
	if c == 0xED && i+2 < len(s) && s[i+1] >= 0xA0 && s[i+1] <= 0xBF && s[i+2] >= 0x80 && s[i+2] <= 0xBF {
		return 0xD000 | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F), 3
	}
	return -1, 1
}

// smuReprStr is repr(str) (unicode_repr).
func smuReprStr(s string) string {
	hasSingle := strings.IndexByte(s, '\'') >= 0
	hasDouble := strings.IndexByte(s, '"') >= 0
	q := byte('\'')
	if hasSingle && !hasDouble {
		q = '"'
	}
	simple := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == q {
			simple = false
			break
		}
	}
	if simple {
		return string(q) + s + string(q)
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	sb.WriteByte(q)
	for i := 0; i < len(s); {
		r, size := smuDecodeRune(s, i)
		switch {
		case r < 0:
			sb.WriteByte(s[i])
		case r == rune(q) || r == '\\':
			sb.WriteByte('\\')
			sb.WriteByte(byte(r))
		case r == '\t':
			sb.WriteString(`\t`)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			smuWriteHex(&sb, 'x', r, 2)
		case r < 0x7f:
			sb.WriteByte(byte(r))
		case smuIsPrintable(r):
			sb.WriteString(s[i : i+size])
		case r <= 0xff:
			smuWriteHex(&sb, 'x', r, 2)
		case r <= 0xffff:
			smuWriteHex(&sb, 'u', r, 4)
		default:
			smuWriteHex(&sb, 'U', r, 8)
		}
		i += size
	}
	sb.WriteByte(q)
	return sb.String()
}

// smuEscapeLiteral is the escaping half of _Unparser._str_literal_helper:
// backslashes and non-printable characters become their unicode_escape form;
// \n and \t stay raw unless escWS.
func smuEscapeLiteral(s string, escWS bool) string {
	simple := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x7f || c == '\\' || (c < 0x20 && (escWS || (c != '\n' && c != '\t'))) {
			simple = false
			break
		}
	}
	if simple {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := smuDecodeRune(s, i)
		switch {
		case r < 0:
			sb.WriteByte(s[i])
		case !escWS && (r == '\n' || r == '\t'):
			sb.WriteByte(byte(r))
		case r == '\\':
			sb.WriteString(`\\`)
		case r >= 0x20 && r < 0x7f:
			sb.WriteByte(byte(r))
		case r >= 0x7f && smuIsPrintable(r):
			sb.WriteString(s[i : i+size])
		// unicode_escape of a non-printable character
		case r == '\t':
			sb.WriteString(`\t`)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r < 0x100:
			smuWriteHex(&sb, 'x', r, 2)
		case r < 0x10000:
			smuWriteHex(&sb, 'u', r, 4)
		default:
			smuWriteHex(&sb, 'U', r, 8)
		}
		i += size
	}
	return sb.String()
}

var (
	smuQuotesAll   = []string{"'", "\"", "\"\"\"", "'''"}
	smuQuotesMulti = []string{"\"\"\"", "'''"}
)

func smuIsMultiQuote(q string) bool { return len(q) == 3 }

// smuStrLiteral is _Unparser._str_literal_helper: the literal body to write and
// the quote types that can delimit it (the first one is used).
func smuStrLiteral(s string, quoteTypes []string, escWS bool) (string, []string) {
	esc := smuEscapeLiteral(s, escWS)
	possible := make([]string, 0, len(quoteTypes))
	multiOnly := strings.IndexByte(esc, '\n') >= 0
	for _, q := range quoteTypes {
		if multiOnly && !smuIsMultiQuote(q) {
			continue
		}
		if strings.Contains(esc, q) {
			continue
		}
		possible = append(possible, q)
	}
	if len(possible) == 0 {
		r := smuReprStr(s)
		quote := r[:1]
		for _, q := range quoteTypes {
			if strings.Contains(q, r[:1]) {
				quote = q
				break
			}
		}
		return r[1 : len(r)-1], []string{quote}
	}
	if esc != "" {
		last := esc[len(esc)-1]
		// stable sort: quotes whose first character differs from the last one first
		sorted := make([]string, 0, len(possible))
		for _, q := range possible {
			if q[0] != last {
				sorted = append(sorted, q)
			}
		}
		for _, q := range possible {
			if q[0] == last {
				sorted = append(sorted, q)
			}
		}
		possible = sorted
		if possible[0][0] == last {
			if len(possible[0]) != 3 {
				smuRaise("AssertionError in _str_literal_helper")
			}
			esc = esc[:len(esc)-1] + "\\" + esc[len(esc)-1:]
		}
	}
	return esc, possible
}

// ---- str.isprintable (CPython 3.12, Unicode 15.0.0) ----------------------------

// smuNonPrintableTable lists the code points c with not chr(c).isprintable() in
// CPython 3.12 as "gap.len" hex pairs (gap from the end of the previous range).
// Regenerate with: python3.12 -I sm_unparse_dump_many.py --nonprintable (the
// script is in git history: `git show a4a4ad61^:native/tests/sm_unparse_dump_many.py`).
const smuNonPrintableTable = `
0.20 5f.22 c.1 2ca.2 6.4 7.1 1.1 14.1 18d.1 26.2 32.2 3.1 37.8 1b.4 6.11 16.1
c0.1 30.2 3b.2 65.e 3b.2 31.2 f.1 1c.2 1.1 b.5 1f.9 4a.1 a1.1 8.2 2.2 16.1
7.1 1.3 4.2 9.2 2.2 4.8 1.4 2.1 5.2 19.2 3.1 6.4 2.2 16.1 7.1 2.1
2.1 2.2 1.1 5.4 2.2 3.3 1.7 4.1 1.7 11.a 3.1 9.1 3.1 16.1 7.1 2.1
5.2 a.1 3.1 3.2 1.f 4.2 c.7 7.1 3.1 8.2 2.2 16.1 7.1 2.1 5.2 9.2
2.2 3.7 3.4 2.1 5.2 12.a 2.1 6.3 3.1 4.3 2.1 1.1 2.3 2.3 3.3 c.4
5.3 3.1 4.2 1.6 1.e 15.5 d.1 3.1 17.1 10.2 9.1 3.1 4.7 2.1 3.2 1.2
4.2 a.7 16.1 3.1 17.1 a.1 5.2 9.1 3.1 4.7 2.6 2.1 4.2 a.1 3.c d.1
3.1 33.1 3.1 6.4 10.2 1a.1 3.1 12.3 18.1 9.1 1.2 7.3 1.4 6.1 1.1 8.6
a.2 3.c 3a.4 1d.25 2.1 1.1 5.1 18.1 1.1 17.2 5.1 1.1 7.1 a.2 4.20 48.1
24.4 27.1 24.1 f.1 d.25 c6.1 1.5 1.2 179.1 4.2 7.1 1.1 4.2 29.1 4.2 21.1
4.2 7.1 1.1 4.2 f.1 39.1 4.2 43.2 20.3 1a.6 56.2 6.2 280.1 1c.3 59.7 16.9
18.9 14.c d.1 3.1 2.c 5e.2 a.6 a.6 e.1 b.6 59.7 2b.5 46.a 1f.1 c.4 c.4
1.3 2a.2 5.b 2c.4 1a.6 b.3 3e.2 41.1 1d.2 b.6 a.6 e.2 1f.31 4d.3 2f.1 74.8
3c.3 f.3 3c.7 2b.2 b.8 2b.5 216.2 6.2 26.2 6.2 8.1 1.1 1.1 1.1 1f.2 35.1
f.1 e.2 6.1 13.2 3.1 9.11 18.8 2f.11 2.2 1b.1 d.3 21.f 21.f 8c.4 297.19 b.15
714.2 20.1 15d.5 2d.1 1.5 1.2 38.7 2.e 18.9 7.1 7.1 7.1 7.1 7.1 7.1 7.1
7.1 7e.22 1a.1 59.c d6.1a c.5 3f.1 56.2 67.5 2b.1 5e.1 54.c 2f.1 726d.3 37.9 15c.14
b8.8 cb.5 2.1 1.1 5.18 3b.3 a.6 38.8 46.8 c.6 74.b 1e.3 4e.1 b.4 21.1 37.9
e.2 a.2 67.18 1c.a 6.2 6.2 6.9 7.1 7.1 3c.4 7e.2 a.6 2ba4.c 17.4 31.2104 16e.2
6a.26 7.c 5.5 1a.1 5.1 1.1 2.1 2.1 7d.10 1bd.2 36.7 1.20 2a.6 33.1 13.1 4.4
5.1 87.4 be.3 6.2 6.2 6.2 3.3 7.1 7.d 2.2 c.1 1a.1 13.1 2.1 f.2 e.22
7b.5 3.4 2d.3 58.1 d.3 1.2f 2e.82 1d.3 31.f 1c.4 24.9 1e.5 2b.5 1e.1 25.4 e.2a
9e.2 a.6 24.4 24.4 28.8 34.b c.1 f.1 7.1 2.1 b.1 f.1 7.1 2.43 137.9 16.a
8.18 6.1 2a.1 9.45 6.2 1.1 2c.1 2.3 1.2 17.1 48.8 9.30 13.1 2.5 21.3 1b.5
1.40 38.4 14.2 32.1 2.5 8.1 3.1 1d.2 3.4 a.7 9.7 40.20 27.4 c.9 36.3 1d.2
1b.5 1a.7 4.c 7.50 49.37 33.d 33.7 2e.8 a.126 1f.1 2a.1 3.2 2.4b 2b.8 2a.16 1a.26
1c.14 17.9 4e.4 24.9 3e.1 5.d 19.7 a.6 35.1 12.8 27.9 60.1 14.b 12.1 2f.3e 7.1
1.1 4.1 f.1 b.6 3b.5 a.6 4.1 8.2 2.2 16.1 7.1 2.1 5.1 a.2 2.2 3.2
1.6 1.5 7.2 7.3 5.8b 5c.1 5.1e 48.8 a.a6 36.2 26.22 45.b a.6 d.13 3a.6 a.36
1b.2 f.4 17.b9 3c.64 53.c 8.2 1.2 8.1 2.1 1e.1 2.2 c.9 a.46 8.2 2e.2 b.1b
48.8 53.d 49.7 a.f6 9.1 2d.1 e.a 1d.3 20.2 16.1 e.49 7.1 2.1 2c.3 1.1 2.1
9.8 a.6 6.1 2.1 25.1 2.1 6.7 a.136 19.7 11.1 29.3 1c.56 1.f 32.d 39b.66 6f.1
5.b c4.a4c 63.d 430.10 16.faa 247.21b9 239.7 1f.1 a.4 51.1 a.6 1e.2 6.a 46.a a.1 7.1
15.5 13.2b0 5b.65 4b.4 39.7 11.40 5.b 2.e 17f8.8 4d6.2a 9.22e7 4.1 7.1 2.1 123.f 1.1d
3.2 1.e 4.8 18c.904 6b.5 d.3 9.7 a.2 4.1260 2e.2 17.9 74.3c f6.a 27.2 4a.8 70.15
46.7a 14.c 14.c 57.9 19.87 55.1 47.1 2.2 1.2 2.2 4.1 c.1 1.1 7.1 41.1 4.2
8.1 7.1 1c.1 4.1 5.1 1.3 7.1 154.2 124.2 2be.f 5.1 f.450 1f.6 6.d5 7.1 11.2
7.1 2.1 5.5 3e.21 1.70 2d.3 e.2 a.4 2.140 1f.11 3a.5 1.1d0 2a.2e6 7.1 4.1 2.1
f.1 c5.2 10.29 4c.4 a.4 2.311 44.4c 3d.c2 4.1 1b.1 2.1 1.2 1.1 a.1 4.1 1.1
1.6 1.4 1.1 1.1 1.1 3.1 2.1 1.2 1.1 1.1 1.1 1.1 1.1 2.1 1.2 4.1
7.1 4.1 4.1 1.1 a.1 11.5 3.1 5.1 11.34 2.10e 2c.4 64.c f.2 f.1 f.1 25.a
ae.38 1d.d 2c.4 9.7 2.e 6.9a 3d8.4 11.3 d.3 77.4 5f.6 c.4 1.f c.4 38.8 a.6
28.8 1e.2 2.4e 154.c e.2 d.3 9.7 2e.1 7.8 e.4 9.7 9.7 93.1 37.25 a.406 a6e0.20
103a.6 de.2 1682.e 1d31.c1f 21e.5e2 134b.5 1060.add50 f0.2fe10
`

var (
	smuNPOnce sync.Once
	smuNPLo   []rune // range starts, ascending
	smuNPHi   []rune // inclusive range ends
)

// smuParseRanges decodes a table in the smuNonPrintableTable format.
func smuParseRanges(table string) (lo, hi []rune) {
	end := rune(0)
	for _, tok := range strings.Fields(table) {
		g, l, _ := strings.Cut(tok, ".")
		gap, err1 := strconv.ParseUint(g, 16, 32)
		n, err2 := strconv.ParseUint(l, 16, 32)
		if err1 != nil || err2 != nil {
			panic("smuNonPrintableTable: bad token " + tok)
		}
		start := end + rune(gap)
		lo = append(lo, start)
		hi = append(hi, start+rune(n)-1)
		end = start + rune(n)
	}
	return lo, hi
}

// smuIsPrintable is str.isprintable() of one code point in CPython 3.12.
func smuIsPrintable(r rune) bool {
	if r >= 0x20 && r < 0x7f {
		return true
	}
	smuNPOnce.Do(func() { smuNPLo, smuNPHi = smuParseRanges(smuNonPrintableTable) })
	i := sort.Search(len(smuNPLo), func(i int) bool { return smuNPLo[i] > r }) - 1
	return i < 0 || r > smuNPHi[i]
}
