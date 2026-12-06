package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Tests of the Python-free hook front door (fd_*.go). They reuse fakePlugin
// from hook_test.go: a plugin root with hooks/run.py, the manifests and a clean
// home. Windows only, like the front door.

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFdConsentBackfill(t *testing.T) {
	onlyWindows(t)
	root, home := fakePlugin(t)
	cfg := filepath.Join(home, ".claude", "token-optimizer", "config.json")
	write(t, cfg, `{"v5_welcome_shown": true, "x": [1, 2.5], "é": "ü"}`)
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("kind = %v, want fast", got)
	}
	// json.dump(config, indent=2) in text mode on Windows: CRLF, ASCII escapes,
	// the new key last, no trailing newline.
	want := "{\r\n  \"v5_welcome_shown\": true,\r\n  \"x\": [\r\n    1,\r\n    2.5\r\n  ],\r\n" +
		"  \"\\u00e9\": \"\\u00fc\",\r\n  \"enterprise_consent_shown\": true\r\n}"
	if got := readFile(t, cfg); got != want {
		t.Fatalf("config.json =\n%q\nwant\n%q", got, want)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg), "tmp*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp file left behind: %v", leftovers)
	}
}

func TestFdConsentOptOutIsNotRewritten(t *testing.T) {
	onlyWindows(t)
	root, home := fakePlugin(t)
	cfg := filepath.Join(home, ".claude", "token-optimizer", "config.json")
	const body = `{"enterprise_consent_shown": false, "v5_welcome_shown": true}`
	write(t, cfg, body)
	if got := plan(root, "hooks/probe_runner.py").kind; got != planExit {
		t.Fatalf("kind = %v, want exit", got)
	}
	if got := readFile(t, cfg); got != body {
		t.Fatalf("opt-out config rewritten: %q", got)
	}
}

func TestFdClaudeConfigDirTilde(t *testing.T) {
	onlyWindows(t)
	root, home := fakePlugin(t)
	other := filepath.Join(home, "cfg")
	if err := os.MkdirAll(filepath.Join(other, "token-optimizer"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(other, "token-optimizer", "config.json"),
		`{"enterprise_consent_shown": false, "v5_welcome_shown": false}`)
	t.Setenv("CLAUDE_CONFIG_DIR", "~/cfg")
	if got := plan(root, "hooks/probe_runner.py").kind; got != planExit {
		t.Fatalf("~ override ignored: kind = %v", got)
	}
	// An unusable override falls back to ~/.claude (no config there: allowed).
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "missing"))
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("missing override: kind = %v", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "relative")
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("relative override: kind = %v", got)
	}
}

func TestFdExpandUser(t *testing.T) {
	t.Setenv("USERPROFILE", `C:\Users\me`)
	t.Setenv("USERNAME", "me")
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"plain", "plain", true},
		{`~`, `C:\Users\me`, true},
		{`~/x/y`, `C:\Users\me\x\y`, true},
		{`~\x`, `C:\Users\me\x`, true},
		{`~me/x`, `C:\Users\me\x`, true},
		{`~you/x`, `C:\Users\you\x`, true},
	}
	for _, c := range cases {
		got, ok := fdExpandUser(c.in)
		if runtimeIsWindows() && (got != c.want || ok != c.ok) {
			t.Errorf("fdExpandUser(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
	t.Setenv("USERNAME", "someone-else")
	if _, ok := fdExpandUser("~you/x"); ok {
		t.Error("~user of a profile that is not a sibling must raise")
	}
}

func runtimeIsWindows() bool { return filepath.Separator == '\\' }

func TestFdCoworkStandDown(t *testing.T) {
	onlyWindows(t)
	root, home := fakePlugin(t)
	write(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"name": "token-optimizer-cowork"}`)
	// No standard install anywhere: the Cowork copy keeps running.
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("alone: kind = %v", got)
	}
	settings := filepath.Join(home, ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins": {"token-optimizer@mkt": true}}`)
	if got := plan(root, "hooks/probe_runner.py").kind; got != planExit {
		t.Fatalf("standard plugin enabled: kind = %v", got)
	}
	write(t, settings, `{"enabledPlugins": {"token-optimizer@mkt": false}}`)
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("standard plugin disabled: kind = %v", got)
	}
	// A script install's hook entries count (Windows paths use \\ in the JSON).
	write(t, settings, `{"hooks": {"Stop": [{"hooks": [{"command": "python C:\\x\\skills\\token-optimizer\\scripts\\measure.py"}]}]}}`)
	if got := plan(root, "hooks/probe_runner.py").kind; got != planExit {
		t.Fatalf("script-install hooks: kind = %v", got)
	}
	// A hosted VM never stands down.
	t.Setenv("CLAUDE_CODE_REMOTE", "true")
	if got := plan(root, "hooks/probe_runner.py").kind; got != planFast {
		t.Fatalf("remote host: kind = %v", got)
	}
}

func TestFdPyRepr(t *testing.T) {
	cases := map[string]string{
		"opencode":    `'opencode'`,
		"it's":        `"it's"`,
		`a"b'c`:       `'a"b\'c'`,
		"tab\there":   `'tab\there'`,
		"nl\n":        `'nl\n'`,
		"\x01":        `'\x01'`,
		"é":           `'é'`,
		"\u00a0":      `'\xa0'`,
		"\u200b":      `'\u200b'`,
		"\U0001F600":  "'\U0001F600'",
		"\U000e0001":  `'\U000e0001'`,
		`back\slash`:  `'back\\slash'`,
		"\x7f":        `'\x7f'`,
		"\u2028line":  `'\u2028line'`,
		"emoji\ufe0f": "'emoji\ufe0f'",
	}
	for in, want := range cases {
		if got := fdPyRepr(in); got != want {
			t.Errorf("fdPyRepr(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestFdSafeInterpreter(t *testing.T) {
	ok := []string{
		`C:\Program Files\Python312\python.exe`,
		`C:\Python313\python.exe`,
		`C:\Users\me\AppData\Local\Programs\Python\Python312\python.exe`,
		`C:\Users\me\AppData\Roaming\uv\python\cpython-3.15-windows-x86_64-none\pythonw.exe`,
		`C:\Users\me\scoop\apps\python312\current\python.exe`,
		`C:\Users\me\miniconda3\python.exe`,
		`C:\Users\me\AppData\Local\Microsoft\WindowsApps\python3.exe`,
		`C:\Windows\py.exe`,
	}
	for _, p := range ok {
		if !fdSafeInterpreter(p) {
			t.Errorf("%s should be accepted", p)
		}
	}
	bad := []string{
		`C:\evil\python.exe`,
		`C:\Python3-evil\python.exe`,
		`C:\Program Files\Python312\..\..\evil\python.exe`,
		`C:\Users\me\Downloads\python.exe`,
		`C:\Windows\System32\python.exe`,
		`python.exe`,
	}
	for _, p := range bad {
		if fdSafeInterpreter(p) {
			t.Errorf("%s should be rejected", p)
		}
	}
}

func TestFdRunHookNeverFails(t *testing.T) {
	onlyWindows(t)
	root, _ := fakePlugin(t)
	t.Setenv("PATH", "")
	t.Setenv("TOKEN_OPTIMIZER_PYTHON", "")
	for _, args := range [][]string{
		nil,
		{"--root"},
		{"--root", root},
		{"--root", root, "hooks/probe_runner.py", "a"},                    // fast plan, no interpreter anywhere
		{"--root", root, "hooks/nope.py"},                                 // missing target
		{"--root", root, "../x.py"},                                       // traversal
		{filepath.Join(root, "hooks", "run.py"), "hooks/probe_runner.py"}, // legacy form
		{filepath.Join(root, "missing", "run.py"), "hooks/probe_runner.py"},
	} {
		if code := runHook(args); code != 0 {
			t.Errorf("runHook(%q) = %d, want 0", args, code)
		}
	}
}

func TestFdRunHookRootOverridesStaleEnv(t *testing.T) {
	onlyWindows(t)
	root, _ := fakePlugin(t)
	t.Setenv("PATH", "")
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("TOIDX_HOOK_TRACE", trace)
	t.Setenv("CLAUDE_PLUGIN_ROOT", filepath.Join(root, "gone"))
	if code := runHook([]string{"--root", root, "hooks/probe_runner.py"}); code != 0 {
		t.Fatalf("code = %d", code)
	}
	if got := os.Getenv("CLAUDE_PLUGIN_ROOT"); !samePath(got, root) {
		t.Fatalf("CLAUDE_PLUGIN_ROOT = %q, want the live root", got)
	}
	if got := strings.TrimSpace(readFile(t, trace)); got != "fast" {
		t.Fatalf("trace = %q", got)
	}
}

func TestFdKickBootstrapThrottle(t *testing.T) {
	onlyWindows(t)
	root, _ := fakePlugin(t)
	binDir := filepath.Join(root, "native", "bin")
	var calls [][]string
	old := fdSpawn
	fdSpawn = func(argv, env []string, cwd string) bool { calls = append(calls, argv); return true }
	defer func() { fdSpawn = old }()

	sysRoot := t.TempDir()
	t.Setenv("SystemRoot", sysRoot)
	// No script: nothing starts.
	fdKickBootstrap(root, binDir)
	write(t, filepath.Join(root, "hooks", "toidx-bootstrap.ps1"), "")
	// No powershell.exe: nothing starts and nothing is throttled.
	fdKickBootstrap(root, binDir)
	if len(calls) != 0 {
		t.Fatalf("spawned without a script or a shell: %v", calls)
	}
	psDir := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0")
	if err := os.MkdirAll(psDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(psDir, "powershell.exe"), "MZ")
	fdKickBootstrap(root, binDir)
	fdKickBootstrap(root, binDir) // inside the throttle window
	if len(calls) != 1 {
		t.Fatalf("spawn count = %d, want 1", len(calls))
	}
	argv := strings.Join(calls[0], " ")
	for _, want := range []string{"-NoProfile", "-ExecutionPolicy Bypass", "-WindowStyle Hidden", "toidx-bootstrap.ps1", "-Root " + root} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv %q lacks %q", argv, want)
		}
	}
	old2 := time.Now().Add(-2 * fdBootstrapThrottle)
	if err := os.Chtimes(filepath.Join(binDir, ".bootstrap-attempt"), old2, old2); err != nil {
		t.Fatal(err)
	}
	fdKickBootstrap(root, binDir)
	if len(calls) != 2 {
		t.Fatalf("spawn count after the window = %d, want 2", len(calls))
	}
}
