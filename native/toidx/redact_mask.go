package main

// redact_mask.go: redaction of text that holds letters or numbers assigned
// after Unicode 15.0 (pyreVersionRiskyRune).
//
// Go's tables call such a character \w (and \d for a new decimal digit), so a
// secret glued to one may lose the \b or (?<![\w-]) boundary its pattern needs
// and survive. CPython 3.12 does not know the character and treats it as a
// non-word character. Redaction must err toward removing more, so such text
// gets two passes:
//
//  1. the normal pass with Go's tables (a new letter is \w), exactly as for
//     any other text;
//  2. when the result still holds a new letter, a second pass over a masked
//     copy of that result, where each distinct new letter is swapped for a
//     distinct private-use code point (category Co: not \w, \d, \s, cased or a
//     letter) that occurs nowhere in the text nor in any custom label. A
//     boundary next to the letter now counts, as it does in CPython. The
//     swap is one rune for one rune, and the pass output is made only of runes
//     copied from its input plus placeholder labels (built-in ones are ASCII,
//     custom ones hold none of the chosen code points), so mapping every
//     chosen code point back restores exactly the text the pass kept.
//
// Every substitution only replaces matched text with a placeholder (plus the
// kept groups, which are copies of matched text), so pass 2 never brings back
// what pass 1 removed: the result is at least as redacted as pass 1, which is
// the engine's normal behaviour. Text without such a letter gets pass 1 only,
// so its output is byte-identical to what it was before this file existed.

import (
	"errors"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// Why redactCredentialsWhy refused (also the suffix of rdRefusalTag).
const (
	rdRefuseUTF8   = "invalid_utf8"    // the text is not valid UTF-8: fail closed
	rdRefuseCustom = "custom_patterns" // custom pattern state failed or is not loaded exactly
	rdRefuseEngine = "engine_error"    // a built-in pattern did not compile or a match failed
	rdRefuseMask   = "mask_exhausted"  // no free private-use code point left to mask with
)

var errRdMaskExhausted = errors.New("redact: no free private-use code point to mask with")

// rdMaskPools are the private-use ranges the mask draws from, in order.
var rdMaskPools = [][2]rune{{0xF0000, 0xFFFFD}, {0x100000, 0x10FFFD}, {0xE000, 0xF8FF}}

func rdInMaskPool(r rune) bool {
	for _, p := range rdMaskPools {
		if r >= p[0] && r <= p[1] {
			return true
		}
	}
	return false
}

// rdHasNewer reports whether s holds a letter or number newer than Unicode 15.0.
func rdHasNewer(s string) bool {
	for _, r := range s {
		if r >= 0x80 && pyreVersionRiskyRune(r) {
			return true
		}
	}
	return false
}

// rdMask returns s with each newer letter or number swapped for a private-use
// code point found neither in s nor in avoid, and the map back. The same
// letter always gets the same code point, two letters never share one.
func rdMask(s string, avoid []string) (string, map[rune]rune, error) {
	used := map[rune]bool{}
	note := func(t string) {
		for _, r := range t {
			if rdInMaskPool(r) {
				used[r] = true
			}
		}
	}
	note(s)
	for _, a := range avoid {
		note(a)
	}
	fwd := map[rune]rune{}
	back := map[rune]rune{}
	pool, next := 0, rdMaskPools[0][0]
	pick := func() (rune, bool) {
		for pool < len(rdMaskPools) {
			if next > rdMaskPools[pool][1] {
				pool++
				if pool < len(rdMaskPools) {
					next = rdMaskPools[pool][0]
				}
				continue
			}
			c := next
			next++
			if !used[c] {
				return c, true
			}
		}
		return 0, false
	}
	rs := []rune(s)
	for i, r := range rs {
		if r < 0x80 || !pyreVersionRiskyRune(r) {
			continue
		}
		m, ok := fwd[r]
		if !ok {
			if m, ok = pick(); !ok {
				return "", nil, errRdMaskExhausted
			}
			fwd[r], back[m] = m, r
		}
		rs[i] = m
	}
	return string(rs), back, nil
}

// rdMaskedPass is pass 2: pass run on the masked copy of s, mapped back. s
// without a newer letter is returned as is.
func rdMaskedPass(s string, avoid []string, pass func(string) (string, error)) (string, error) {
	if !rdHasNewer(s) {
		return s, nil
	}
	masked, back, err := rdMask(s, avoid)
	if err != nil {
		return "", err
	}
	out, err := pass(masked)
	if err != nil {
		return "", err
	}
	return strings.Map(func(r rune) rune {
		if o, ok := back[r]; ok {
			return o
		}
		return r
	}, out), nil
}

// rdLabelsOf lists the custom labels a pass may insert (the mask avoids them).
func rdLabelsOf(st *rdCustomState) []string {
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.patterns))
	for _, p := range st.patterns {
		out = append(out, p.label)
	}
	return out
}

// redactCredentialsWhy is redactCredentials with the reason of a refusal
// (one of the rdRefuse* names; "" when the text was redacted).
func redactCredentialsWhy(text string, command bool) (string, string) {
	if !utf8.ValidString(text) {
		return "", rdRefuseUTF8
	}
	e, err := rdEngineGet()
	if err != nil {
		return "", rdRefuseEngine
	}
	out, err := e.redact(text, command)
	if err == nil && rdHasNewer(text) {
		st, _ := rdCustomCached()
		out, err = rdMaskedPass(out, rdLabelsOf(st), func(s string) (string, error) {
			return e.redact(s, command)
		})
	}
	switch {
	case err == nil:
		return out, ""
	case errors.Is(err, errRdCustomUnsure):
		return "", rdRefuseCustom
	case errors.Is(err, errRdMaskExhausted):
		return "", rdRefuseMask
	}
	return "", rdRefuseEngine
}

// rdLastRefusal holds the reason of the latest refusal of redactCredentials in
// this process (diagnostics only: callers that log a hand-off read it).
var rdLastRefusal atomic.Value

// rdRefusalTag is the hand-off reason for a refused redaction: "redact:" plus
// why the latest refusal fired.
func rdRefusalTag() string {
	why, _ := rdLastRefusal.Load().(string)
	if why == "" {
		return "redact"
	}
	return "redact:" + why
}
