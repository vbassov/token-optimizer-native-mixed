package preread

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// Ported from upstream tests/test_periphery_excerpt_redaction.py (00b6a653):
// a related file is redacted whole before its excerpt is picked, and a file
// that cannot be redacted is skipped. Secrets are assembled at runtime.

var ppxToken = "ghp_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij"

func ppxWrite(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func ppxFuncs() string {
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString("def handler_" + strconv.Itoa(i) + "(alpha, beta):\n    total = alpha + beta * " +
			strconv.Itoa(i) + "\n    return total - alpha\n\n")
	}
	return b.String()
}

func TestPeripheryShortCredentialInRelatedHeaderIsRedacted(t *testing.T) {
	rdIsolateHome(t)
	p := ppxWrite(t, t.TempDir(), "settings.py", `GITHUB_TOKEN = "`+ppxToken+`"`+"\nDEBUG = True\n")
	block, shown, ok := prrPeripheryBlock([]string{p})
	if !ok {
		t.Fatalf("hand-off: %q", codemap.PrrWhy)
	}
	if strings.Contains(block, ppxToken) || strings.Contains(block, ppxToken[:12]) {
		t.Errorf("the token reached the block: %q", block)
	}
	if !strings.Contains(block, "settings.py") || !strings.Contains(block, "DEBUG = True") {
		t.Errorf("the map is missing: %q", block)
	}
	if len(shown) != 1 || shown[0] != p {
		t.Errorf("shown = %q", shown)
	}
}

func TestPeripheryFileIsSkippedWhenRedactionFails(t *testing.T) {
	rdIsolateHome(t)
	p := ppxWrite(t, t.TempDir(), "settings.py", `GITHUB_TOKEN = "`+ppxToken+`"`+"\nDEBUG = True\n")
	t.Setenv(redact.RdCustomEnv, "relative-patterns.json") // a failed custom pattern load: no redactor
	block, shown, ok := prrPeripheryBlock([]string{p})
	if !ok || block != "" || len(shown) != 0 {
		t.Errorf("block %q, shown %q, ok %v; want nothing", block, shown, ok)
	}
}

func TestPeripheryUnreadableFileIsSkipped(t *testing.T) {
	rdIsolateHome(t)
	block, shown, ok := prrPeripheryBlock([]string{filepath.Join(t.TempDir(), "missing.py")})
	if !ok || block != "" || len(shown) != 0 {
		t.Errorf("block %q, shown %q, ok %v; want nothing", block, shown, ok)
	}
}

// Ported from upstream c9b946be and ca3d8d7a: all related files of one read
// share one 400 KB redaction budget. A file that does not fit is skipped
// unread, and spends nothing; a smaller one after it still gets in.
func TestPeripheryRelatedFilesShareOneBudget(t *testing.T) {
	rdIsolateHome(t)
	dir := t.TempDir()
	body := "x = 1\n"
	big := ppxWrite(t, dir, "big.py", strings.Repeat(body, prrMaxRelatedBytes/len(body)+1))
	small := ppxWrite(t, dir, "small.py", strings.Repeat(body, 100))
	budget := prrNewRelatedBudget()
	if s, ok := prrSummarizeFile(big, budget); !ok || s != nil || budget.left != prrMaxRelatedBytes {
		t.Fatalf("over the limit: summary %v, ok %v, left %d; want skipped, nothing spent", s, ok, budget.left)
	}
	if _, ok := prrSummarizeFile(small, budget); !ok || budget.left != prrMaxRelatedBytes-int64(100*len(body)) {
		t.Fatalf("small file: ok %v, left %d", ok, budget.left)
	}
	budget.left = int64(100*len(body)) - 1
	if s, ok := prrSummarizeFile(small, budget); !ok || s != nil || budget.left != int64(100*len(body))-1 {
		t.Fatalf("no longer fits: summary %v, ok %v, left %d; want skipped, nothing spent", s, ok, budget.left)
	}
}

func TestPeripheryRawMapKeptWhenItHoldsNoRedactedValue(t *testing.T) {
	rdIsolateHome(t)
	p := ppxWrite(t, t.TempDir(), "big.py", `_BUCKET_KEYS = ("in", "out", "cr")`+"\n\n"+ppxFuncs())
	block, _, ok := prrPeripheryBlock([]string{p})
	if !ok {
		t.Fatalf("hand-off: %q", codemap.PrrWhy)
	}
	if !strings.Contains(block, "(signatures)") || !strings.Contains(block, "def handler_0(alpha, beta)") {
		t.Errorf("the signature map is missing: %q", block)
	}
}

func TestPeripheryRawMapNeverShowsARedactedValue(t *testing.T) {
	rdIsolateHome(t)
	dir := t.TempDir()
	raw := `def connect(token="` + ppxToken + `"):` + "\n    return token\n\n" + ppxFuncs()
	p := ppxWrite(t, dir, "big.py", raw)
	safe := strings.Replace(raw, ppxToken, "[REDACTED]", 1)
	fallback := &codesum.PrrSummary{Text: "fallback digest", ReplacementType: "digest"}
	out, ok := prrRawMapIfClean(p, raw, safe, fallback, nil)
	if !ok {
		t.Fatalf("hand-off: %q", codemap.PrrWhy)
	}
	if strings.Contains(out.Text, ppxToken[:10]) {
		t.Errorf("the raw map shows the removed value: %q", out.Text)
	}
	// Line counts that differ: the redacted digest stands.
	if out, ok := prrRawMapIfClean(p, raw, safe+"\nextra", fallback, nil); !ok || out != fallback {
		t.Errorf("different line counts: got %+v, want the fallback", out)
	}
	block, _, ok := prrPeripheryBlock([]string{p})
	if !ok {
		t.Fatalf("hand-off: %q", codemap.PrrWhy)
	}
	if strings.Contains(block, ppxToken[:10]) {
		t.Errorf("the token reached the block: %q", block)
	}
}

// Ported from upstream 0e17cf2a and 212a5090 (tests/test_periphery_raw_map_check.py):
// a raw map is refused when it holds a removed value in any letter case or
// punctuation, or one the redactor would still hide; an ordinary map is kept.
func ppxShowsNone(t *testing.T, raw, safe, shown string) bool {
	t.Helper()
	removed, ok := prrRemovedSpans(raw, safe)
	if !ok {
		t.Fatalf("line counts differ: %q %q", raw, safe)
	}
	return prrRawMapShowsNone(removed, shown, nil)
}

func TestPeripheryRawMapCheck(t *testing.T) {
	rdIsolateHome(t)
	for _, shown := range []string{"def f(v=<a-b-c>)", "def f(v=`A-B-C`)", "def f(v=x.a-b-c.y)"} {
		if ppxShowsNone(t, `k1="a-b-c", k2="secret123"`, `k1="[X]", k2="[Y]"`, shown) {
			t.Errorf("a short punctuated value was kept: %q", shown)
		}
	}
	if ppxShowsNone(t, `K = "SeCrEtVaLuE12"`, `K = "[X]"`, "def f(v='secretvalue12')") {
		t.Error("a recased value was kept")
	}
	for _, shown := range []string{
		"def f(v)\n[CREDENTIAL REDACTED: " + ppxToken + "]",
		"def f(v)\n[CREDENTIAL REDACTED: JWT] " + ppxToken,
		"def f(v)\nT = '" + ppxToken + "'",
	} {
		if ppxShowsNone(t, `Z = "zzqq"`, `Z = "[X]"`, shown) {
			t.Errorf("a map with a secret was kept: %q", shown)
		}
	}
	for _, shown := range []string{"def f(v): ...", "def handler_0(alpha, beta)", "MAX_TOKENS = 4096", "def f(*args, **kw)"} {
		if !ppxShowsNone(t, `Z = "zzqq"`, `Z = "[X]"`, shown) {
			t.Errorf("an ordinary map was refused: %q", shown)
		}
	}
}

// Ported from upstream ca3d8d7a: the check of a raw map spends from the read's
// budget, and a map larger than what is left is refused with nothing spent.
func TestPeripheryRawMapCheckSpendsTheBudget(t *testing.T) {
	rdIsolateHome(t)
	shown := "def handler_0(alpha, beta)"
	budget := &prrRelatedBudget{left: int64(len(shown)) - 1}
	if prrNothingToHide(shown, budget) || budget.left != int64(len(shown))-1 {
		t.Fatalf("over the budget: left %d", budget.left)
	}
	budget.left = 100
	if !prrNothingToHide(shown, budget) || budget.left != 100-int64(len(shown)) {
		t.Fatalf("within the budget: left %d", budget.left)
	}
}
