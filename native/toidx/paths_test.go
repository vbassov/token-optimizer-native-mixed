package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// expandUserEnv against ntpath.expanduser (CPython 3.12; the expected values
// were produced by it). ok=false is where ntpath returns the path unchanged.
func TestExpandUserMatchesNtpath(t *testing.T) {
	bob := map[string]string{"USERPROFILE": `C:\Users\bob`}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		p    string
		env  map[string]string
		want string // "" = cannot be expanded
	}{
		{`x`, bob, `x`},
		{`~`, bob, `C:\Users\bob`},
		{`~/a\b`, bob, `C:\Users\bob/a\b`},
		{`~bob\x`, with("USERPROFILE", `C:\Users\bob`, "USERNAME", "bob"), `C:\Users\bob\x`},
		{`~amy\x`, with("USERPROFILE", `C:\Users\bob`, "USERNAME", "bob"), `C:\Users\amy\x`},
		{`~amy`, with("USERPROFILE", `C:\Users\bob`, "USERNAME", "carl"), ""},
		{`~amy`, bob, ""},
		{`~\x`, with("HOMEDRIVE", "C:", "HOMEPATH", `\Users\bob`), `C:\Users\bob\x`},
		{`~\x`, with("HOMEDRIVE", "C:", "HOMEPATH", `Users\bob`), `C:Users\bob\x`},
		{`~\x`, with("HOMEDRIVE", `\\srv\share`, "HOMEPATH", `bob`), `\\srv\share\bob\x`},
		{`~\x`, with("HOMEPATH", `\Users\bob`), `\Users\bob\x`},
		{`~\x`, with(), ""},
		{`~\x`, with("USERPROFILE", ""), `\x`},
		{`~amy`, with("USERPROFILE", `\\srv\share\bob`, "USERNAME", "bob"), `\\srv\share\amy`},
		{`~amy`, with("USERPROFILE", `C:\bob`, "USERNAME", "bob"), `C:\amy`},
		{`~amy`, with("USERPROFILE", `C:\Users\bob\`, "USERNAME", ""), `C:\Users\bob\amy`},
		{`~amy`, with("USERPROFILE", `C:\Users\bob\`, "USERNAME", "bob"), ""},
		{`~`, with("USERPROFILE", `~odd`), ""},
	}
	for _, c := range cases {
		getenv := func(k string) (string, bool) { v, ok := c.env[k]; return v, ok }
		got, ok := expandUserEnv(c.p, getenv)
		if (c.want == "") != !ok || got != c.want {
			t.Errorf("expandUser(%q) env %v = %q, %v; want %q", c.p, c.env, got, ok, c.want)
		}
	}
}

// pathsIsolate points the profile folder at a temp dir and clears the
// variables the rules read.
func pathsIsolate(t *testing.T) string {
	t.Helper()
	home := resolveLoose(t.TempDir()) // CI temp paths use 8.3 names
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	return home
}

// CLAUDE_CONFIG_DIR has one rule for every reader (paths.go): "~" expanded,
// then an absolute, existing directory, used resolved; anything else is not
// used. Before, the redaction reader refused "~" and withheld its writes
// while the other hooks used the expanded folder.
func TestClaudeConfigDirRule(t *testing.T) {
	home := pathsIsolate(t)
	cfg := filepath.Join(home, "cfg")
	if err := os.Mkdir(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		raw  string
		want string
		err  error
	}{
		{"", "", nil},
		{"   ", "", nil},
		{cfg, cfg, nil},
		{"  " + cfg + "  ", cfg, nil},
		{`~\cfg`, cfg, nil},
		{`~/cfg`, cfg, nil},
		{`~`, home, nil},
		{`~\missing`, "", errConfigDirRejected},
		{filepath.Join(cfg, "missing"), "", errConfigDirRejected},
		{"relative", "", errConfigDirRejected},
	}
	for _, c := range cases {
		t.Setenv("CLAUDE_CONFIG_DIR", c.raw)
		got, err := claudeConfigDir()
		if got != c.want || !errors.Is(err, c.err) {
			t.Errorf("CLAUDE_CONFIG_DIR=%q: %q, %v; want %q, %v", c.raw, got, err, c.want, c.err)
		}
		// claudeHome and the redaction reader agree with it.
		ch, ok := claudeHome()
		rd, why := rdClaudeHome()
		switch {
		case c.err != nil:
			if !ok || ch != filepath.Join(home, ".claude") {
				t.Errorf("CLAUDE_CONFIG_DIR=%q: claudeHome = %q, %v; want the fallback", c.raw, ch, ok)
			}
			if why != rdWhyHome {
				t.Errorf("CLAUDE_CONFIG_DIR=%q: redaction why = %q, want %q (fail closed)", c.raw, why, rdWhyHome)
			}
		case c.want != "":
			if ch != c.want || rd != c.want || why != "" {
				t.Errorf("CLAUDE_CONFIG_DIR=%q: claudeHome %q, redaction %q (%q); want %q", c.raw, ch, rd, why, c.want)
			}
		default:
			if ch != filepath.Join(home, ".claude") || rd != ch || why != "" {
				t.Errorf("CLAUDE_CONFIG_DIR=%q: claudeHome %q, redaction %q (%q)", c.raw, ch, rd, why)
			}
		}
	}

	// No profile folder: "~" cannot be expanded.
	t.Setenv("USERPROFILE", "")
	os.Unsetenv("USERPROFILE")
	os.Unsetenv("HOMEPATH")
	t.Setenv("CLAUDE_CONFIG_DIR", `~\cfg`)
	if _, err := claudeConfigDir(); !errors.Is(err, errConfigDirUnexpandable) {
		t.Errorf("no profile folder: err = %v, want errConfigDirUnexpandable", err)
	}
	if p, raised := fdSettingsPath(); !raised || p != "" {
		t.Errorf("fdSettingsPath without a profile folder = %q, %v; want raised", p, raised)
	}
}
