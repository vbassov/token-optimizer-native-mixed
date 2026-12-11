package preread

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Ported from upstream tests/test_redact_cut_shrink.py (aa752244) and
// tests/test_redact_cut_sites.py (2fedbedd): a bounded cut must not let a
// straddling secret move into the kept prefix, and every cut of raw text
// happens after redaction. Secrets are assembled at runtime.

var (
	rcToken = "ghp_" + "M1n2B3v4C5x6Z7l8K9j0H1g2F3d4S5a6P7o8"
	rcHead  = rcToken[:20]
	rcPart  = rcToken[:12]
	rcJWT   = "eyJ" + strings.Repeat("hG7x", 400) + "." + strings.Repeat("Qz9w", 400) + "." + strings.Repeat("Kp3r", 400)
	rcBig   = "sk-" + strings.Repeat("aB3d", 1250) // 5,003 characters, hidden as one short placeholder
)

const rcEdge = 6000

// rcShrinking is two big secrets, then secret with keep characters before limit + rcEdge.
func rcShrinking(limit int, secret string, keep int) string {
	head := rcBig + " " + rcBig[:2000] + " "
	return head + strings.Repeat("w", limit+rcEdge-len(head)-keep-1) + " " + secret + " tail"
}

// rcAt is a line whose token starts 20 characters before cut.
func rcAt(cut int) string {
	return strings.Repeat("w", cut-21) + " " + rcToken + " tail"
}

func rcAbsent(t *testing.T, what, out string, pieces ...string) {
	t.Helper()
	for _, p := range pieces {
		if strings.Contains(out, p) {
			t.Errorf("%s: %q survived", what, p)
		}
	}
}

func TestCutBodySecretAtTheOldEdge(t *testing.T) {
	rdIsolateHome(t)
	out := checkpoint.SsNeutralize(rcShrinking(4000, rcToken, 20), 4000)
	rcAbsent(t, "short token", out, rcHead, rcToken[4:12])
	out = checkpoint.SsNeutralize(rcShrinking(4000, rcJWT, 1500), 4000)
	rcAbsent(t, "long JWT", out, "hG7x", "Qz9w")
}

func TestCutBodyPEMBeforeTheEdge(t *testing.T) {
	rdIsolateHome(t)
	pem := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("MIIE", 2000) + "\n-----END PRIVATE KEY-----\n"
	body := pem + strings.Repeat("w", 4000+rcEdge-len(pem)-20) + rcToken + "\nrest"
	rcAbsent(t, "pem", checkpoint.SsNeutralize(body, 4000), rcHead, rcToken[4:12], "MIIE")
}

func TestCutBodyQuotedValueAcrossTheEdge(t *testing.T) {
	rdIsolateHome(t)
	value := strings.Repeat("correct horse battery ", 60)
	text := rcShrinking(4000, `--password "`+value+`"`, 600)
	rcAbsent(t, "quoted value", checkpoint.SsNeutralize(text, 4000), "horse battery")
}

func TestCutScalarSecretAfterCollapsedSpaces(t *testing.T) {
	rdIsolateHome(t)
	for _, c := range []struct {
		secret string
		keep   int
	}{{rcToken, 20}, {rcJWT, 1500}} {
		out := checkpoint.UpsSafeRecovered("x"+strings.Repeat(" ", 200+rcEdge-c.keep-1)+c.secret, 200)
		rcAbsent(t, "scalar", out, c.secret[:8], c.secret[:20])
	}
	out := checkpoint.UpsSafeRecovered(strings.Repeat(rcBig[:3000]+" ", 2)+strings.Repeat(" ", 178)+rcToken, 200)
	rcAbsent(t, "scalar after hidden secrets", out, rcToken[4:12])
}

// One line longer than any window that is affordable to redact: with no line
// end to stop at, only text that cannot be part of a secret may stay.
func TestCutOneEndlessLineNeverShowsTheSecret(t *testing.T) {
	rdIsolateHome(t)
	for _, value := range []string{
		"eyJ" + strings.Repeat("hG7x", 20000),           // JWT, first segment never ends
		"https://user:" + strings.Repeat("hG7x", 20000), // userinfo, the @ is out of sight
		"https://" + strings.Repeat("hG7x", 20000),
		`--password "` + strings.Repeat("hG7x horse ", 8000), // quote never closes in sight
		"--password '" + strings.Repeat("hG7x horse ", 8000),
		`API_KEY="` + strings.Repeat("hG7x horse ", 8000),
	} {
		tail := value + `" ' @host.example .` + strings.Repeat("a", 12) + "." + strings.Repeat("b", 12)
		rcAbsent(t, "body "+value[:12], checkpoint.SsNeutralize("run "+tail, 4000), "hG7x")
		rcAbsent(t, "scalar "+value[:12], checkpoint.UpsSafeRecovered("run "+tail, 200), "hG7x")
	}
}

func TestCutOneEndlessLineWithHiddenSecretsBeforeTheEdge(t *testing.T) {
	rdIsolateHome(t)
	for pad := 0; pad < 60; pad += 4 {
		text := strings.Repeat(rcBig+" ", 12) + strings.Repeat("w", pad) + " " + strings.Repeat(rcToken+" ", 3000)
		rcAbsent(t, "hidden secrets", checkpoint.SsNeutralize(text, 4000), rcToken[4:12], "aB3d")
	}
}

func TestCutCleanTextIsByteIdentical(t *testing.T) {
	rdIsolateHome(t)
	for _, text := range []string{
		strings.Repeat("- edited parser, ran 12 tests\n", 10),
		strings.Repeat("- edited parser, ran 12 tests\n", 2000),
		strings.Repeat("- edited parser, ran 12 tests\n", 34000),
		strings.Repeat("edited parser, ran 12 tests; ", 350),
		strings.Repeat("edited parser, ran 12 tests; ", 3000), // one 87 KB line
		strings.Repeat(`he said "so" and it's fine, `, 3000),
	} {
		for _, limit := range []int{800, 1500, 4000} {
			want := text
			if len(text) > limit {
				want = text[:limit] + "\n[... truncated]"
			}
			if got := checkpoint.SsNeutralize(text, limit); got != want {
				t.Errorf("body of %d chars, limit %d: changed (%d chars, want %d)", len(text), limit, len(got), len(want))
			}
		}
		collapsed := strings.Join(strings.Fields(text), " ")
		for _, limit := range []int{12, 60, 200, 400} {
			want := collapsed[:min(limit, len(collapsed))] // Python's slice stops at the end
			if got := checkpoint.UpsSafeRecovered(text, limit); got != want {
				t.Errorf("scalar of %d chars, limit %d: %q, want %q", len(text), limit, got, want)
			}
		}
	}
}

func TestCutWithoutALimitIsWholeAndRedacted(t *testing.T) {
	rdIsolateHome(t)
	clean := strings.Repeat("line of text\n", 1000)
	if got := checkpoint.SsNeutralize(clean, redact.RdNoCut); got != clean {
		t.Errorf("no limit: the clean body changed (%d chars, want %d)", len(got), len(clean))
	}
	rcAbsent(t, "no limit", checkpoint.SsNeutralize(clean+rcToken, redact.RdNoCut), rcToken)
	scalar := strings.Repeat("a  b ", 3000)
	if got := checkpoint.UpsSafeRecovered(scalar, redact.RdNoCut); got != strings.Join(strings.Fields(scalar), " ") {
		t.Errorf("no limit: the scalar was cut (%d chars)", len(got))
	}
}

func TestCutRedactorNeverGetsAnUnboundedText(t *testing.T) {
	rdIsolateHome(t)
	var sizes []int
	record := func(s string) (string, bool) {
		sizes = append(sizes, len(s))
		return redact.RdRedacted(s)
	}
	if _, ok := redact.RdRedactForCut(strings.Repeat("w ", 500000), 4000, rcEdge, record); !ok {
		t.Fatal("redact_for_cut failed on clean text")
	}
	if len(sizes) == 0 {
		t.Fatal("the redactor was never called")
	}
	for _, n := range sizes {
		if n >= 4000+2*rcEdge+100 {
			t.Errorf("the redactor got %d characters", n)
		}
	}
}

func TestCutFailureLeavesOneTraceWithoutTheText(t *testing.T) {
	rdIsolateHome(t)
	var warn bytes.Buffer
	redact.RdWarnOut = &warn
	t.Cleanup(func() { redact.RdWarnOut = os.Stderr })
	redact.RdTraced.Range(func(k, _ any) bool { redact.RdTraced.Delete(k); return true })
	t.Cleanup(func() { redact.RdTraced.Range(func(k, _ any) bool { redact.RdTraced.Delete(k); return true }) })
	refuse := func(string) (string, bool) { return "", false }
	for i := 0; i < 2; i++ {
		if out, ok := redact.RdRedactForCut("private words", 100, rcEdge, refuse); ok || out != "" {
			t.Fatalf("a refusing redactor gave %q, %v", out, ok)
		}
	}
	if _, ok := redact.RdRedactForCutStrict("private words", 100, rcEdge, refuse); ok {
		t.Fatal("strict: a refusing redactor succeeded")
	}
	got := warn.String()
	if strings.Count(got, "text withheld") != 1 || strings.Contains(got, "private words") {
		t.Errorf("trace = %q, want one line without the text", got)
	}
	// The callers withhold the whole text.
	t.Setenv(redact.RdCustomEnv, "relative-patterns.json")
	if out := checkpoint.SsNeutralize("private words", 100); out != "" {
		t.Errorf("body without a redactor = %q", out)
	}
	if out := checkpoint.UpsSafeRecovered("private words", 100); out != "" {
		t.Errorf("scalar without a redactor = %q", out)
	}
}

func TestCutOneLongLineKeepsTextAfterARedaction(t *testing.T) {
	rdIsolateHome(t)
	line := "start " + rcToken + " " + strings.Repeat("edited parser; ", 4000)
	out, ok := redact.RdRedactForCut(line, 4000, rcEdge, nil)
	if !ok {
		t.Fatal("redact_for_cut failed")
	}
	if strings.Contains(out, rcToken) || len(out) <= 4000 || !strings.Contains(out, "parser") {
		t.Errorf("kept %d characters: token hidden %v, parser kept %v", len(out), !strings.Contains(out, rcToken), strings.Contains(out, "parser"))
	}
}

func TestCutTextSites(t *testing.T) {
	rdIsolateHome(t)
	rcAbsent(t, "docstring", codesum.SmShortDocstring(rcAt(119)), rcPart)
	doc := strings.Repeat("word\n\n   ", 10) + strings.Repeat(" ", 40) + strings.Repeat("x", 40) + " " + rcToken + strings.Repeat(" tail ", 30)
	rcAbsent(t, "docstring split by the collapse", codesum.SmShortDocstring(doc), rcPart)
	rcAbsent(t, "js signature", codesum.SmNormalizeJSSignature("function f(a = '"+rcAt(119)[16:]+"')", ""), rcPart)

	md := "# " + rcAt(100) + "\n\ntext\n"
	s, ok := codesum.PrrSummarizeNonCode("a.md", ".md", md, 0, int64(len(md)))
	if !ok || s == nil {
		t.Fatal("markdown outline: no summary")
	}
	rcAbsent(t, "markdown heading", s.Text, rcPart)

	// The whole-outline cap lands 20 characters into the token.
	var b strings.Builder
	for i := 0; i < 19; i++ {
		b.WriteString("# h" + strings.Repeat("w", 90) + "\n")
	}
	b.WriteString("# z " + rcToken + "\n")
	saved := codesum.PrrNonCodeCap["outline"]
	t.Cleanup(func() { codesum.PrrNonCodeCap["outline"] = saved })
	codesum.PrrNonCodeCap["outline"] = 1_000_000
	s, _ = codesum.PrrSummarizeNonCode("a.md", ".md", b.String(), 0, int64(b.Len()))
	at := strings.Index(s.Text, rcToken)
	if at < 0 {
		t.Fatalf("markdown outline without a cap lacks the token: %q", s.Text)
	}
	codesum.PrrNonCodeCap["outline"] = at + 20
	s, _ = codesum.PrrSummarizeNonCode("a.md", ".md", b.String(), 0, int64(b.Len()))
	rcAbsent(t, "markdown outline cap", s.Text, rcPart)

	src := rcAt(160) + "\nx\n"
	rcAbsent(t, "digest line", codesum.PrrRenderDigest(src, "a.unknown", 2), rcPart)
	key := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("MIIEhG7x\n", 40) + "-----END PRIVATE KEY-----\n"
	rcAbsent(t, "digest of a key file", codesum.PrrRenderDigest(key, "a.unknown", 42), "MIIEhG7x")
}

func TestCutTextSitesKeepCleanText(t *testing.T) {
	rdIsolateHome(t)
	long := strings.Repeat("edited parser, ran 12 tests; ", 60)
	collapsed := strings.Join(strings.Fields(long), " ")
	if got := codesum.SmShortDocstring(long); got != collapsed[:119]+"…" {
		t.Errorf("docstring = %q", got)
	}
	if got := codesum.SmShortDocstring("short"); got != "short" {
		t.Errorf("short docstring = %q", got)
	}
	if got := codesum.PrrRenderDigest(long+"\nx\n", "a.unknown", 2); !strings.Contains(got, "- "+long[:160]) {
		t.Errorf("digest line was changed: %q", got)
	}
	md := "# " + strings.TrimSpace(long) + "\n"
	s, ok := codesum.PrrSummarizeNonCode("a.md", ".md", md, 0, int64(len(md)))
	if !ok || s == nil || !strings.Contains(s.Text, strings.TrimSpace(long[:100])) {
		t.Errorf("markdown heading was changed")
	}
	if got := redact.RdCutText("short", 10, "..."); got != "short" {
		t.Errorf("cut_text of a text that fits = %q", got)
	}
	if got := redact.RdCutText(long, 20, "..."); got != long[:20]+"..." {
		t.Errorf("cut_text = %q", got)
	}
}

func TestCutIntelSummary(t *testing.T) {
	rdIsolateHome(t)
	re := posttool.PtIntelRegex()
	if re == nil {
		t.Fatal("intel regexes did not compile")
	}
	// The margin is not a guarantee: many hidden secrets shrink the kept text.
	text := strings.Repeat(rcBig+" ", 2) + strings.Repeat("w", 56_000-2*len(rcBig)-22) + " /srv/" + rcToken + "/a.py"
	rcAbsent(t, "summary margins", posttool.PtSummarize(re, "Bash", text), rcPart)

	filler := strings.Repeat("ok line about the build\n", 400)
	for _, p := range ppPaths {
		for _, line := range []string{"see %s\n", "TypeError: failed in %s\n", "WARN old file %s\n"} {
			ppClean(t, "intel summary", posttool.PtSummarize(re, "Bash", strings.Replace(line, "%s", p, 1)+filler))
		}
	}
	for _, pad := range []int{60, 90, 105, 115} {
		out := posttool.PtSummarize(re, "Bash", "see /"+strings.Repeat("d", pad)+"/"+ppGH+"/x.py\n"+filler)
		if strings.Contains(out, "ghp_") {
			t.Errorf("pad %d: a cut key was left as a prefix: %q", pad, out)
		}
	}
	plain := "see " + ppNormal + "\nTypeError: failed in " + ppNormal + "\n" + filler
	want := "Bash: 402 lines, " + pyx.Itoa(len(plain)) + " chars\nFiles: " + ppNormal + "\nERR: TypeError in " + ppNormal
	if got := posttool.PtSummarize(re, "Bash", plain); got != want {
		t.Errorf("normal summary\n got %q\nwant %q", got, want)
	}

	var warn bytes.Buffer
	redact.RdWarnOut = &warn
	t.Cleanup(func() { redact.RdWarnOut = os.Stderr })
	t.Setenv(redact.RdCustomEnv, "relative-patterns.json")
	out := posttool.PtSummarize(re, "Bash", plain)
	if strings.Contains(out, ppNormal) || !strings.HasPrefix(out, "Bash: 402 lines") {
		t.Errorf("no redactor: %q, want the counts only", out)
	}
}
