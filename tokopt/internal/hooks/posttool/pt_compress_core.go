package posttool

// pt_compress_core.go: bash_compress slice 4b-1, the line-preservation
// helpers compress() runs before any handler: _find_preserved_lines
// (credential and error lines), _find_distinctive_lines (rare identifiers),
// with _TOKEN_PATTERNS (credential_patterns.PATTERNS_ONLY) and
// _FOREIGN_ERROR_PATTERNS.

import (
	"sync"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

// ptCredentialPatterns is credential_patterns.PATTERNS_ONLY (the built-ins,
// compiled once by the redaction engine); nil when the engine is unavailable.
func ptCredentialPatterns() []*regexp2.Regexp {
	e, err := redact.EngineGet()
	if err != nil {
		return nil
	}
	out := make([]*regexp2.Regexp, 0, len(e.Pats))
	for _, p := range e.Pats {
		out = append(out, p.Re)
	}
	return out
}

var (
	ptCoreOnce                   sync.Once
	ptForeignPats                []*regexp2.Regexp
	ptDistinctiveRe, ptBareNumRe *regexp2.Regexp
	ptCoreErr                    error
)

func ptCoreRegex() bool {
	ptCoreOnce.Do(func() {
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyx.ReCompile(p, fl)
			if err != nil && ptCoreErr == nil {
				ptCoreErr = err
			}
			return re
		}
		for _, p := range []struct {
			s  string
			fl int
		}{
			{`\bfout\s*[:：]`, pyx.ReI}, {`\bfel\s*[:：]`, pyx.ReI}, {`\bvirhe\s*[:：]`, pyx.ReI}, {`\bhiba\s*[:：]`, pyx.ReI},
			{`\bhata\s*[:：]`, pyx.ReI}, {`\berro\s*[:：]`, pyx.ReI}, {`\bblad\s*[:：]`, pyx.ReI}, {"lỗi\\s*[:：]", pyx.ReI},
			{"ข้อผิดพลาด", 0}, {"שגיאה", 0},
			{"خطأ", 0}, {"خطا", 0}, {`^\s*[X✗✖]\s+`, 0},
		} {
			ptForeignPats = append(ptForeignPats, c(p.s, p.fl))
		}
		ptDistinctiveRe = c(`[A-Za-z0-9][A-Za-z0-9._:/@\-]{5,}`, 0)
		ptBareNumRe = c(`^[0-9][0-9:.\-T/]*$`, 0)
	})
	return ptCoreErr == nil && ptThrashRegex() != nil && ptCredentialPatterns() != nil
}

// ptErrorAndForeignPatterns is _ERROR_STDERR_PATTERNS + _FOREIGN_ERROR_PATTERNS.
func ptErrorAndForeignPatterns() []*regexp2.Regexp {
	return append(append([]*regexp2.Regexp(nil), ptThrashRegex().stderrPats...), ptForeignPats...)
}

// ptFindPreservedLines is bash_compress._find_preserved_lines.
func ptFindPreservedLines(text string, isSearch bool) map[int]bool {
	creds := ptCredentialPatterns()
	errPats := ptThrashRegex().stderrPats
	out := map[int]bool{}
	for i, line := range pyx.SplitLines(text) {
		hit := false
		for _, p := range creds {
			if pyx.ReSearch(p, line) != nil {
				hit = true
				break
			}
		}
		if hit {
			out[i] = true
			continue
		}
		if isSearch && ptIsSearchMatchLine(line) {
			continue
		}
		for _, p := range errPats {
			if pyx.ReSearch(p, line) != nil {
				hit = true
				break
			}
		}
		if !hit {
			for _, p := range ptForeignPats {
				if pyx.ReSearch(p, line) != nil {
					hit = true
					break
				}
			}
		}
		if hit {
			out[i] = true
		}
	}
	return out
}

// ptFindDistinctiveLines is _find_distinctive_lines(text) with its defaults.
func ptFindDistinctiveLines(text string) map[int]bool {
	lines := pyx.SplitLines(text)
	n := len(lines)
	if n < 8 {
		return map[int]bool{}
	}
	toksets := make([]map[string]bool, n)
	df := map[string]int{}
	for i, ln := range lines {
		toks := map[string]bool{}
		for _, m := range pyx.ReFindAll(ptDistinctiveRe, ln) {
			t := m.String()
			if pyx.ReMatch(ptBareNumRe, t) != nil {
				continue
			}
			alpha := false
			for _, r := range t {
				if unicode.IsLetter(r) {
					alpha = true
					break
				}
			}
			if !alpha {
				continue
			}
			toks[t] = true
		}
		toksets[i] = toks
		for t := range toks {
			df[t]++
		}
	}
	out := map[int]bool{}
	for i, toks := range toksets {
		for t := range toks {
			if df[t] <= 2 {
				out[i] = true
				break
			}
		}
	}
	if float64(len(out)) > float64(n)*0.30 {
		return map[int]bool{}
	}
	return out
}

// ptMergeSets returns a | b.
func ptMergeSets(a, b map[int]bool) map[int]bool {
	out := map[int]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}
