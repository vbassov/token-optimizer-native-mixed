package checkpoint

// ups_text.go: the Python text primitives the continuity hint needs
// (continuity.py _topic_tokens / _topic_token_kept, _safe_recovered_scalar,
// _recover_item_tokens). repr of a str is pyx.UpsRepr. Case rules and Unicode
// classes follow Go's tables (pyx/hook_text.go).

import (
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// UpsLower is str.lower() (hook_text.go).
func UpsLower(s string) string { return pyx.HookLower(s) }

// upsCasefold is str.casefold() (hook_text.go).
func upsCasefold(s string) string { return pyx.HookCasefold(s) }

var (
	upsTopicWideMin     = rune(0x3000)
	upsTopicLatinRanges = [][2]rune{{0x0000, 0x036F}, {0x1D00, 0x1DFF}, {0x1E00, 0x1EFF}, {0x2000, 0x214F},
		{0x2C60, 0x2C7F}, {0xA720, 0xA7FF}, {0xAB30, 0xAB6F}}
	upsTopicMarkRanges = [][2]rune{{0x0300, 0x036F}, {0x0483, 0x0489}, {0x0591, 0x05C7}, {0x0610, 0x061A},
		{0x064B, 0x065F}, {0x0670, 0x0670}, {0x06D6, 0x06ED}, {0x1AB0, 0x1AFF}, {0x1DC0, 0x1DFF},
		{0x200B, 0x200F}, {0x20D0, 0x20FF}, {0xFE00, 0xFE0F}, {0xFE20, 0xFE2F}}
)

func upsInRanges(r rune, ranges [][2]rune) bool {
	for _, rg := range ranges {
		if rg[0] <= r && r <= rg[1] {
			return true
		}
	}
	return false
}

// upsTopicTokenKept is _topic_token_kept(w).
func upsTopicTokenKept(w string) bool {
	maxRune := rune(0)
	n := 0
	for _, r := range w {
		if r > maxRune {
			maxRune = r
		}
		n++
	}
	if maxRune < 0x300 { // max(w, default="") < "̀"
		return n > 3
	}
	var cps []rune
	for _, r := range w {
		if !upsInRanges(r, upsTopicMarkRanges) {
			cps = append(cps, r)
		}
	}
	for _, cp := range cps {
		if cp >= upsTopicWideMin {
			return len(cps) >= 2
		}
	}
	for _, cp := range cps {
		if !upsInRanges(cp, upsTopicLatinRanges) {
			return len(cps) >= 3
		}
	}
	return len(cps) > 3
}

// upsTopicBranch1 is the first branch's class: [a-zA-Z0-9_.:À-ÖØ-öø-ÿĀ-ɏ/-].
func upsTopicBranch1(r rune) bool {
	switch {
	case r < 0x80:
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '_' || r == '.' || r == ':' || r == '/' || r == '-'
	case r >= 0xC0 && r <= 0xD6, r >= 0xD8 && r <= 0xF6, r >= 0xF8 && r <= 0xFF, r >= 0x100 && r <= 0x24F:
		return true
	}
	return false
}

// upsTopicFindAll is _TOPIC_TOKEN_RE.findall(s) with s already lowercased:
// [a-zA-Z0-9_.:À-ÖØ-öø-ÿĀ-ɏ/-]+ | [^\x00-\x7F]+ .
func upsTopicFindAll(s string) []string {
	rs := []rune(s)
	var out []string
	for i := 0; i < len(rs); {
		switch {
		case upsTopicBranch1(rs[i]):
			j := i
			for j < len(rs) && upsTopicBranch1(rs[j]) {
				j++
			}
			out = append(out, string(rs[i:j]))
			i = j
		case rs[i] >= 0x80:
			j := i
			for j < len(rs) && rs[j] >= 0x80 {
				j++
			}
			out = append(out, string(rs[i:j]))
			i = j
		default:
			i++
		}
	}
	return out
}

// UpsTopicTokens is _topic_tokens(text, stopwords).
func UpsTopicTokens(text string, stop map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, w := range upsTopicFindAll(UpsLower(text)) {
		if upsTopicTokenKept(w) && !stop[w] {
			out[w] = true
		}
	}
	return out
}

func UpsSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

var UpsResumeTopicStopwords = UpsSet("session", "sessions", "work", "working", "worked", "continue", "resume",
	"last", "time", "previous", "prior", "earlier", "thing", "things", "stuff",
	"check", "discussed", "talked", "about", "where", "left", "back", "again",
	"what", "that", "this", "with", "from", "into", "please", "yesterday",
	"sesión", "sesion", "conversación", "conversacion", "trabajo", "última", "ultima", "anterior", "pasada",
	"previa", "ayer", "anoche", "favor", "sobre", "ahora", "quiero", "vamos",
	"sessão", "conversa", "trabalho", "ontem")

var (
	upsRecoveredOnce sync.Once
	upsRecoveredRe1  *regexp2.Regexp
	upsRecoveredRe2  *regexp2.Regexp
)

// upsRecoveredRegexps compiles the two defanging regexes of
// _safe_recovered_scalar (lazily: a translation failure hands off instead of
// breaking the whole binary at start-up).
func upsRecoveredRegexps() (*regexp2.Regexp, *regexp2.Regexp) {
	upsRecoveredOnce.Do(func() {
		upsRecoveredRe1, _ = pyx.ReCompile(`\[(\s*/?\s*RECOVERED\b)`, pyx.ReI)
		upsRecoveredRe2, _ = pyx.ReCompile(`^(\s*)(system|assistant|user|human|developer|tool|instructions?)(\s*:)`, pyx.ReI)
	})
	if upsRecoveredRe1 == nil || upsRecoveredRe2 == nil {
		pyx.Fail("_safe_recovered_scalar regex this port cannot translate")
	}
	return upsRecoveredRe1, upsRecoveredRe2
}

// UpsSafeRecovered is _safe_recovered_scalar(value, limit); limit redact.RdNoCut is
// limit=None (no cut). Redacted BEFORE the cut and the whitespace collapse; no
// redactor, no text (fail closed, one trace line). That covers text the
// redactor is unsure of (redact.ForCut refuses it), so no guard is needed
// here.
func UpsSafeRecovered(value any, limit int) string {
	raw := pyx.UpsScalarText(value)
	red, ok := redact.ForCut(raw, limit, redact.CutMargin, nil)
	if !ok {
		return ""
	}
	text := strings.Join(pyx.SplitSpace(red), " ")
	var b strings.Builder
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	text = b.String()
	re1, re2 := upsRecoveredRegexps()
	text = pyx.ReSub(re1, text, func(m *regexp2.Match) string {
		g, _ := pyx.ModelGroup(m, 1)
		return "(" + g
	}, 0)
	text = pyx.ReSub(re2, text, func(m *regexp2.Match) string {
		g1, _ := pyx.ModelGroup(m, 1)
		g2, _ := pyx.ModelGroup(m, 2)
		g3, _ := pyx.ModelGroup(m, 3)
		return g1 + "[" + g2 + "]" + g3
	}, 0)
	if limit == redact.RdNoCut {
		return text
	}
	return pyx.RuneHead(text, max(0, limit))
}
