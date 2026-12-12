package quality

// The prefilters of _tool_result_looks_failed must answer exactly as the
// regex searches they stand in front of.

import (
	"bufio"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptQLooksFailedRef is ptQToolResultLooksFailed without the prefilters.
func ptQLooksFailedRef(block pyx.Dict, text string) bool {
	if v, _ := pyx.DictGet(block, "is_error"); v == true {
		return true
	}
	t := pyx.StripSpace(text)
	if t == "" {
		return false
	}
	if pyx.ReSearch(ptQToolSuccessCountRe(), t) != nil && pyx.ReSearch(ptQToolNonzeroFailRe(), t) == nil {
		return false
	}
	return pyx.ReSearch(ptQToolFailureRe(), pyx.RuneHead(t, 2000)) != nil
}

// For every literal character c and every rune r: the engine matches r
// against c under re.I exactly when ptQFailureFold(r) == c.
func TestPtQFailureFoldMatchesEngine(t *testing.T) {
	alphabet := map[byte]bool{}
	for c := byte('a'); c <= 'z'; c++ {
		alphabet[c] = true
	}
	for _, lit := range ptQFailureLiterals {
		for i := 0; i < len(lit); i++ {
			alphabet[lit[i]] = true
		}
	}
	if alphabet[0] {
		t.Fatal("a literal holds NUL, the fold of every other rune")
	}
	all := ptQAllRunes()
	for c := range alphabet {
		if c >= 0x80 {
			t.Fatalf("non-ASCII literal byte %#x", c)
		}
		got := ptQEngineAccepts(t, c, all)
		var want []rune
		for r := rune(0); r < 0x110000; r++ {
			if ptQFailureFold(r) == c {
				want = append(want, r)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%q: engine matches %U, fold maps %U", c, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%q: engine matches %U, fold maps %U", c, got, want)
			}
		}
	}
	// ptQSuccessCountFound's candidate starts: "0 " and n/N o/O " " only.
	if got := ptQEngineAccepts(t, '0', all); len(got) != 1 || got[0] != '0' {
		t.Fatalf("'0': engine matches %U", got)
	}
}

// Every spelling the engine matches of one sample per alternative (each
// character replaced in turn by each rune the engine accepts for it) passes
// the prefilter.
func TestPtQFailurePrefilterEverySpelling(t *testing.T) {
	samples := []string{"traceback", "exception", "failed", "failure", "fatal:", "error:", "permission denied",
		"no such file or directory", "command not found", "exit code 2", "exit status 3", "exited with code 4",
		"returned non-zero", "returncode 5", "timed out", "syntaxerror", "typeerror", "valueerror",
		"assertionerror", "npm err!", "tests failed", "test failed"}
	all := ptQAllRunes()
	accepts := map[rune][]rune{}
	for c := byte('a'); c <= 'z'; c++ {
		accepts[rune(c)] = ptQEngineAccepts(t, c, all)
	}
	for _, s := range samples {
		rs := []rune(s)
		for i, c := range rs {
			for _, alt := range accepts[c] {
				v := append([]rune(nil), rs...)
				v[i] = alt
				subject := "> " + string(v) + " <"
				if pyx.ReSearch(ptQToolFailureRe(), subject) == nil {
					t.Fatalf("sample %q does not match the failure regex", subject)
				}
				if !ptQFailureLiteralFound(subject) {
					t.Fatalf("prefilter rejects %q", subject)
				}
			}
		}
	}
}

// ptQAllRunes is every code point, rune i at index i.
func ptQAllRunes() []rune {
	all := make([]rune, 0x110000)
	for i := range all {
		all[i] = rune(i)
	}
	return all
}

// ptQEngineAccepts is every rune the engine matches against the pattern
// character c under re.I, in order.
func ptQEngineAccepts(t *testing.T, c byte, all []rune) []rune {
	t.Helper()
	re := pyx.MustPy(regexpQuote(c), pyx.ReI)
	var got []rune
	m, err := re.FindRunesMatch(all)
	for ; m != nil && err == nil; m, err = re.FindNextMatch(m) {
		got = append(got, all[m.RuneIndex])
	}
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func regexpQuote(c byte) string {
	if strings.IndexByte(`\.+*?()|[]{}^$`, c) >= 0 {
		return `\` + string(c)
	}
	return string(c)
}

// Pieces of tool output near the failure and success patterns, with the
// non-ASCII runes that case-fold to ASCII letters.
var ptQFuzzPieces = []string{
	"Traceback", "EXCEPTION", "failed", "FaIlUrE", "fatal:", "Error:", "error :", "Permission denied",
	"no such file or directory", "Command not found", "exit code 2", "Exit Status 3", "exit code 1",
	"exited with code 7", "returned non-zero", "returned nonzero", "returncode 9", "timed out", "timedout",
	"SyntaxError", "TypeError", "ValueError", "AssertionError", "npm ERR!", "npm err", "tests failed",
	"test failed", "0 failed", "0 failures", "0 errors", "no failures", "No Errors", "2 failed", "10 errors",
	"3  failures", "x0 failed", "_no errors", "fail", "faile", "erro", "exceptio", "tracebac",
	"İ", "ı", "ſ", "K", "eſ", "TaK", "Key", "ınvalid",
	"exceptıon", "permıssıon denıed", "ſyntaxerror", "tracebaK", "no ſuch file or directory",
	" ", "  ", "\n", "\t", ":", "!", "-", "_", "é", "ü", "日本", "\xff", "\xc3", "0", "2", "9", "x", "ok", "done",
	"PASS", "passed",
}

func ptQFuzzText(rng *rand.Rand) string {
	var b strings.Builder
	for n := rng.Intn(12); n >= 0; n-- {
		b.WriteString(ptQFuzzPieces[rng.Intn(len(ptQFuzzPieces))])
		if rng.Intn(3) == 0 {
			b.WriteString(" ")
		}
	}
	return b.String()
}

func TestPtQPrefiltersMatchRegex(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var failed, successHits, prefilterOnly int
	for i := 0; i < 5000; i++ {
		s := ptQFuzzText(rng)
		if i%7 == 0 {
			s = strings.Repeat("o", 1980+rng.Intn(20)) + " " + s // across the 2000-rune head
		}
		want := pyx.ReSearch(ptQToolSuccessCountRe(), s) != nil
		if got := ptQSuccessCountFound(s); got != want {
			t.Fatalf("success count %q: got %v, want %v", s, got, want)
		}
		if want {
			successHits++
		}
		head := pyx.RuneHead(s, 2000)
		re := pyx.ReSearch(ptQToolFailureRe(), head) != nil
		lit := ptQFailureLiteralFound(head)
		if re && !lit {
			t.Fatalf("failure regex matches %q, prefilter says no", head)
		}
		if lit && !re {
			prefilterOnly++
		}
		want = ptQLooksFailedRef(pyx.Dict{}, s)
		if got := ptQToolResultLooksFailed(pyx.Dict{}, s); got != want {
			t.Fatalf("looks failed %q: got %v, want %v", s, got, want)
		}
		if want {
			failed++
		}
	}
	if failed == 0 || successHits == 0 || prefilterOnly == 0 {
		t.Fatalf("fuzz too narrow: failed=%d success=%d prefilterOnly=%d", failed, successHits, prefilterOnly)
	}
}

// TestPtQPrefiltersRealTranscripts compares old and new on every tool_result
// text as the parser extracts it, and the success-count search on every raw
// line, over real transcripts (EXP_TRANSCRIPTS: a folder of .jsonl files;
// EXP_MAX_BYTES caps the bytes read). Skipped by default: it takes minutes.
func TestPtQPrefiltersRealTranscripts(t *testing.T) {
	root := os.Getenv("EXP_TRANSCRIPTS")
	if root == "" {
		t.Skip("EXP_TRANSCRIPTS not set")
	}
	var maxBytes int64 = 1 << 62
	if s := os.Getenv("EXP_MAX_BYTES"); s != "" {
		var n int64
		for _, c := range s {
			n = n*10 + int64(c-'0')
		}
		maxBytes = n
	}
	var files []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".jsonl" {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	var total int64
	var nfiles, lines, lineHits, results, failedN, isErr, skipped int
	var tOld, tNew, tLineOld, tLineNew time.Duration
	for _, f := range files {
		if total >= maxBytes {
			break
		}
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		nfiles++
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			raw := sc.Bytes()
			total += int64(len(raw)) + 1
			line := pyx.CmDecodeUTF8Replace(raw)
			lines++
			t0 := time.Now()
			want := pyx.ReSearch(ptQToolSuccessCountRe(), line) != nil
			t1 := time.Now()
			got := ptQSuccessCountFound(line)
			tLineOld += t1.Sub(t0)
			tLineNew += time.Since(t1)
			if want != got {
				t.Errorf("success count differs on a line of %s", f)
			}
			if want {
				lineHits++
			}
			v, err := pyx.Loads(line)
			if err != nil {
				continue
			}
			rec, ok := v.(pyx.Dict)
			if !ok {
				continue
			}
			typ := pyx.DictGetOr(rec, "type", nil)
			msg, ok := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
			if !ok || (typ != "user" && typ != "tool_result") {
				continue
			}
			content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any)
			if !ok {
				continue
			}
			for _, bv := range content {
				block, ok := bv.(pyx.Dict)
				if !ok || pyx.DictGetOr(block, "type", nil) != "tool_result" {
					continue
				}
				var text string
				if func() (bad bool) {
					defer func() {
						if recover() != nil {
							bad = true
						}
					}()
					text = ptQToolResultText(block)
					return false
				}() {
					skipped++ // the parser hands such a line off
					continue
				}
				results++
				if v, _ := pyx.DictGet(block, "is_error"); v == true {
					isErr++
				}
				t0 := time.Now()
				want := ptQLooksFailedRef(block, text)
				t1 := time.Now()
				got := ptQToolResultLooksFailed(block, text)
				tOld += t1.Sub(t0)
				tNew += time.Since(t1)
				if want != got {
					t.Errorf("looks failed differs on a tool result of %s", f)
				}
				if want {
					failedN++
				}
			}
		}
		fh.Close()
	}
	t.Logf("files=%d lines=%d bytes=%d", nfiles, lines, total)
	t.Logf("success count on lines: matches=%d old=%s new=%s", lineHits, tLineOld.Round(time.Millisecond), tLineNew.Round(time.Millisecond))
	t.Logf("tool results=%d looks failed=%d (is_error %d) handed off=%d old=%s new=%s",
		results, failedN, isErr, skipped, tOld.Round(time.Millisecond), tNew.Round(time.Millisecond))
}
