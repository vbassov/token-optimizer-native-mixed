package preread

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	redactpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// TestRdRedosLintMatchesPython: expectations printed by
// credential_patterns._redos_lint(...) is not None for each source.
func TestRdRedosLintMatchesPython(t *testing.T) {
	cases := []struct {
		src    string
		reject bool
	}{
		{`MYCO-[0-9]{8}`, false}, {`(x+x+)+y`, true}, {`(a|aa)+`, true}, {`((ab)+)+`, true},
		{`(?:a|b)+c`, false}, {`(a|b)+c`, false}, {`(ab|ac)+`, true}, {`(a*)*`, true},
		{`(?P<keep>tok=)[A-Z]{10,}`, false}, {`\bfoo\d+\b`, false}, {`[A-Z]{3}-(\d+-)+x`, true},
		{`(\d+-)+x`, true}, {`(?i)abc+`, false}, {`abc{2,}d`, false}, {`(?:foo|)+bar`, true},
		{`(?=a)(b+)+`, true}, {`(?P<n>a)(?P=n)x`, false}, {`a{,3}`, false}, {`x{2,}?y`, false},
		{`(a{2,})+b`, true}, {`(a{2})+b`, false}, {`[(]+(a)+`, false}, {`(?#comment)(a+)+b`, true},
		{`(?<=x)(y+)+z`, true}, {`((a)|b)+`, false}, {`(.)+`, false}, {`(\w+)+`, true},
		{`(?:\\|x)+`, false}, {`(a|)+b`, true}, {`(a|b|a)*c`, true}, {`(?:ab)+(?:cd)+`, false},
		{`\(a+\)+`, false}, {`(?s:a+)+`, true}, {`(?i:ab|aB)*`, true}, {`x(a?)+`, false},
		{`[]a]+(b+)+`, true}, {`[^]a]+(b+)+`, true}, {`(a{1,3})+`, false}, {`(a+?)+`, true},
		{`abc|`, false}, {`(`, false}, {`)a(b+)+`, true},
	}
	for _, c := range cases {
		if got := redactpkg.RdRedosLint(c.src); got != c.reject {
			t.Errorf("rdRedosLint(%q) = %v, Python rejects = %v", c.src, got, c.reject)
		}
	}
}

func rdWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// rdSeedPatterns writes <claude>/token-optimizer/redact-patterns.json and, when
// verdicts is not "", the probe cache record for that file's hash.
func rdSeedPatterns(t *testing.T, claude, patterns, verdicts string) string {
	t.Helper()
	dir := filepath.Join(claude, "token-optimizer")
	rdWriteFile(t, filepath.Join(dir, "redact-patterns.json"), patterns)
	sum := sha256.Sum256([]byte(patterns))
	hash := hex.EncodeToString(sum[:])
	if verdicts != "" {
		rdWriteFile(t, filepath.Join(dir, "redact-probe-cache.json"),
			`{"`+hash+`": {"verdicts": `+verdicts+`, "complete": true, "probed_at": "2026-01-01T00:00:00+00:00"}}`)
	}
	redactpkg.RdCustomReset()
	return hash
}

// TestRdHandOffNotice: a broken pattern file is told to the user once per file
// content, and the notice never carries file content.
func TestRdHandOffNotice(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	t.Cleanup(redactpkg.RdCustomReset)
	say := func() string {
		var b strings.Builder
		redactpkg.RdHandOffNotice(&b)
		return b.String()
	}

	rdSeedPatterns(t, claude, `{"patterns": ["MYCO-12345678"`, "")
	first := say()
	if !strings.Contains(first, `"systemMessage"`) || !strings.Contains(first, "redaction is INACTIVE") {
		t.Fatalf("broken file: %q", first)
	}
	if strings.Contains(first, "12345678") {
		t.Errorf("the notice leaks the pattern file: %q", first)
	}
	if got := say(); got != "" {
		t.Errorf("same file again: %q", got)
	}
	rdSeedPatterns(t, claude, `{"patterns": {}}`, "")
	if got := say(); !strings.Contains(got, "redaction is INACTIVE") {
		t.Errorf("a changed broken file: %q", got)
	}
	rdSeedPatterns(t, claude, `{"patterns": []}`, "")
	if got := say(); got != "" {
		t.Errorf("a good file: %q", got)
	}
}

func TestRdCustomLoadAndRedact(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	patterns := `{"patterns": [{"regex": "MYCO-[0-9]{8}", "label": "MyCo [id]\n"}, ` +
		`{"regex": "(?P<keep>tok=)[A-Z]{10,}", "label": "tok"}, "AKIA[0-9A-Z]{16}", "MYCO-[0-9]{8}", ` +
		`{"regex": "secret-[a-z]{6,}", "ignore_case": true}]}`

	// No cached probe verdicts yet: the probe runs in process (planning
	// writes nothing), and redact.WriteRedactStatus caches the verdicts in Python's
	// format before the status file.
	hash := rdSeedPatterns(t, claude, patterns, "")
	st, why := redactpkg.RdCustomLoad()
	if why != "" || len(st.Patterns) != 3 || len(st.Probed) != 3 {
		t.Fatalf("no probe cache: why=%q st=%+v", why, st)
	}
	cachePath := filepath.Join(claude, "token-optimizer", "redact-probe-cache.json")
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("loading must not write the probe cache: %v", err)
	}
	if redactpkg.CustomRedactionInPlay() || !quality.PtRedactStatusSure() {
		t.Error("no probe cache: want native (!customRedactionInPlay, ptRedactStatusSure)")
	}
	var warn strings.Builder
	redactpkg.RdWarnOut = &warn
	t.Cleanup(func() { redactpkg.RdWarnOut = os.Stderr })
	probedAt := time.Date(2026, 11, 29, 10, 20, 30, 0, time.UTC)
	if !redactpkg.WriteRedactStatus(probedAt) {
		t.Fatal("writeRedactStatus = false")
	}
	cache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	wantCache := `{"` + hash + `": {"verdicts": {"1": null, "2": null, "5": null}, "complete": true, ` +
		`"probed_at": "2026-11-29T10:20:30+00:00"}}`
	if string(cache) != wantCache {
		t.Errorf("probe cache\n got %s\nwant %s", cache, wantCache)
	}
	if warn.Len() != 0 {
		t.Errorf("clean load printed %q", warn.String())
	}
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Probed != nil || len(st.Patterns) != 3 {
		t.Errorf("after caching: why=%q st=%+v, want the cached verdicts used", why, st)
	}

	hash = rdSeedPatterns(t, claude, patterns, `{"1": null, "2": null, "5": null}`)
	st, why = redactpkg.RdCustomLoad()
	if why != "" {
		t.Fatalf("with probe cache: why = %q", why)
	}
	if len(st.Patterns) != 3 || st.Duplicates != 2 || st.Sha != hash {
		t.Fatalf("patterns=%d duplicates=%d sha=%q, want 3, 2, %q", len(st.Patterns), st.Duplicates, st.Sha, hash)
	}
	if got := st.Patterns[0].Label; got != "MyCo id" {
		t.Errorf("label = %q, want %q (brackets and control characters dropped)", got, "MyCo id")
	}
	for i, wantFlags := range []int{32, 32, 32 | pyx.ReI} {
		if st.Patterns[i].Flags != wantFlags {
			t.Errorf("pattern %d flags = %d, want %d", i, st.Patterns[i].Flags, wantFlags)
		}
	}
	if !st.Patterns[1].Keep || st.Patterns[0].Keep {
		t.Error("keep group detection")
	}
	if redactpkg.CustomRedactionInPlay() || !quality.PtRedactStatusSure() {
		t.Error("loaded natively: want !customRedactionInPlay and ptRedactStatusSure")
	}

	redact := func(in string) string {
		t.Helper()
		out, ok := redactpkg.RedactCredentials(in, false)
		if !ok {
			t.Fatalf("redactCredentials(%q): ok=false", in)
		}
		return out
	}
	// Python: custom patterns first (in file order), then the built-ins.
	for in, want := range map[string]string{
		"id MYCO-12345678 and AKIAIOSFODNN7EXAMPLE":   "id [CREDENTIAL REDACTED: MyCo id] and [CREDENTIAL REDACTED: AWS access key]",
		"x tok=ABCDEFGHIJKL y":                        "x tok=[CREDENTIAL REDACTED: tok] y",
		"a SECRET-abcdefg b":                          "a [CREDENTIAL REDACTED: custom pattern] b",
		"keep [CREDENTIAL REDACTED: MyCo id] MYCO-1":  "keep [CREDENTIAL REDACTED: MyCo id] MYCO-1",
		"[CREDENTIAL REDACTED: z] MYCO-12345678 tail": "[CREDENTIAL REDACTED: z] [CREDENTIAL REDACTED: MyCo id] tail",
		"nothing here":                                "nothing here",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}

	// The status file: path under the Claude home, the file's hash, the counts.
	now := time.Date(2026, 11, 29, 10, 20, 30, 0, time.UTC)
	if !redactpkg.WriteRedactStatus(now) {
		t.Fatal("writeRedactStatus = false")
	}
	got, err := os.ReadFile(filepath.Join(claude, "token-optimizer", "redact-patterns-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(got), "\r\n", "\n")
	src := strings.ReplaceAll(filepath.Join(claude, "token-optimizer", "redact-patterns.json"), `\`, `\\`)
	want := "{\n  \"source\": \"" + src + "\",\n  \"sha256\": \"" + hash + "\",\n  \"active\": true,\n  \"failure\": null,\n" +
		"  \"patterns_loaded\": 3,\n  \"entries_rejected\": 0,\n  \"duplicates_skipped\": 2,\n" +
		"  \"errors\": [],\n  \"updated_at\": \"2026-11-29T10:20:30+00:00\"\n}"
	if text != want {
		t.Errorf("status file\n got %q\nwant %q", text, want)
	}
}

// TestRdCustomRejections: an entry Python rejects is skipped and recorded
// (the others still load), a failed load fails closed, and what this port
// cannot prove equal hands off.
func TestRdCustomRejections(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	// Each entry next to a good one: the good one still loads.
	for name, c := range map[string]struct{ entry, msg string }{
		"empty match":       {`"a*"`, "regex matches empty text"},
		"single characters": {`"[a-z]"`, "matches single characters; too broad to be a credential shape"},
		"most of a paragraph": {`"[a-z ]+"`,
			"matches most of an ordinary paragraph; too broad to be a credential shape"},
		"redos lint":    {`"(x+x+)+y"`, "unsafe regex \u2014 " + redactpkg.RdLintNested},
		"invalid regex": {`"(unclosed"`, "invalid regex (missing ), unterminated subpattern)"},
		// pyre refuses the empty-body repeat; the lint rejects it either way.
		"pyre refuses, lint rejects": {`"(a|)+b"`, "unsafe regex \u2014 " + redactpkg.RdLintAlternation},
		"empty regex":                {`"  "`, "regex is missing or empty"},
		"too long":                   {`"` + strings.Repeat("a", 1001) + `"`, "regex longer than 1000 characters"},
		"ignore_case a string":       {`{"regex": "ABC-[0-9]{5}", "ignore_case": "yes"}`, "ignore_case must be true or false"},
		"a number":                   {`5`, `must be a string or an object with a "regex" key`},
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+c.entry+`, "MYCO-[0-9]{8}"]}`, `{}`)
		st, why := redactpkg.RdCustomLoad()
		if why != "" {
			t.Errorf("%s: why = %q, want a native rejection", name, why)
			continue
		}
		if st.Rejected != 1 || len(st.Errors) != 1 || st.Errors[0] != "entry 1: "+c.msg || len(st.Patterns) != 1 {
			t.Errorf("%s: rejected=%d errors=%q patterns=%d", name, st.Rejected, st.Errors, len(st.Patterns))
		}
	}
	rdSeedPatterns(t, claude, `{"patterns": ["caf\u00e9-[0-9]{6}"]}`, `{}`)
	redactpkg.RdCustomReset()
	if out, ok := redactpkg.RedactCredentials("id caf\u00e9-123456 end", false); !ok || strings.Contains(out, "123456") {
		t.Errorf("non-ASCII regex: %q %v", out, ok)
	}
	for name, c := range map[string]struct{ entry, text string }{
		"inline (?x)":     {`"(?x) ABC- [0-9]{5} # a comment"`, "id ABC-12345 end"},
		"\\B":             {`"\\BAB[0-9]{6}"`, "idAB123456 end"},
		"(?x) two branch": {`"(?x) ZZ- [0-9]{6} | QQ- [0-9]{6}"`, "id QQ-123456 end"},
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+c.entry+`]}`, `{}`)
		redactpkg.RdCustomReset()
		if out, ok := redactpkg.RedactCredentials(c.text, false); !ok || strings.Contains(out, "12345") {
			t.Errorf("%s: %q %v", name, out, ok)
		}
	}
	for name, entry := range map[string]string{
		"inline (?a)":        `"(?a)ABC-[0-9]{5}"`,
		"unpaired surrogate": `{"regex": "ABC-[0-9]{5}", "label": "a\ud800"}`,
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+entry+`]}`, `{}`)
		if _, why := redactpkg.RdCustomLoad(); why != redactpkg.RdWhyCustom {
			t.Errorf("%s: why = %q, want %q", name, why, redactpkg.RdWhyCustom)
		}
	}
	for name, body := range map[string]string{
		"not json":          `{"patterns": [`,
		"not an object":     `[]`,
		"no patterns list":  `{"pattern": []}`,
		"patterns not list": `{"patterns": {}}`,
		"not UTF-8":         "{\"patterns\": [\"\xff\"]}",
	} {
		rdSeedPatterns(t, claude, body, `{}`)
		if _, why := redactpkg.RdCustomLoad(); why != redactpkg.RdWhyCustomFailed {
			t.Errorf("%s: why = %q, want %q", name, why, redactpkg.RdWhyCustomFailed)
		}
		if !redactpkg.CustomRedactionInPlay() || quality.PtRedactStatusSure() || redactpkg.WriteRedactStatus(time.Now()) {
			t.Errorf("%s: a failed load must keep redaction off the native path", name)
		}
		if _, ok := redactpkg.RedactCredentials("MYCO-12345678", false); ok {
			t.Errorf("%s: redactCredentials returned text for a failed load", name)
		}
	}
	// 201 entries: the first 200 are used, with an error line.
	rdSeedPatterns(t, claude, `{"patterns": [`+strings.TrimSuffix(strings.Repeat(`"ABC-[0-9]{5}",`, 201), ",")+`]}`, `{}`)
	if st, why := redactpkg.RdCustomLoad(); why != "" || len(st.Patterns) != 1 || st.Duplicates != 199 ||
		len(st.Errors) != 1 || st.Errors[0] != "201 patterns listed; only the first 200 are used" {
		t.Errorf("201 entries: why=%q st=%+v", why, st)
	}
	// A cached probe verdict that rejects the pattern.
	rdSeedPatterns(t, claude, `{"patterns": ["ABC-[0-9]{5}", "MYCO-[0-9]{8}"]}`, `{"1": "safety probe timed out"}`)
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Rejected != 1 || len(st.Patterns) != 1 ||
		st.Errors[0] != "entry 1: safety probe timed out" {
		t.Errorf("probe rejection: why=%q st=%+v", why, st)
	}
	// A BOM and a duplicate-only file need no probe.
	rdSeedPatterns(t, claude, "\ufeff"+`{"patterns": ["AKIA[0-9A-Z]{16}"]}`, "")
	if st, why := redactpkg.RdCustomLoad(); why != "" || len(st.Patterns) != 0 || st.Duplicates != 1 {
		t.Errorf("BOM + built-in duplicate: why=%q st=%+v", why, st)
	}

	// Status file, stderr and probe cache of a load with a rejected entry.
	body := `{"patterns": ["a*", "MYCO-[0-9]{8}"]}`
	hash := rdSeedPatterns(t, claude, body, "")
	if err := os.Remove(filepath.Join(claude, "token-optimizer", "redact-probe-cache.json")); err != nil {
		t.Fatal(err)
	}
	var warn strings.Builder
	redactpkg.RdWarnOut = &warn
	t.Cleanup(func() { redactpkg.RdWarnOut = os.Stderr })
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if !redactpkg.WriteRedactStatus(now) {
		t.Fatal("writeRedactStatus = false")
	}
	dir := filepath.Join(claude, "token-optimizer")
	src := filepath.Join(dir, "redact-patterns.json")
	if want := "[token-optimizer] custom redaction patterns (" + src + "): entry 1: regex matches empty text\n"; warn.String() != want {
		t.Errorf("stderr\n got %q\nwant %q", warn.String(), want)
	}
	got, err := os.ReadFile(filepath.Join(dir, "redact-patterns-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	wantStatus := "{\n  \"source\": \"" + strings.ReplaceAll(src, `\`, `\\`) + "\",\n  \"sha256\": \"" + hash +
		"\",\n  \"active\": true,\n  \"failure\": null,\n  \"patterns_loaded\": 1,\n  \"entries_rejected\": 1,\n" +
		"  \"duplicates_skipped\": 0,\n  \"errors\": [\n    \"entry 1: regex matches empty text\"\n  ],\n" +
		"  \"updated_at\": \"2026-12-01T08:00:00+00:00\"\n}"
	if text := strings.ReplaceAll(string(got), "\r\n", "\n"); text != wantStatus {
		t.Errorf("status file\n got %q\nwant %q", text, wantStatus)
	}
	cache, err := os.ReadFile(filepath.Join(dir, "redact-probe-cache.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"` + hash + `": {"verdicts": {"2": null}, "complete": true, "probed_at": "2026-12-01T08:00:00+00:00"}}`; string(cache) != want {
		t.Errorf("probe cache\n got %s\nwant %s", cache, want)
	}
}

// TestRdSafetyProbeBounded: a pattern that passes the lint but backtracks
// catastrophically is rejected by the in-process probe within its budget,
// and the patterns around it still load (security: no hook can hang on a
// custom pattern, and a slow pattern never reaches redaction).
func TestRdSafetyProbeBounded(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	rdSeedPatterns(t, claude, `{"patterns": ["MYCO-[0-9]{8}", "\\w*\\w*\\w*\\w*\\w*\\w*Q", "ZED-[0-9]{6}"]}`, "")
	start := time.Now()
	st, why := redactpkg.RdCustomLoad()
	elapsed := time.Since(start)
	if why != "" {
		t.Fatalf("why = %q", why)
	}
	if elapsed > redactpkg.RdProbePassBudget*redactpkg.RdProbeMaxPasses+2*time.Second {
		t.Errorf("probe took %v, beyond its budget", elapsed)
	}
	if st.Rejected != 1 || len(st.Patterns) != 2 || st.Errors[0] != "entry 2: "+redactpkg.RdProbeTimedOut {
		t.Errorf("rejected=%d patterns=%d errors=%q", st.Rejected, len(st.Patterns), st.Errors)
	}
	// The verdicts are kept for the process: loading again does not re-probe.
	start = time.Now()
	if _, why := redactpkg.RdCustomLoad(); why != "" || time.Since(start) > time.Second {
		t.Errorf("second load: why=%q took %v", why, time.Since(start))
	}
}

// TestRdNtExpandVars: ntpath.expandvars cases (expected values from Python's
// ntpath for the same environment).
func TestRdNtExpandVars(t *testing.T) {
	t.Setenv("RDX", "val")
	for in, want := range map[string]string{
		`%RDX%\a`:          `val\a`,
		`%rdx%\a`:          `val\a`, // os.environ keys are upper-cased on Windows
		`$RDX\a`:           `val\a`,
		`${RDX}\a`:         `val\a`,
		`%RD_MISSING%\a`:   `%RD_MISSING%\a`,
		`$RD_MISSING\a`:    `$RD_MISSING\a`,
		`${RD_MISSING}\a`:  `${RD_MISSING}\a`,
		`%%RDX%%`:          `%RDX%`,
		`$$RDX`:            `$RDX`,
		`'%RDX%'\a`:        `'%RDX%'\a`,
		`'unclosed %RDX%`:  `'unclosed %RDX%`,
		`a%RDX`:            `a%RDX`,
		`a${RDX`:           `a${RDX`,
		`$`:                `$`,
		`a$-b`:             `a$-b`,
		`$RDX-x`:           `$RDX-x`, // "-" is a name character
		`C:\x\$RDX.json`:   `C:\x\val.json`,
		`C:\x\%RDX%x%RDX%`: `C:\x\valxval`,
	} {
		got, ok := redactpkg.RdNtExpandVars(in)
		if !ok || got != want {
			t.Errorf("expandvars(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := redactpkg.RdNtExpandVars(`%=C:%\x`); ok {
		t.Error(`"=" names are not followed`)
	}
}

// TestRdCustomPathResolution: the env var, then the settings.json env block,
// then the default file; a quoted value loses one quote pair.
func TestRdCustomPathResolution(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || strings.ContainsAny(dir, "$%") {
		t.Skip("temp dir spelled with a character the plain-path rule refuses")
	}
	explicit := filepath.Join(dir, "mine.json")
	rdWriteFile(t, explicit, `{"patterns": ["AKIA[0-9A-Z]{16}"]}`)

	t.Setenv(redactpkg.RdCustomEnv, "  "+explicit+"  ")
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Source != explicit || st.Duplicates != 1 {
		t.Fatalf("env var: why=%q st=%+v", why, st)
	}
	t.Setenv(redactpkg.RdCustomEnv, `"`+explicit+`"`)
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Source != explicit {
		t.Fatalf("quoted env var: why=%q st=%+v", why, st)
	}
	t.Setenv(redactpkg.RdCustomEnv, `""`)
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Source != filepath.Join(claude, "token-optimizer", "redact-patterns.json") {
		t.Fatalf("empty quoted env var is the default: why=%q st=%+v", why, st)
	}
	// ~ and environment variables are expanded as ntpath does; pathlib's
	// spelling (one backslash, no "." parts) is the source.
	t.Setenv("RD_PATTERNS_DIR", dir)
	t.Setenv("USERPROFILE", dir)
	for _, spelled := range []string{`%RD_PATTERNS_DIR%\mine.json`, `${RD_PATTERNS_DIR}/mine.json`,
		`$RD_PATTERNS_DIR\.\mine.json`, `~\mine.json`, `~/mine.json`, strings.ReplaceAll(explicit, `\`, `/`)} {
		t.Setenv(redactpkg.RdCustomEnv, spelled)
		if st, why := redactpkg.RdCustomLoad(); why != "" || st.Source != explicit {
			t.Errorf("env %q: why=%q st=%+v, want source %q", spelled, why, st, explicit)
		}
	}
	t.Setenv("USERPROFILE", home)
	for bad, wantWhy := range map[string]string{
		`relative.json`:    redactpkg.RdWhyCustomFailed, // not absolute
		`\rooted.json`:     redactpkg.RdWhyCustomFailed,
		`C:rel.json`:       redactpkg.RdWhyCustomFailed,
		`%RD_UNSET_VAR%\x`: redactpkg.RdWhyCustomFailed, // left as written: relative
		`~\x.json`:         redactpkg.RdWhyCustomFailed, // missing explicit file
		explicit + `x`:     redactpkg.RdWhyCustomFailed,
		`C:\a\..\b.json`:   redactpkg.RdWhyCustom, // ".." not followed
		`~other\x.json`:    redactpkg.RdWhyCustom, // ~user not followed
		`\\server\share\x`: redactpkg.RdWhyCustom, // UNC not followed
		`C:\a\b.json.`:     redactpkg.RdWhyCustom, // trailing dot
		`%=C:%\x`:          redactpkg.RdWhyCustom,
	} {
		t.Setenv(redactpkg.RdCustomEnv, bad)
		if _, why := redactpkg.RdCustomLoad(); why != wantWhy {
			t.Errorf("env %q: why = %q, want %q", bad, why, wantWhy)
		}
	}

	t.Setenv(redactpkg.RdCustomEnv, "")
	settings, _ := json.Marshal(map[string]any{"env": map[string]any{redactpkg.RdCustomEnv: explicit}})
	rdWriteFile(t, filepath.Join(claude, "settings.json"), string(settings))
	if st, why := redactpkg.RdCustomLoad(); why != "" || st.Source != explicit {
		t.Fatalf("settings env block: why=%q st=%+v", why, st)
	}
	for body, wantWhy := range map[string]string{
		`{"env": {"` + redactpkg.RdCustomEnv + `": 5}}`:    redactpkg.RdWhyCustom, // str(5): not followed
		`{"env": {"` + redactpkg.RdCustomEnv + `": null}}`: "",
		`{"env": {"` + redactpkg.RdCustomEnv + `": ""}}`:   "",
		`{"env": []}`:                    "",
		`[]`:                             "",
		`not json`:                       "",
		"\ufeff" + `{"env": {"X": "1"}}`: "", // json.load rejects the BOM: no value
		`{"env": {"` + redactpkg.RdCustomEnv + `": "a\ud800"}}`: redactpkg.RdWhyCustom, // lone surrogate: not followed
	} {
		rdWriteFile(t, filepath.Join(claude, "settings.json"), body)
		if st, why := redactpkg.RdCustomLoad(); why != wantWhy || (why == "" && st.Source != filepath.Join(claude, "token-optimizer", "redact-patterns.json")) {
			t.Errorf("settings %q: why=%q st=%+v, want why %q", body, why, st, wantWhy)
		}
	}
}

// TestRdClaudeConfigDir: a CLAUDE_CONFIG_DIR install uses the resolved
// directory (any spelling, "~" expanded); a value that is set but not usable
// keeps redaction closed.
func TestRdClaudeConfigDir(t *testing.T) {
	home := rdIsolateHome(t)
	cfg := platform.ResolveLoose(t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if got, why := redactpkg.RdClaudeHome(); why != "" || got != cfg {
		t.Errorf("plain directory: home=%q why=%q", got, why)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", strings.ToLower(cfg))
	if got, why := redactpkg.RdClaudeHome(); why != "" || got != cfg {
		t.Errorf("differently cased spelling: home=%q why=%q, want %q", got, why, cfg)
	}
	if err := os.Mkdir(filepath.Join(home, "cfg"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", `~\cfg`)
	if got, why := redactpkg.RdClaudeHome(); why != "" || got != filepath.Join(platform.ResolveLoose(home), "cfg") {
		t.Errorf(`"~\cfg": home=%q why=%q`, got, why)
	}
	for _, bad := range []string{filepath.Join(cfg, "missing"), "relative", "~\\x", "  "} {
		t.Setenv("CLAUDE_CONFIG_DIR", bad)
		_, why := redactpkg.RdClaudeHome()
		if bad == "  " {
			if why != "" {
				t.Errorf("blank CLAUDE_CONFIG_DIR is unset: why=%q", why)
			}
			continue
		}
		if why != redactpkg.RdWhyHome {
			t.Errorf("CLAUDE_CONFIG_DIR %q: why = %q, want %q", bad, why, redactpkg.RdWhyHome)
		}
	}
	// Patterns and the status file live under the configured directory.
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	rdSeedPatterns(t, cfg, `{"patterns": ["ABC-[0-9]{5}"]}`, `{"1": null}`)
	st, why := redactpkg.RdCustomLoad()
	if why != "" || len(st.Patterns) != 1 || st.Dir != filepath.Join(cfg, "token-optimizer") {
		t.Fatalf("patterns under CLAUDE_CONFIG_DIR: why=%q st=%+v", why, st)
	}
	if out, ok := redactpkg.RedactCredentials("see ABC-12345", false); !ok || out != "see [CREDENTIAL REDACTED: custom pattern]" {
		t.Errorf("redact = %q %v", out, ok)
	}
}
