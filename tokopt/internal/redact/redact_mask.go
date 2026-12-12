package redact

// redact_mask.go: redaction of text that holds letters or numbers assigned
// after Unicode 15.0 (pyx.PyreVersionRiskyRune).
//
// Go's tables call such a character \w (and \d for a new decimal digit), so a
// secret glued to one may lose the \b or (?<![\w-]) boundary its pattern needs
// and survive. CPython 3.12 does not know the character and treats it as a
// non-word character. Either reading can redact text the other keeps, and a
// pass run on the other's output may no longer see a secret whose anchor (a
// keyword, a prefix) the first pass consumed. So such text is read both ways,
// each on the ORIGINAL text, and the result must remove everything either
// reading removes, or nothing is stored:
//
//	Py    = the pass over a masked copy of the text (each distinct new letter
//	        swapped for a distinct private-use code point: category Co, not
//	        \w, \d, \s, cased or a letter, found nowhere in the text nor in a
//	        custom label), mapped back: CPython's reading;
//	Go    = the pass over the text with Go's tables;
//	Chain = the Go-table pass over Py.
//
// The swap is one rune for one rune, and a pass output is made only of runes
// copied from its input plus labels (built-in ones are ASCII, custom ones hold
// none of the chosen code points), so mapping the code points back restores
// exactly the runes the pass kept. Passes here are tracked (redactT): each
// output rune carries its index in the pass input, or -1 for inserted text,
// so the indices of the original text each result kept are known exactly.
// Chain keeps only runes Py kept (it is a pass over Py). It is stored when it
// equals Go, or when every rune it keeps Go keeps too; failing that, the Py
// reading over Go's output (which keeps only runes Go kept) is stored when
// every rune it keeps Py keeps too; failing that, nothing (RdRefuseDisagree).
// Either way the stored text keeps no rune that either reading removed.
//
// Text without such a letter gets the single Go-table pass, so its output is
// byte-identical to what it was before this file existed.

import (
	"errors"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Why CredentialsWhy refused (also the suffix of RefusalTag).
const (
	RefuseUTF8       = "invalid_utf8"     // the text is not valid UTF-8: fail closed
	rdRefuseCustom   = "custom_patterns"  // custom pattern state failed or is not loaded exactly
	rdRefuseEngine   = "engine_error"     // a built-in pattern did not compile or a match failed
	rdRefuseMask     = "mask_exhausted"   // no free private-use code point left to mask with
	RdRefuseDisagree = "unicode_disagree" // the two readings of a newer letter redact text the other keeps
	RdRefuseTimeout  = "timeout"          // the call's time budget or a single match's timeout ran out
)

var (
	errRdMaskExhausted = errors.New("redact: no free private-use code point to mask with")
	errRdDisagree      = errors.New("redact: the readings of a newer letter disagree")
)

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

// HasNewer reports whether s holds a letter or number newer than Unicode 15.0.
func HasNewer(s string) bool {
	for _, r := range s {
		if r >= 0x80 && pyx.PyreVersionRiskyRune(r) {
			return true
		}
	}
	return false
}

// Mask returns s with each newer letter or number swapped for a private-use
// code point found neither in s nor in avoid, and the map back. The same
// letter always gets the same code point, two letters never share one.
func Mask(s string, avoid []string) (string, map[rune]rune, error) {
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
		if r < 0x80 || !pyx.PyreVersionRiskyRune(r) {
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

// rdTrackedPass is a redaction pass that also returns, for each rune of its
// result, the rune index in its input it was copied from (-1: inserted).
type rdTrackedPass func(s string) (string, []int32, error)

// MaskedPass is the Py reading: pass run on the masked copy of s, mapped
// back. The origin indexes s (the mask keeps every rune in its place).
func MaskedPass(s string, avoid []string, pass rdTrackedPass) (string, []int32, error) {
	masked, back, err := Mask(s, avoid)
	if err != nil {
		return "", nil, err
	}
	out, org, err := pass(masked)
	if err != nil {
		return "", nil, err
	}
	if len(back) == 0 {
		return out, org, nil
	}
	return strings.Map(func(r rune) rune {
		if o, ok := back[r]; ok {
			return o
		}
		return r
	}, out), org, nil
}

// rdCompose is the origin of a pass over a pass: outer indexes the inner
// result, inner indexes the original text.
func rdCompose(outer, inner []int32) []int32 {
	out := make([]int32, len(outer))
	for i, o := range outer {
		out[i] = -1
		if o >= 0 {
			out[i] = inner[o]
		}
	}
	return out
}

// rdKept marks the runes of an n-rune text that a result with origin org kept.
func rdKept(org []int32, n int) []bool {
	kept := make([]bool, n)
	for _, o := range org {
		if o >= 0 {
			kept[o] = true
		}
	}
	return kept
}

// rdCovered reports whether every rune org keeps is one allowed keeps.
func rdCovered(org []int32, allowed []bool) bool {
	for _, o := range org {
		if o >= 0 && !allowed[o] {
			return false
		}
	}
	return true
}

// rdBothReadings redacts text that holds a newer letter so that the result
// keeps no rune either reading removes (file comment), or refuses with
// errRdDisagree. pass must be tracked.
func rdBothReadings(text string, avoid []string, pass rdTrackedPass) (string, error) {
	n := utf8.RuneCountInString(text)
	goOut, goOrg, err := pass(text)
	if err != nil {
		return "", err
	}
	py, pyOrg, err := MaskedPass(text, avoid, pass)
	if err != nil {
		return "", err
	}
	chain, chOrg, err := pass(py)
	if err != nil {
		return "", err
	}
	if chain == goOut || rdCovered(rdCompose(chOrg, pyOrg), rdKept(goOrg, n)) {
		return chain, nil
	}
	rev, revOrg, err := MaskedPass(goOut, avoid, pass)
	if err != nil {
		return "", err
	}
	if rdCovered(rdCompose(revOrg, goOrg), rdKept(pyOrg, n)) {
		return rev, nil
	}
	return "", errRdDisagree
}

// rdLabelsOf lists the custom labels a pass may insert (the mask avoids them).
func rdLabelsOf(st *rdCustomState) []string {
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.Patterns))
	for _, p := range st.Patterns {
		out = append(out, p.Label)
	}
	return out
}

// CredentialsWhy is Credentials with the reason of a refusal
// (one of the rdRefuse* names; "" when the text was redacted).
func CredentialsWhy(text string, command bool) (string, string) {
	if !utf8.ValidString(text) {
		return "", RefuseUTF8
	}
	e, err := EngineGet()
	if err != nil {
		return "", rdRefuseEngine
	}
	st, stWhy := CustomCached()
	if stWhy == "" {
		if out, ok := rdMemoGet(text, command, st); ok {
			return out, ""
		}
	}
	out, why := credentialsWhy(e, text, command)
	if why == "" && stWhy == "" {
		// Stored only when the custom state the pass ran under is still the
		// one looked up (a reload in between would change the key).
		if st2, why2 := CustomCached(); why2 == "" && st2 == st {
			rdMemoPut(text, command, st, out)
		}
	}
	return out, why
}

func credentialsWhy(e *Engine, text string, command bool) (string, string) {
	var err error
	e = e.budgeted(len(text))
	var out string
	if !HasNewer(text) {
		out, err = e.Redact(text, command)
	} else {
		st, _ := CustomCached()
		out, err = rdBothReadings(text, rdLabelsOf(st), func(s string) (string, []int32, error) {
			return e.RedactT(s, command, true)
		})
	}
	if err == nil {
		return out, ""
	}
	return "", RefuseWhy(err)
}

// RefuseWhy names a redaction error (one of the rdRefuse* names).
func RefuseWhy(err error) string {
	switch {
	case errors.Is(err, errRdCustomUnsure):
		return rdRefuseCustom
	case errors.Is(err, errRdMaskExhausted):
		return rdRefuseMask
	case errors.Is(err, errRdDisagree):
		return RdRefuseDisagree
	case errors.Is(err, pyx.ErrPyreTimeout): // ErrTimeout wraps it
		return RdRefuseTimeout
	}
	return rdRefuseEngine
}

// rdLastRefusal holds the reason of the latest refusal of Credentials in
// this process (diagnostics only: callers that log a hand-off read it).
var rdLastRefusal atomic.Value

// RefusalTag is the hand-off reason for a refused redaction: "redact:" plus
// why the latest refusal fired.
func RefusalTag() string {
	why, _ := rdLastRefusal.Load().(string)
	if why == "" {
		return "redact"
	}
	return "redact:" + why
}
