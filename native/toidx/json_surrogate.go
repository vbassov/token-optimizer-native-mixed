package main

// json_surrogate.go: lone surrogate escapes in transcript JSON.
//
// Claude Code writes a lone "\uD800"-"\uDFFF" escape when it cuts tool output
// in the middle of an emoji. json.loads keeps it as one character of the str;
// a Go string cannot hold it. The transcript readers parse such a line with
// each lone surrogate replaced by its own stand-in, the private-use character
// U+F0000 plus the surrogate's offset (0-0x7FF): one character, distinct per
// surrogate, neither a letter, digit nor space for any regex, so lengths,
// counts, comparisons, set and dict keys come out as in Python. Where the text
// itself leaves a reader (stored, printed, hashed, encoded: Python carries the
// surrogate on there or raises), the reader asks leaked() and keeps its
// hand-off or reproduces the raise. A file that also holds a stand-in
// character of its own (raw, or as an escaped pair) is refused: the mapping
// would not be one to one.

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

const (
	surMaskLo = 0xF0000
	surMaskHi = 0xF07FF
)

// surHex4 reads 4 hex digits of b at i.
func surHex4[T ~string | ~[]byte](b T, i int) (rune, bool) {
	if i+4 > len(b) {
		return 0, false
	}
	var v rune
	for k := 0; k < 4; k++ {
		h := hexVal(rune(b[i+k]))
		if h < 0 {
			return 0, false
		}
		v = v<<4 | rune(h)
	}
	return v, true
}

// hasSurMaskBytes: b holds a stand-in character as raw UTF-8 (F3 B0 80..9F ..).
func hasSurMaskBytes(b []byte) bool {
	for {
		i := bytes.Index(b, []byte{0xF3, 0xB0})
		if i < 0 || i+2 >= len(b) {
			return false
		}
		if c := b[i+2]; c >= 0x80 && c <= 0x9F {
			return true
		}
		b = b[i+2:]
	}
}

// hasSurMask: s holds a stand-in character.
func hasSurMask(s string) bool {
	for {
		i := strings.Index(s, "\xF3\xB0")
		if i < 0 || i+2 >= len(s) {
			return false
		}
		if c := s[i+2]; c >= 0x80 && c <= 0x9F {
			return true
		}
		s = s[i+2:]
	}
}

// hasSurMaskValue: a str of a decoded JSON value (keys included) holds a stand-in.
func hasSurMaskValue(v any) bool {
	switch x := v.(type) {
	case string:
		return hasSurMask(x)
	case pyObj:
		for _, kv := range x {
			if hasSurMask(kv.k) || hasSurMaskValue(kv.v) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if hasSurMaskValue(e) {
				return true
			}
		}
	}
	return false
}

// hasEscapedSurMask: b holds a stand-in written as an escaped surrogate pair
// (\uDB80 or \uDB81 followed by a low escape). An escaped backslash before
// the "u" can make this a false positive, which only refuses a file.
func hasEscapedSurMask(b []byte) bool {
	for {
		i := bytes.Index(b, []byte(`\u`))
		if i < 0 {
			return false
		}
		if escapedSurMaskAt(b, i) {
			return true
		}
		b = b[i+2:]
	}
}

func hasEscapedSurMaskStr(s string) bool {
	for {
		i := strings.Index(s, `\u`)
		if i < 0 {
			return false
		}
		if escapedSurMaskAt(s, i) {
			return true
		}
		s = s[i+2:]
	}
}

func escapedSurMaskAt[T ~string | ~[]byte](b T, i int) bool {
	hi, ok := surHex4(b, i+2)
	if !ok || (hi != 0xDB80 && hi != 0xDB81) || i+12 > len(b) || b[i+6] != '\\' || b[i+7] != 'u' {
		return false
	}
	lo, ok := surHex4(b, i+8)
	return ok && lo >= 0xDC00 && lo <= 0xDFFF
}

// maskLoneSurrogates returns a copy of the JSON text b with each lone
// surrogate escape replaced by the UTF-8 bytes of its stand-in. A high
// escape followed by a low one is a pair (json.loads joins them) and stays.
// ok=false when b already holds a stand-in.
func maskLoneSurrogates(b []byte) ([]byte, bool) {
	if hasSurMaskBytes(b) || hasEscapedSurMask(b) {
		return nil, false
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c != '\\' || i+1 >= len(b) {
			out = append(out, c)
			i++
			continue
		}
		if b[i+1] != 'u' {
			out = append(out, c, b[i+1])
			i += 2
			continue
		}
		u, ok := surHex4(b, i+2)
		if !ok {
			out = append(out, c, b[i+1])
			i += 2
			continue
		}
		if u >= 0xD800 && u <= 0xDBFF && i+12 <= len(b) && b[i+6] == '\\' && b[i+7] == 'u' {
			if lo, ok := surHex4(b, i+8); ok && lo >= 0xDC00 && lo <= 0xDFFF {
				out = append(out, b[i:i+12]...)
				i += 12
				continue
			}
		}
		if u >= 0xD800 && u <= 0xDFFF {
			out = utf8.AppendRune(out, surMaskLo+u-0xD800)
		} else {
			out = append(out, b[i:i+6]...)
		}
		i += 6
	}
	return out, true
}

// unmaskJSON writes each stand-in of a JSON text back as the lone surrogate
// escape it came from (json.loads then reads the surrogate again).
func unmaskJSON(b []byte) []byte {
	if !hasSurMaskBytes(b) {
		return b
	}
	out := make([]byte, 0, len(b)+16)
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r >= surMaskLo && r <= surMaskHi {
			u := 0xD800 + r - surMaskLo
			out = append(out, '\\', 'u', hexDigits[u>>12&0xF], hexDigits[u>>8&0xF], hexDigits[u>>4&0xF], hexDigits[u&0xF])
		} else {
			out = append(out, b[i:i+size]...)
		}
		i += size
	}
	return out
}

// surMaskReplace is s with each stand-in replaced by repl: what
// s.encode("utf-8", "replace") ("?") gives for a lone surrogate.
func surMaskReplace(s, repl string) string {
	if !hasSurMask(s) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if r >= surMaskLo && r <= surMaskHi {
			b.WriteString(repl)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// surMasker masks the lines of one file. masked: a line was masked, so every
// stand-in its values hold came from a lone surrogate.
type surMasker struct{ masked, raw bool }

func (m *surMasker) noteRaw(b []byte) {
	if !m.raw && (hasSurMaskBytes(b) || hasEscapedSurMask(b)) {
		m.raw = true
	}
}

// line returns the JSON line to parse: b, or b with its lone surrogate
// escapes masked. ok=false: stand-ins would be ambiguous in this file.
func (m *surMasker) line(b []byte) ([]byte, bool) {
	m.noteRaw(b)
	if hasLoneSurrogateEscape(b) {
		mb, ok := maskLoneSurrogates(b)
		if !ok {
			return nil, false
		}
		b, m.masked = mb, true
	}
	return b, !(m.raw && m.masked)
}

// loads is pyJSONLoads(s) reading lone surrogates as stand-ins. It is
// errPyJSONUnsure where pyJSONLoads still is, or where stand-ins would be
// ambiguous in this file.
func (m *surMasker) loads(s string) (any, error) {
	if !m.raw && (hasSurMask(s) || hasEscapedSurMaskStr(s)) {
		m.raw = true
	}
	v, err := pyJSONLoads(s)
	if err == errPyJSONUnsure && strings.Contains(s, `\u`) {
		if b := []byte(s); hasLoneSurrogateEscape(b) {
			mb, ok := maskLoneSurrogates(b)
			if !ok {
				return nil, errPyJSONUnsure
			}
			m.masked = true
			v, err = pyJSONLoads(string(mb))
		}
	}
	if m.raw && m.masked {
		return nil, errPyJSONUnsure
	}
	return v, err
}

// leaked: s holds a stand-in of this file's lone surrogates (nil-safe).
func (m *surMasker) leaked(s string) bool { return m != nil && m.masked && hasSurMask(s) }

// leakedValue is leaked for any str of a decoded value.
func (m *surMasker) leakedValue(v any) bool { return m != nil && m.masked && hasSurMaskValue(v) }

// leakedBytes is leaked for encoded output.
func (m *surMasker) leakedBytes(b []byte) bool { return m != nil && m.masked && hasSurMaskBytes(b) }
