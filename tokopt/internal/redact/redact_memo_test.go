package redact

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rdMemoLen() int {
	rdMemo.Lock()
	defer rdMemo.Unlock()
	return len(rdMemo.entries)
}

// TestRedactMemoSameAsFresh: a memo hit returns exactly what an unmemoized
// pass returns, per text and command flag.
func TestRedactMemoSameAsFresh(t *testing.T) {
	rdIsolateHome(t)
	CustomReset()
	t.Cleanup(CustomReset)
	e, err := EngineGet()
	if err != nil {
		t.Fatal(err)
	}
	line := "prose token=abc123XYZ and Bearer abcdefghijklmnop1234 mysql -u r -pHunter2pw here\n"
	texts := []string{strings.Repeat(line, 200), "Ꟍ" + strings.Repeat(line, 200), strings.Repeat("plain text, nothing secret\n", 400)}
	for _, text := range texts {
		for _, cmd := range []bool{false, true} {
			fresh, why := credentialsWhy(e, text, cmd)
			if why != "" {
				t.Fatalf("fresh refused %q", why)
			}
			for i := 0; i < 3; i++ {
				got, why := CredentialsWhy(text, cmd)
				if why != "" || got != fresh {
					t.Fatalf("call %d cmd=%v: why=%q, differs from fresh: %v", i, cmd, why, got != fresh)
				}
			}
			if _, ok := rdMemoGet(text, cmd, mustCustom(t)); !ok {
				t.Errorf("cmd=%v: success not kept", cmd)
			}
		}
	}
	if n := rdMemoLen(); n > rdMemoMaxEntries {
		t.Errorf("%d entries kept, cap %d", n, rdMemoMaxEntries)
	}
	CustomReset()
	if n := rdMemoLen(); n != 0 {
		t.Errorf("CustomReset left %d entries", n)
	}
}

func mustCustom(t *testing.T) *rdCustomState {
	t.Helper()
	st, why := CustomCached()
	if why != "" {
		t.Fatalf("custom state: %q", why)
	}
	return st
}

// TestRedactMemoNeverKeepsRefusal: a refused text (timeout, invalid UTF-8,
// custom patterns that cannot be applied) is never kept, and is redacted
// afresh on the next call.
func TestRedactMemoNeverKeepsRefusal(t *testing.T) {
	home := rdIsolateHome(t)
	CustomReset()
	t.Cleanup(CustomReset)
	base, per := BudgetBase, RdBudgetPerMB
	t.Cleanup(func() { BudgetBase, RdBudgetPerMB = base, per })

	in := strings.Repeat("prose with token=abc123XYZ and Bearer abcdefghijklmnop1234 here\n", 30_000)
	BudgetBase, RdBudgetPerMB = time.Millisecond, 0
	for i := 0; i < 2; i++ {
		if out, why := CredentialsWhy(in, false); why != RdRefuseTimeout || out != "" {
			t.Fatalf("call %d: why=%q out=%d bytes, want a timeout refusal", i, why, len(out))
		}
	}
	if n := rdMemoLen(); n != 0 {
		t.Fatalf("a timeout refusal was kept (%d entries)", n)
	}
	BudgetBase, RdBudgetPerMB = base, per
	out, why := CredentialsWhy(in, false)
	if why != "" || strings.Contains(out, "abc123XYZ") {
		t.Fatalf("restored budget: why=%q leaked=%v", why, strings.Contains(out, "abc123XYZ"))
	}

	bad := strings.Repeat("token=abc123XYZ ", 1000) + "\xff"
	for i := 0; i < 2; i++ {
		if _, why := CredentialsWhy(bad, false); why != RefuseUTF8 {
			t.Fatalf("invalid UTF-8: why=%q", why)
		}
	}
	if _, ok := rdMemoGet(bad, false, mustCustom(t)); ok {
		t.Error("an invalid UTF-8 refusal was kept")
	}

	// A kept success is not served once the custom patterns fail to load (no
	// CustomReset: the environment names a missing pattern file): the call
	// refuses as a fresh one does.
	text := strings.Repeat("MYCO-12345678 token=abc123XYZ\n", 300)
	if _, why := CredentialsWhy(text, false); why != "" {
		t.Fatalf("before the broken file: %q", why)
	}
	if _, ok := rdMemoGet(text, false, mustCustom(t)); !ok {
		t.Fatal("success not kept")
	}
	t.Setenv(CustomEnv, filepath.Join(home, "missing-patterns.json"))
	for i := 0; i < 2; i++ {
		if out, why := CredentialsWhy(text, false); why == "" || out != "" {
			t.Fatalf("missing pattern file, call %d: why=%q out=%d bytes, want a refusal", i, why, len(out))
		}
	}
	// A pattern file that loads: the new state redacts MYCO ids, the kept
	// result (built-ins only) is not served.
	pf := filepath.Join(home, "patterns.json")
	rdWriteFile(t, pf, `{"patterns": ["MYCO-[0-9]{8}"]}`)
	t.Setenv(CustomEnv, pf)
	out, why = CredentialsWhy(text, false)
	if why != "" || strings.Contains(out, "MYCO-12345678") {
		t.Errorf("custom pattern file: why=%q, MYCO id kept=%v", why, strings.Contains(out, "MYCO-12345678"))
	}
}

// TestRedactMemoBounded: the memo keeps at most rdMemoMaxEntries entries
// and rdMemoMaxBytes bytes.
func TestRedactMemoBounded(t *testing.T) {
	rdIsolateHome(t)
	CustomReset()
	t.Cleanup(CustomReset)
	st := mustCustom(t)
	for i := 0; i < 10; i++ {
		text := strings.Repeat(string(rune('a'+i)), rdMemoMaxBytes/3)
		rdMemoPut(text, false, st, text)
		rdMemo.Lock()
		n, b := len(rdMemo.entries), rdMemo.bytes
		rdMemo.Unlock()
		if n > rdMemoMaxEntries || b > rdMemoMaxBytes {
			t.Fatalf("after %d puts: %d entries, %d bytes", i+1, n, b)
		}
	}
	huge := strings.Repeat("x", rdMemoMaxBytes)
	rdMemoPut(huge, false, st, huge)
	if _, ok := rdMemoGet(huge, false, st); ok {
		t.Error("an entry over the byte cap was kept")
	}
	small := strings.Repeat("y", rdMemoMinBytes-1)
	rdMemoPut(small, false, st, small)
	if _, ok := rdMemoGet(small, false, st); ok {
		t.Error("a text under rdMemoMinBytes was kept")
	}
}
