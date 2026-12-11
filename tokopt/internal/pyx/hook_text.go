package pyx

// hook_text.go: the text rules the hooks share now that Python is gone.
//
// The port used to skip any text whose result CPython 3.12 might compute
// differently: characters newer than its Unicode 15.0 tables, U+0130 and the
// capital sigma under str.lower(), the full case foldings of str.casefold().
// With no Python left to match, Go's Unicode tables are the reference, and
// the two case rules are reproduced exactly (Lower, cases.Fold). What is
// left is text that is not valid UTF-8 (a lone surrogate the JSON decoder kept
// as WTF-8, a cut multi-byte sequence): regex offsets over it would not line up
// with the bytes, so the callers that slice by match position still skip it.

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// HookTextUnsure reports text a hook does not run its regexes over: text
// that is not valid UTF-8.
func HookTextUnsure(s string) bool { return !utf8.ValidString(s) }

// hookMapValid applies f to each valid UTF-8 run of s and keeps every byte
// that is not valid UTF-8 as it is. A lone surrogate has no case in Python
// either, and it is neither cased nor case-ignorable, so a case rule that
// looks at the neighbours (final sigma) sees a run boundary there exactly as
// Python sees the surrogate.
func hookMapValid(s string, f func(string) string) string {
	if utf8.ValidString(s) {
		return f(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		i := 0
		for i < len(s) {
			r, n := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && n == 1 {
				break
			}
			i += n
		}
		if i > 0 {
			b.WriteString(f(s[:i]))
		}
		s = s[i:]
		for len(s) > 0 {
			if r, n := utf8.DecodeRuneInString(s); r != utf8.RuneError || n != 1 {
				break
			}
			b.WriteByte(s[0])
			s = s[1:]
		}
	}
	return b.String()
}

// HookLower is str.lower() for any Go string (hookMapValid over Lower).
func HookLower(s string) string { return hookMapValid(s, Lower) }

// HookUpper is str.upper() for any Go string: the full mapping ("ß" gives
// "SS", "ﬆ" gives "ST"), invalid bytes kept.
func HookUpper(s string) string {
	if PtQASCII(s) {
		return strings.ToUpper(s)
	}
	return hookMapValid(s, cases.Upper(language.Und).String)
}

// HookCasefold is str.casefold() for any Go string: full case folding ("ß"
// gives "ss", U+0130 gives "i̇"), invalid bytes kept.
func HookCasefold(s string) string {
	if PtQASCII(s) {
		return strings.ToLower(s)
	}
	return hookMapValid(s, cases.Fold().String)
}
