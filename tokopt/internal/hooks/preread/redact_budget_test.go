package preread

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// rdPatternByLabel is the built-in pattern with that label.
func rdPatternByLabel(t *testing.T, e *redact.RdEngine, label string) *redact.RdPattern {
	t.Helper()
	for i := range e.Pats {
		if e.Pats[i].Label == label {
			return &e.Pats[i]
		}
	}
	t.Fatalf("no pattern %q", label)
	return nil
}

// TestRedactLineSearchSameMatches: the two line-scanning patterns (possessive
// blank run, start skipping) give exactly the substitution of the Python
// pattern run by a plain backtracking search, origins included.
func TestRedactLineSearchSameMatches(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	e, err := redact.RdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	toks := []string{"mysql", "MySQL", "myſql", "sshpass", "SSHPASS", "ſshpass", "redis-cli", "REDIS-CLI", "mariadb",
		" ", "  ", "\t", "\n", "\n ", "-p", "-a", "-", "-p-", "-pX", "\"", "'", "x", "sec", "Ꟍ", "é", "_",
		"[CREDENTIAL REDACTED:", "[CREDENTIAL REDACTED: x]", "=", "--",
		" -p ", " -p ", " -a ", " -a ", " -pX ", " -p\"q r\"", " -a 'v'", " -p -", "mysql ", "sshpass ", "redis-cli ", "mariadb "}
	r := rand.New(rand.NewSource(20261210))
	for _, label := range []string{"MySQL password flag", "CLI password flag (short)"} {
		p := rdPatternByLabel(t, e, label)
		if p.Skip == nil {
			t.Fatalf("%s: no start finder", label)
		}
		old := *p
		old.Skip = nil
		old.Re = pyx.MustPy(strings.Replace(p.Src, `\s++`, `\s+`, 1), p.Flags) // the Python source
		changed := 0
		defer func() {
			if changed < 1000 {
				t.Errorf("%s: only %d inputs redacted", label, changed)
			}
		}()
		for it := 0; it < 20000; it++ {
			var b strings.Builder
			for n := 1 + r.Intn(30); n > 0; n-- {
				b.WriteString(toks[r.Intn(len(toks))])
			}
			rs := []rune(b.String())
			want, wantOrg, err1 := e.SubWithPlaceholder(&old, rs, redact.RdIota(len(rs)))
			got, gotOrg, err2 := e.SubWithPlaceholder(p, rs, redact.RdIota(len(rs)))
			if err1 != nil || err2 != nil {
				t.Fatalf("%s: errors %v %v", label, err1, err2)
			}
			if string(got) != string(want) || fmt.Sprint(gotOrg) != fmt.Sprint(wantOrg) {
				t.Fatalf("%s on %q:\n got  %q\n want %q", label, string(rs), string(got), string(want))
			}
			if string(want) != string(rs) {
				changed++
			}
		}
	}
}

// TestRedactCraftedLongLinesFast: one long line of pattern starts with no
// password flag (quadratic before) and a text whose sentinel nonce walk was
// long finish well inside the budget, redacted.
func TestRedactCraftedLongLinesFast(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	const n = 200_000
	var nonce strings.Builder
	nonce.WriteString("[CREDENTIAL REDACTED: Bearer token] ")
	for i := 0; nonce.Len() < 300_000; i++ {
		fmt.Fprintf(&nonce, "%016x ", i)
	}
	cases := map[string]string{
		"mysql":          strings.Repeat("mysql x ", n/8),
		"mysql newer":    "Ꟍ" + strings.Repeat("mysql x ", n/8),
		"sshpass":        strings.Repeat("sshpass x ", n/10),
		"mixed kinds":    strings.Repeat("redis-cli -a v sshpass z ", n/25),
		"mysql blanks":   "mysql" + strings.Repeat(" ", n) + "x",
		"nonce walk":     nonce.String(),
		"nonce no ph":    nonce.String()[len("[CREDENTIAL REDACTED: Bearer token] "):],
		"nonce walk new": "Ꟍ" + nonce.String(),
	}
	for name, in := range cases {
		for _, cmd := range []bool{false, true} {
			st := time.Now()
			out, why := redact.RedactCredentialsWhy(in, cmd)
			took := time.Since(st)
			if took > 5*time.Second {
				t.Errorf("%s cmd=%v: %v", name, cmd, took)
			}
			if why != "" || out == "" {
				t.Errorf("%s cmd=%v: refused %q", name, cmd, why)
			}
		}
	}
	// The flags are still found on such a line.
	in := strings.Repeat("mysql x ", 1000) + "mysql -u r -pHunter2pw " + strings.Repeat("sshpass x ", 1000) + "sshpass -p Sekret9 ssh h"
	out, why := redact.RedactCredentialsWhy(in, false)
	if why != "" || strings.Contains(out, "Hunter2pw") || strings.Contains(out, "Sekret9") {
		t.Errorf("flags on a long line: why=%q leaked=%v", why, strings.Contains(out, "Hunter2pw") || strings.Contains(out, "Sekret9"))
	}
}

// TestRedactTimeoutRefuses: a spent budget refuses, stores nothing and says so.
func TestRedactTimeoutRefuses(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	base, per := redact.RdBudgetBase, redact.RdBudgetPerMB
	t.Cleanup(func() { redact.RdBudgetBase, redact.RdBudgetPerMB = base, per })
	redact.RdBudgetBase, redact.RdBudgetPerMB = time.Millisecond, 0
	in := strings.Repeat("prose with token=abc123XYZ and Bearer abcdefghijklmnop1234 here\n", 30_000)
	for _, s := range []string{in, "Ꟍ" + in} {
		st := time.Now()
		out, why := redact.RedactCredentialsWhy(s, true)
		if why != redact.RdRefuseTimeout || out != "" {
			t.Fatalf("why=%q out=%d bytes, want a timeout refusal", why, len(out))
		}
		if took := time.Since(st); took > 5*time.Second {
			t.Errorf("refusal took %v", took)
		}
		if got, ok := redact.RedactCredentials(s, false); ok || got != "" {
			t.Errorf("redactCredentials ok=%v out=%d bytes", ok, len(got))
		}
		if tag := redact.RdRefusalTag(); tag != "redact:"+redact.RdRefuseTimeout {
			t.Errorf("tag %q", tag)
		}
	}
	redact.RdBudgetBase = base
	if out, ok := redact.RedactCredentials("password=hunter2PW", false); !ok || strings.Contains(out, "hunter2PW") {
		t.Errorf("restored budget: ok=%v out=%q", ok, out)
	}
}

// TestPyreMatchTimeoutHidesSubject: a match that runs past MatchTimeout gives
// pyx.ErrPyreTimeout (a redaction refusal), with none of the subject in it.
func TestPyreMatchTimeoutHidesSubject(t *testing.T) {
	re := pyx.MustPy(`(?:a|aa)+c`, 0)
	re.MatchTimeout = 50 * time.Millisecond
	subj := []rune(strings.Repeat("a", 60) + "SUBJECTMARK")
	_, err := pyx.PyreSearchFrom(re, subj, 0, false)
	if !errors.Is(err, pyx.ErrPyreTimeout) || strings.Contains(err.Error(), "SUBJECTMARK") {
		t.Fatalf("err = %v", err)
	}
	if redact.RdRefuseWhy(err) != redact.RdRefuseTimeout || redact.RdRefuseWhy(redact.ErrRdTimeout) != redact.RdRefuseTimeout {
		t.Errorf("why = %q", redact.RdRefuseWhy(err))
	}
	if v := pyx.PyreVariant(re, pyx.PyreVarAnchored); v == nil || v.MatchTimeout != re.MatchTimeout {
		t.Errorf("variant does not inherit the timeout")
	}
}

// TestRdSentinelNonceLowestAbsent: the nonce is the lowest %016x value that is
// not a substring of the text, as the old walk from 0 found it.
func TestRdSentinelNonceLowestAbsent(t *testing.T) {
	walk := func(s string) string {
		for i := uint64(0); ; i++ {
			if n := fmt.Sprintf("%016x", i); !strings.Contains(s, n) {
				return n
			}
		}
	}
	fixed := []string{
		"",
		"0000000000000000",
		"0000000000000000 0000000000000001",
		"00000000000000000001", // overlapping windows: ...0000, ...0001
		"000000000000000000020000000000000001",
		"0000000000000000x0000000000000001", // runs broken by a non-hex byte
		"0000000000000000é0000000000000001",
		"000000000000000A 000000000000000a", // uppercase is not the nonce's digit
		"00000000000000000000000000000000000002",
	}
	for _, s := range fixed {
		if got, want := redact.RdSentinelNonce(s), walk(s); got != want {
			t.Errorf("%q: got %s want %s", s, got, want)
		}
	}
	r := rand.New(rand.NewSource(7))
	for it := 0; it < 3000; it++ {
		var b strings.Builder
		for n := r.Intn(12); n > 0; n-- {
			switch r.Intn(4) {
			case 0:
				fmt.Fprintf(&b, "%016x", r.Intn(6))
			case 1:
				b.WriteString(strings.Repeat("0", r.Intn(20)))
			case 2:
				fmt.Fprintf(&b, "%x", r.Intn(1<<20))
			default:
				b.WriteString([]string{" ", "x", "é", "F"}[r.Intn(4)])
			}
		}
		if got, want := redact.RdSentinelNonce(b.String()), walk(b.String()); got != want {
			t.Fatalf("%q: got %s want %s", b.String(), got, want)
		}
	}
	// Redaction with placeholders around the low values keeps them intact.
	in := "[CREDENTIAL REDACTED: x] 0000000000000000 0000000000000001 [CREDENTIAL REDACTED: y] 0000000000000002"
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	if out, ok := redact.RedactCredentials(in, false); !ok || out != in {
		t.Errorf("got %q ok=%v", out, ok)
	}
}
