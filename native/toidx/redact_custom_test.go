package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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
		if got := rdRedosLint(c.src); got != c.reject {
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
	rdCustomReset()
	return hash
}

// TestRdHandOffNotice: with measure.py gone a broken pattern file is told to
// the user once per file content, and the notice never carries file content.
func TestRdHandOffNotice(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	t.Cleanup(rdCustomReset)
	gone, shipped := t.TempDir(), t.TempDir()
	rdWriteFile(t, filepath.Join(shipped, rpScriptsDirRel, "measure.py"), "")
	say := func(root string) string {
		var b strings.Builder
		rdHandOffNotice(root, &b)
		return b.String()
	}

	rdSeedPatterns(t, claude, `{"patterns": ["MYCO-12345678"`, "")
	if got := say(shipped); got != "" {
		t.Errorf("measure.py ships: %q, want Python to tell it", got)
	}
	first := say(gone)
	if !strings.Contains(first, `"systemMessage"`) || !strings.Contains(first, "redaction is INACTIVE") {
		t.Fatalf("broken file: %q", first)
	}
	if strings.Contains(first, "12345678") {
		t.Errorf("the notice leaks the pattern file: %q", first)
	}
	if got := say(gone); got != "" {
		t.Errorf("same file again: %q", got)
	}
	rdSeedPatterns(t, claude, `{"patterns": {}}`, "")
	if got := say(gone); !strings.Contains(got, "redaction is INACTIVE") {
		t.Errorf("a changed broken file: %q", got)
	}
	rdSeedPatterns(t, claude, `{"patterns": []}`, "")
	if got := say(gone); got != "" {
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
	// writes nothing), and writeRedactStatus caches the verdicts in Python's
	// format before the status file.
	hash := rdSeedPatterns(t, claude, patterns, "")
	st, why := rdCustomLoad()
	if why != "" || len(st.patterns) != 3 || len(st.probed) != 3 {
		t.Fatalf("no probe cache: why=%q st=%+v", why, st)
	}
	cachePath := filepath.Join(claude, "token-optimizer", "redact-probe-cache.json")
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("loading must not write the probe cache: %v", err)
	}
	if customRedactionInPlay() || !ptRedactStatusSure() {
		t.Error("no probe cache: want native (!customRedactionInPlay, ptRedactStatusSure)")
	}
	var warn strings.Builder
	rdWarnOut = &warn
	t.Cleanup(func() { rdWarnOut = os.Stderr })
	probedAt := time.Date(2026, 11, 29, 10, 20, 30, 0, time.UTC)
	if !writeRedactStatus(probedAt) {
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
	if st, why := rdCustomLoad(); why != "" || st.probed != nil || len(st.patterns) != 3 {
		t.Errorf("after caching: why=%q st=%+v, want the cached verdicts used", why, st)
	}

	hash = rdSeedPatterns(t, claude, patterns, `{"1": null, "2": null, "5": null}`)
	st, why = rdCustomLoad()
	if why != "" {
		t.Fatalf("with probe cache: why = %q", why)
	}
	if len(st.patterns) != 3 || st.duplicates != 2 || st.sha != hash {
		t.Fatalf("patterns=%d duplicates=%d sha=%q, want 3, 2, %q", len(st.patterns), st.duplicates, st.sha, hash)
	}
	if got := st.patterns[0].label; got != "MyCo id" {
		t.Errorf("label = %q, want %q (brackets and control characters dropped)", got, "MyCo id")
	}
	for i, wantFlags := range []int{32, 32, 32 | reI} {
		if st.patterns[i].flags != wantFlags {
			t.Errorf("pattern %d flags = %d, want %d", i, st.patterns[i].flags, wantFlags)
		}
	}
	if !st.patterns[1].keep || st.patterns[0].keep {
		t.Error("keep group detection")
	}
	if customRedactionInPlay() || !ptRedactStatusSure() {
		t.Error("loaded natively: want !customRedactionInPlay and ptRedactStatusSure")
	}

	redact := func(in string) string {
		t.Helper()
		out, ok := redactCredentials(in, false)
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
	if !writeRedactStatus(now) {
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
		"redos lint":    {`"(x+x+)+y"`, "unsafe regex \u2014 " + rdLintNested},
		"invalid regex": {`"(unclosed"`, "invalid regex (missing ), unterminated subpattern)"},
		// pyre refuses the empty-body repeat; the lint rejects it either way.
		"pyre refuses, lint rejects": {`"(a|)+b"`, "unsafe regex \u2014 " + rdLintAlternation},
		"empty regex":                {`"  "`, "regex is missing or empty"},
		"too long":                   {`"` + strings.Repeat("a", 1001) + `"`, "regex longer than 1000 characters"},
		"ignore_case a string":       {`{"regex": "ABC-[0-9]{5}", "ignore_case": "yes"}`, "ignore_case must be true or false"},
		"a number":                   {`5`, `must be a string or an object with a "regex" key`},
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+c.entry+`, "MYCO-[0-9]{8}"]}`, `{}`)
		st, why := rdCustomLoad()
		if why != "" {
			t.Errorf("%s: why = %q, want a native rejection", name, why)
			continue
		}
		if st.rejected != 1 || len(st.errors) != 1 || st.errors[0] != "entry 1: "+c.msg || len(st.patterns) != 1 {
			t.Errorf("%s: rejected=%d errors=%q patterns=%d", name, st.rejected, st.errors, len(st.patterns))
		}
	}
	rdSeedPatterns(t, claude, `{"patterns": ["caf\u00e9-[0-9]{6}"]}`, `{}`)
	rdCustomReset()
	if out, ok := redactCredentials("id caf\u00e9-123456 end", false); !ok || strings.Contains(out, "123456") {
		t.Errorf("non-ASCII regex: %q %v", out, ok)
	}
	for name, c := range map[string]struct{ entry, text string }{
		"inline (?x)":     {`"(?x) ABC- [0-9]{5} # a comment"`, "id ABC-12345 end"},
		"\\B":             {`"\\BAB[0-9]{6}"`, "idAB123456 end"},
		"(?x) two branch": {`"(?x) ZZ- [0-9]{6} | QQ- [0-9]{6}"`, "id QQ-123456 end"},
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+c.entry+`]}`, `{}`)
		rdCustomReset()
		if out, ok := redactCredentials(c.text, false); !ok || strings.Contains(out, "12345") {
			t.Errorf("%s: %q %v", name, out, ok)
		}
	}
	for name, entry := range map[string]string{
		"inline (?a)":        `"(?a)ABC-[0-9]{5}"`,
		"unpaired surrogate": `{"regex": "ABC-[0-9]{5}", "label": "a\ud800"}`,
	} {
		rdSeedPatterns(t, claude, `{"patterns": [`+entry+`]}`, `{}`)
		if _, why := rdCustomLoad(); why != rdWhyCustom {
			t.Errorf("%s: why = %q, want %q", name, why, rdWhyCustom)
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
		if _, why := rdCustomLoad(); why != rdWhyCustomFailed {
			t.Errorf("%s: why = %q, want %q", name, why, rdWhyCustomFailed)
		}
		if !customRedactionInPlay() || ptRedactStatusSure() || writeRedactStatus(time.Now()) {
			t.Errorf("%s: a failed load must keep redaction off the native path", name)
		}
		if _, ok := redactCredentials("MYCO-12345678", false); ok {
			t.Errorf("%s: redactCredentials returned text for a failed load", name)
		}
	}
	// 201 entries: the first 200 are used, with an error line.
	rdSeedPatterns(t, claude, `{"patterns": [`+strings.TrimSuffix(strings.Repeat(`"ABC-[0-9]{5}",`, 201), ",")+`]}`, `{}`)
	if st, why := rdCustomLoad(); why != "" || len(st.patterns) != 1 || st.duplicates != 199 ||
		len(st.errors) != 1 || st.errors[0] != "201 patterns listed; only the first 200 are used" {
		t.Errorf("201 entries: why=%q st=%+v", why, st)
	}
	// A cached probe verdict that rejects the pattern.
	rdSeedPatterns(t, claude, `{"patterns": ["ABC-[0-9]{5}", "MYCO-[0-9]{8}"]}`, `{"1": "safety probe timed out"}`)
	if st, why := rdCustomLoad(); why != "" || st.rejected != 1 || len(st.patterns) != 1 ||
		st.errors[0] != "entry 1: safety probe timed out" {
		t.Errorf("probe rejection: why=%q st=%+v", why, st)
	}
	// A BOM and a duplicate-only file need no probe.
	rdSeedPatterns(t, claude, "\ufeff"+`{"patterns": ["AKIA[0-9A-Z]{16}"]}`, "")
	if st, why := rdCustomLoad(); why != "" || len(st.patterns) != 0 || st.duplicates != 1 {
		t.Errorf("BOM + built-in duplicate: why=%q st=%+v", why, st)
	}

	// Status file, stderr and probe cache of a load with a rejected entry.
	body := `{"patterns": ["a*", "MYCO-[0-9]{8}"]}`
	hash := rdSeedPatterns(t, claude, body, "")
	if err := os.Remove(filepath.Join(claude, "token-optimizer", "redact-probe-cache.json")); err != nil {
		t.Fatal(err)
	}
	var warn strings.Builder
	rdWarnOut = &warn
	t.Cleanup(func() { rdWarnOut = os.Stderr })
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if !writeRedactStatus(now) {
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
	st, why := rdCustomLoad()
	elapsed := time.Since(start)
	if why != "" {
		t.Fatalf("why = %q", why)
	}
	if elapsed > rdProbePassBudget*rdProbeMaxPasses+2*time.Second {
		t.Errorf("probe took %v, beyond its budget", elapsed)
	}
	if st.rejected != 1 || len(st.patterns) != 2 || st.errors[0] != "entry 2: "+rdProbeTimedOut {
		t.Errorf("rejected=%d patterns=%d errors=%q", st.rejected, len(st.patterns), st.errors)
	}
	// The verdicts are kept for the process: loading again does not re-probe.
	start = time.Now()
	if _, why := rdCustomLoad(); why != "" || time.Since(start) > time.Second {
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
		if runtime.GOOS != "windows" && strings.Contains(in, "rdx") {
			continue
		}
		got, ok := rdNtExpandVars(in)
		if !ok || got != want {
			t.Errorf("expandvars(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := rdNtExpandVars(`%=C:%\x`); ok {
		t.Error(`"=" names are not followed`)
	}
}

// TestRdCustomPathResolution: the env var, then the settings.json env block,
// then the default file; a quoted value loses one quote pair.
func TestRdCustomPathResolution(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path rules")
	}
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || strings.ContainsAny(dir, "$%") {
		t.Skip("temp dir spelled with a character the plain-path rule refuses")
	}
	explicit := filepath.Join(dir, "mine.json")
	rdWriteFile(t, explicit, `{"patterns": ["AKIA[0-9A-Z]{16}"]}`)

	t.Setenv(rdCustomEnv, "  "+explicit+"  ")
	if st, why := rdCustomLoad(); why != "" || st.source != explicit || st.duplicates != 1 {
		t.Fatalf("env var: why=%q st=%+v", why, st)
	}
	t.Setenv(rdCustomEnv, `"`+explicit+`"`)
	if st, why := rdCustomLoad(); why != "" || st.source != explicit {
		t.Fatalf("quoted env var: why=%q st=%+v", why, st)
	}
	t.Setenv(rdCustomEnv, `""`)
	if st, why := rdCustomLoad(); why != "" || st.source != filepath.Join(claude, "token-optimizer", "redact-patterns.json") {
		t.Fatalf("empty quoted env var is the default: why=%q st=%+v", why, st)
	}
	// ~ and environment variables are expanded as ntpath does; pathlib's
	// spelling (one backslash, no "." parts) is the source.
	t.Setenv("RD_PATTERNS_DIR", dir)
	t.Setenv("USERPROFILE", dir)
	for _, spelled := range []string{`%RD_PATTERNS_DIR%\mine.json`, `${RD_PATTERNS_DIR}/mine.json`,
		`$RD_PATTERNS_DIR\.\mine.json`, `~\mine.json`, `~/mine.json`, strings.ReplaceAll(explicit, `\`, `/`)} {
		t.Setenv(rdCustomEnv, spelled)
		if st, why := rdCustomLoad(); why != "" || st.source != explicit {
			t.Errorf("env %q: why=%q st=%+v, want source %q", spelled, why, st, explicit)
		}
	}
	t.Setenv("USERPROFILE", home)
	for bad, wantWhy := range map[string]string{
		`relative.json`:    rdWhyCustomFailed, // not absolute
		`\rooted.json`:     rdWhyCustomFailed,
		`C:rel.json`:       rdWhyCustomFailed,
		`%RD_UNSET_VAR%\x`: rdWhyCustomFailed, // left as written: relative
		`~\x.json`:         rdWhyCustomFailed, // missing explicit file
		explicit + `x`:     rdWhyCustomFailed,
		`C:\a\..\b.json`:   rdWhyCustom, // ".." not followed
		`~other\x.json`:    rdWhyCustom, // ~user not followed
		`\\server\share\x`: rdWhyCustom, // UNC not followed
		`C:\a\b.json.`:     rdWhyCustom, // trailing dot
		`%=C:%\x`:          rdWhyCustom,
	} {
		t.Setenv(rdCustomEnv, bad)
		if _, why := rdCustomLoad(); why != wantWhy {
			t.Errorf("env %q: why = %q, want %q", bad, why, wantWhy)
		}
	}

	t.Setenv(rdCustomEnv, "")
	settings, _ := json.Marshal(map[string]any{"env": map[string]any{rdCustomEnv: explicit}})
	rdWriteFile(t, filepath.Join(claude, "settings.json"), string(settings))
	if st, why := rdCustomLoad(); why != "" || st.source != explicit {
		t.Fatalf("settings env block: why=%q st=%+v", why, st)
	}
	for body, wantWhy := range map[string]string{
		`{"env": {"` + rdCustomEnv + `": 5}}`:         rdWhyCustom, // str(5): not followed
		`{"env": {"` + rdCustomEnv + `": null}}`:      "",
		`{"env": {"` + rdCustomEnv + `": ""}}`:        "",
		`{"env": []}`:                                 "",
		`[]`:                                          "",
		`not json`:                                    "",
		"\ufeff" + `{"env": {"X": "1"}}`:              "",          // json.load rejects the BOM: no value
		`{"env": {"` + rdCustomEnv + `": "a\ud800"}}`: rdWhyCustom, // lone surrogate: not followed
	} {
		rdWriteFile(t, filepath.Join(claude, "settings.json"), body)
		if st, why := rdCustomLoad(); why != wantWhy || (why == "" && st.source != filepath.Join(claude, "token-optimizer", "redact-patterns.json")) {
			t.Errorf("settings %q: why=%q st=%+v, want why %q", body, why, st, wantWhy)
		}
	}
}

// TestRdClaudeConfigDir: a CLAUDE_CONFIG_DIR install is native when Python
// resolves it silently to the same spelling, and hands off otherwise.
func TestRdClaudeConfigDir(t *testing.T) {
	rdIsolateHome(t)
	cfg, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if home, why := rdClaudeHome(); why != "" || home != cfg {
		t.Errorf("plain directory: home=%q why=%q", home, why)
	}
	if runtime.GOOS == "windows" {
		t.Setenv("CLAUDE_CONFIG_DIR", strings.ToLower(cfg))
		if strings.ToLower(cfg) != cfg {
			if _, why := rdClaudeHome(); why == "" {
				t.Error("a differently cased spelling prints differently in Python: want hand-off")
			}
		}
	}
	for _, bad := range []string{filepath.Join(cfg, "missing"), "relative", "~", "~\\x", "  "} {
		t.Setenv("CLAUDE_CONFIG_DIR", bad)
		_, why := rdClaudeHome()
		if bad == "  " {
			if why != "" {
				t.Errorf("blank CLAUDE_CONFIG_DIR is unset: why=%q", why)
			}
			continue
		}
		if why != rdWhyHome {
			t.Errorf("CLAUDE_CONFIG_DIR %q: why = %q, want %q", bad, why, rdWhyHome)
		}
	}
	// Patterns and the status file live under the configured directory.
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	rdSeedPatterns(t, cfg, `{"patterns": ["ABC-[0-9]{5}"]}`, `{"1": null}`)
	st, why := rdCustomLoad()
	if why != "" || len(st.patterns) != 1 || st.dir != filepath.Join(cfg, "token-optimizer") {
		t.Fatalf("patterns under CLAUDE_CONFIG_DIR: why=%q st=%+v", why, st)
	}
	if out, ok := redactCredentials("see ABC-12345", false); !ok || out != "see [CREDENTIAL REDACTED: custom pattern]" {
		t.Errorf("redact = %q %v", out, ok)
	}
}
