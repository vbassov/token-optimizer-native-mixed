package main

// redact_privacy.go: path_privacy.py (upstream 302555b5, aa752244, 2fedbedd).
// File paths and other texts on their way OUT of a lookup key: stored for
// display, shown or injected. Key columns (file_reads, cached_content,
// hint_serves, ...) keep the raw path, or a re-read would stop matching.
// Every redaction here is redactCredentials'. rdRedactForCut and rdCutText
// redact a text before a caller cuts it: a secret cut at the edge matches no
// pattern, so cutting first could show part of it.

import (
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const rdPathWithheld = "[path withheld]" // path_privacy.WITHHELD

const (
	rdCutMargin = 6000        // redact_for_cut's default margin
	rdNoCut     = math.MinInt // limit=None: no cut, the whole text redacted
)

// rdRedacted is path_privacy.redacted(text): the redacted copy, ok=false when
// the redactor refuses (Python: None).
func rdRedacted(text string) (string, bool) {
	return redactCredentials(text, false)
}

// rdSafePath is path_privacy.safe_path(text): the redacted copy for display,
// never the raw text.
func rdSafePath(text string) string {
	if safe, ok := rdRedacted(text); ok {
		return safe
	}
	return rdPathWithheld
}

// rdTraced holds the failures already reported: path_privacy._trace writes one
// stderr line per failing place, saying what failed, never the text.
var rdTraced sync.Map

func rdTrace(why string) {
	if _, dup := rdTraced.LoadOrStore(why, true); !dup {
		_, _ = io.WriteString(rdWarnOut, "[Token Optimizer] text withheld: "+why+"\n")
	}
}

// rdRedactForCut is path_privacy.redact_for_cut(text, limit, margin, redact):
// the redacted text for a caller that keeps its first limit characters
// (rdNoCut: no cut, the whole text redacted). redact nil is redactCredentials.
// ok=false is Python's None, after one trace line.
func rdRedactForCut(text string, limit, margin int, redact func(string) (string, bool)) (string, bool) {
	out, why := rdRedactForCutWhy(text, limit, margin, redact)
	if why != "" {
		rdTrace(why)
		return "", false
	}
	return out, true
}

// rdRedactForCutStrict is redact_for_cut(..., strict=True): Python raises to
// the caller instead of tracing, so ok=false is the caller's to handle.
func rdRedactForCutStrict(text string, limit, margin int, redact func(string) (string, bool)) (string, bool) {
	out, why := rdRedactForCutWhy(text, limit, margin, redact)
	return out, why == ""
}

// rdRedactForCutWhy is the body of redact_for_cut; why != "" is a failure.
//
// Redaction shrinks text, so a secret cut at the edge of a bounded input could
// move into the kept part. The input therefore ends where no secret value can
// cross: at a line end. A PEM block may cross one, but a cut block is redacted
// to the end; custom patterns may too, so they see the whole text. With no line
// end in reach, only redacted text that does not depend on what follows is
// kept: the part that is the same with either quote closed at the edge, back
// to the last space. The input is bounded because two patterns are quadratic
// in the length of one line. Indices are code points, as in Python.
func rdRedactForCutWhy(text string, limit, margin int, redact func(string) (string, bool)) (string, string) {
	native := redact == nil
	run := func(s string) (string, string) {
		if native {
			out, why := redactCredentialsWhy(s, false)
			if why != "" {
				rdLastRefusal.Store(why)
				return "", "the redactor refused (" + why + ")"
			}
			return out, ""
		}
		out, ok := redact(s)
		if !ok {
			return "", "the redactor refused"
		}
		return out, ""
	}
	if limit == rdNoCut {
		return run(text)
	}
	edge := max(0, limit) + margin
	if utf8.RuneCountInString(text) <= edge {
		return run(text)
	}
	if !utf8.ValidString(text) {
		return "", "text that is not UTF-8"
	}
	rs := []rune(text)
	st, why := rdCustomCached()
	if why != "" {
		return "", "custom redaction patterns unavailable"
	}
	if len(st.patterns) > 0 {
		e, err := rdEngineGet()
		if err != nil {
			return "", "the redactor refused (" + rdRefuseEngine + ")"
		}
		e = e.budgeted(len(text))
		var out []rune
		if !rdHasNewer(text) {
			out, err = e.redactCustom(rs, st.patterns)
		} else {
			// As in redactCredentialsWhy: newer letters read both ways, the
			// result keeps nothing either reading removes (redact_mask.go).
			var s string
			s, err = rdBothReadings(text, rdLabelsOf(st), func(m string) (string, []int32, error) {
				mr := []rune(m)
				o, org, err := e.redactCustomT(mr, rdIota(len(mr)), st.patterns)
				return string(o), org, err
			})
			out = []rune(s)
		}
		if errors.Is(err, errRdMaskExhausted) || errors.Is(err, errRdDisagree) || errors.Is(err, pyx.ErrPyreTimeout) {
			return "", "the redactor refused (" + rdRefuseWhy(err) + ")"
		}
		if err != nil {
			return "", "a custom redaction pattern failed"
		}
		rs = out
	}
	n := len(rs)
	for i := edge; i < min(edge+margin, n); i++ { // text.find("\n", edge, edge + margin)
		if rs[i] == '\n' {
			return run(string(rs[:i]))
		}
	}
	if n <= edge+margin {
		return run(string(rs))
	}
	window := string(rs[:edge+margin])
	safe, why := run(window)
	if why != "" {
		return "", why
	}
	sr := []rune(safe)
	for _, closing := range []string{`"`, `'`} {
		other, why := run(window + closing)
		if why != "" {
			return "", why
		}
		sr = sr[:rdCommonPrefix(sr, []rune(other))]
	}
	keep := 0 // max(safe.rfind(space) for space in " \t\n") + 1
	for i := len(sr) - 1; i >= 0; i-- {
		if sr[i] == ' ' || sr[i] == '\t' || sr[i] == '\n' {
			keep = i + 1
			break
		}
	}
	return string(sr[:keep]), ""
}

// rdCommonPrefix is path_privacy._common(a, b): the length of the common prefix.
func rdCommonPrefix(a, b []rune) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// rdCutText is path_privacy.cut_text(text, keep, mark): text when it fits,
// else its first keep characters, redacted before the cut, plus mark; "" when
// the redactor refuses.
func rdCutText(text string, keep int, mark string) string {
	if pyx.RuneLen(text) <= keep {
		return text
	}
	safe, ok := rdRedactForCut(text, keep, rdCutMargin, nil)
	if !ok {
		return ""
	}
	return pyx.RuneHead(safe, keep) + mark
}

// rdShownPlace is path_privacy.shown_place(path): a file name for "... in
// <name>"; plain words when the name is hidden (emit_safety_gate needs a
// place it can parse).
func rdShownPlace(path string) string {
	name := path
	if i := strings.LastIndexAny(path, `\/`); i >= 0 {
		name = path[i+1:]
	}
	if rdSafePath(name) == name {
		return name
	}
	return "this file"
}

// rdReadHint is path_privacy.read_hint(path, offset): how to read the rest of
// a file. A hidden path is never offered as a Read argument; a visible one is
// a real JSON string literal (json.dumps(ensure_ascii=False)), so quotes,
// backslashes and line breaks in a name stay one argument.
func rdReadHint(path string, offset int) string {
	shown := rdSafePath(path)
	off := strconv.Itoa(offset)
	if shown != path {
		return "For more lines: call Read on this file with offset=" + off + ", limit=200\n" +
			"To load the entire file as-is, call Read on this file again."
	}
	quoted := pyx.JsonDumps(shown, false, false)
	return "For more lines: Read(file_path=" + quoted + ", offset=" + off + ", limit=200)\n" +
		"To load the entire file as-is, call Read(file_path=" + quoted + ") again."
}

// rdShownList is path_privacy.shown_list(paths).
func rdShownList(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = rdSafePath(p)
	}
	return out
}
