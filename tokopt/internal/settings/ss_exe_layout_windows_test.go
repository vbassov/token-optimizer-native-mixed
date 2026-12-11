package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// settings.json strings that run this install's binary from its 6.0.x folder
// (platform.LegacyBinDirRel, under the current or former name, either separator) are
// re-pointed to platform.PluginExeRel; another folder's binary and the user's own lines
// stay as they are; a second run writes nothing.
func TestSsHealExeLayoutRepointsThisInstall(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	root := c.Plan.Root
	if err := os.MkdirAll(filepath.Join(root, quality.RpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	realRoot, ok := platform.ResolveExisting(root)
	if !ok {
		t.Fatal("temp root does not resolve")
	}
	fwd := strings.ReplaceAll(realRoot, `\`, "/")
	other := strings.ReplaceAll(filepath.Join(t.TempDir(), "elsewhere"), `\`, "/")
	oldExe := fwd + "/" + platform.LegacyExeRel
	oldNamed := fwd + "/" + platform.LegacyBinDirRel + "/" + platform.LegacyBinName + ".exe"
	oldBack := strings.ReplaceAll(realRoot+`\`+filepath.FromSlash(platform.LegacyExeRel), `\`, `\\`)
	compact := "[ -r " + oldExe + " ] || exit 0; " + oldExe + " compact-capture --trigger auto"
	body := `{
  "hooks": {
    "PreCompact": [{"hooks": [{"type": "command", "command": ` + jsonQuote(compact) + `}]}],
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": ` + jsonQuote(`"`+oldNamed+`" hook --root "`+fwd+`" user-prompt-submit; exit 0`) + `}]}],
    "Stop": [{"hooks": [
      {"type": "command", "command": ` + jsonQuote(other+"/"+platform.LegacyExeRel+" compact-capture --trigger stop") + `},
      {"type": "command", "command": "echo mine"}
    ]}]
  },
  "permissions": {"allow": ["Bash(` + oldBack + ` expand:*)"]}
}
`
	testkit.WriteFile(t, settings, body)

	if n := SsHealExeLayout(c); n != 4 {
		t.Fatalf("re-pointed %d paths, want 4", n)
	}
	got, _ := testkit.ReadFile(t, settings)
	newExe := fwd + "/" + platform.PluginExeRel
	for _, want := range []string{
		jsonQuoteInner("[ -r " + newExe + " ] || exit 0; " + newExe + " compact-capture --trigger auto"),
		jsonQuoteInner(`"` + newExe + `" hook --root "` + fwd + `" user-prompt-submit; exit 0`),
		strings.ReplaceAll(realRoot+`\`+filepath.FromSlash(platform.PluginExeRel), `\`, `\\`) + " expand:*",
		other + "/" + platform.LegacyExeRel + " compact-capture --trigger stop",
		"echo mine",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("settings.json lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, fwd+"/"+platform.LegacyBinDirRel) || strings.Contains(got, oldBack) {
		t.Errorf("a path of this install still names the former folder:\n%s", got)
	}

	if n := SsHealExeLayout(c); n != 0 {
		t.Errorf("second run re-pointed %d paths", n)
	}
	if again, _ := testkit.ReadFile(t, settings); again != got {
		t.Errorf("second run rewrote settings.json:\n%s", again)
	}
}

// A root with non-ASCII characters is found in settings.json whatever its
// case and separator (Windows paths), in a decoded string, not in JSON text
// that escapes those characters; another folder's binary stays; a second run
// writes nothing.
func TestSsHealExeLayoutNonASCIIAndCase(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "Jörg", "plugin"))
	root := c.Plan.Root
	if err := os.MkdirAll(filepath.Join(root, quality.RpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	realRoot, ok := platform.ResolveExisting(root)
	if !ok {
		t.Fatal("temp root does not resolve")
	}
	back := realRoot + `\` + filepath.FromSlash(platform.LegacyExeRel)
	upper := strings.ToUpper(realRoot) + `\` + strings.ToUpper(filepath.FromSlash(platform.LegacyBinDirRel)) + `\TOKOPT.EXE`
	fwd := strings.ReplaceAll(realRoot, `\`, "/") + "/" + platform.LegacyBinDirRel + "/" + platform.LegacyBinName + ".exe"
	other := filepath.Join(t.TempDir(), "Jörgen", "plugin") + `\` + filepath.FromSlash(platform.LegacyExeRel)
	settingsObj := map[string]any{
		"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{
			map[string]any{"type": "command", "command": `"` + back + `" hook stop`},
			map[string]any{"type": "command", "command": `"` + upper + `" hook stop`},
			map[string]any{"type": "command", "command": fwd + " hook stop"},
			map[string]any{"type": "command", "command": other + " hook stop"},
		}}}},
		"statusLine": map[string]any{"type": "command", "command": `"` + back + `" statusline`},
	}
	raw, err := json.Marshal(settingsObj) // keeps "ö" raw
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, settings, string(raw))

	if n := SsHealExeLayout(c); n != 4 {
		t.Fatalf("re-pointed %d paths, want 4", n)
	}
	got, _ := testkit.ReadFile(t, settings)
	var dec struct {
		Hooks struct {
			Stop []struct {
				Hooks []struct{ Command string }
			}
		}
		StatusLine struct{ Command string }
	}
	if err := json.Unmarshal([]byte(got), &dec); err != nil || len(dec.Hooks.Stop) != 1 || len(dec.Hooks.Stop[0].Hooks) != 4 {
		t.Fatalf("settings.json unreadable after the heal (%v):\n%s", err, got)
	}
	newRel := filepath.FromSlash(platform.PluginExeRel)
	cmds := dec.Hooks.Stop[0].Hooks
	for i, want := range []string{
		`"` + realRoot + `\` + newRel + `" hook stop`,
		`"` + strings.ToUpper(realRoot) + `\` + newRel + `" hook stop`,
		strings.ReplaceAll(realRoot, `\`, "/") + "/" + platform.PluginExeRel + " hook stop",
		other + " hook stop",
	} {
		if cmds[i].Command != want {
			t.Errorf("hook %d = %q, want %q", i, cmds[i].Command, want)
		}
	}
	if want := `"` + realRoot + `\` + newRel + `" statusline`; dec.StatusLine.Command != want {
		t.Errorf("statusLine = %q, want %q", dec.StatusLine.Command, want)
	}

	if n := SsHealExeLayout(c); n != 0 {
		t.Errorf("second run re-pointed %d paths", n)
	}
	if again, _ := testkit.ReadFile(t, settings); again != got {
		t.Errorf("second run rewrote settings.json:\n%s", again)
	}
}

// Roots where one is a prefix of the other both match, in any case and either
// separator, and a path that only shares a root's leading characters ("C:\px")
// is left alone.
func TestSsExeLayoutRewriteStrLongestRoot(t *testing.T) {
	pats := ssExeLayoutPats([]string{`C:\p`, `C:\p\inner`})
	old := `\` + filepath.FromSlash(platform.LegacyExeRel)
	newRel := `\` + filepath.FromSlash(platform.PluginExeRel)
	in := `C:\p\inner` + old + ` & c:/P` + strings.ReplaceAll(old, `\`, "/") + ` & C:\px` + old
	want := `C:\p\inner` + newRel + ` & c:/P/` + platform.PluginExeRel + ` & C:\px` + old
	got, n := ssExeLayoutRewriteStr(in, pats)
	if got != want || n != 2 {
		t.Errorf("got %q (%d), want %q (2)", got, n, want)
	}
}

// stale_paths moves a line naming an older version folder to this root in
// either spelling (forward slashes included), without cutting into the current
// root that an older one is a prefix of (6.0.1 vs 6.0.10); exe_layout then
// re-points the binary under it.
func TestSsStalePathsBothSpellingsThenExeLayout(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugins", "cache", "m", "token-optimizer", "6.0.10"))
	if err := os.MkdirAll(filepath.Join(c.Plan.Root, quality.RpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	realRoot, ok := platform.ResolveExisting(c.Plan.Root)
	if !ok {
		t.Fatal("temp root does not resolve")
	}
	staleBack := strings.TrimSuffix(realRoot, "6.0.10") + "6.0.1"
	staleFwd := strings.ReplaceAll(staleBack, `\`, "/")
	fwdRoot := strings.ReplaceAll(realRoot, `\`, "/")
	oldBack := `\` + filepath.FromSlash(platform.LegacyExeRel)
	cmds := []string{
		`"` + staleFwd + "/" + platform.LegacyExeRel + `" hook stop`,
		staleBack + oldBack + " hook stop",
		`"` + fwdRoot + "/" + platform.PluginExeRel + `" hook stop`,
	}
	var hooks []any
	for _, cmd := range cmds {
		hooks = append(hooks, map[string]any{"type": "command", "command": cmd})
	}
	raw, err := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": hooks}}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, settings, string(raw))
	read := func() []string {
		t.Helper()
		got, _ := testkit.ReadFile(t, settings)
		var dec struct {
			Hooks struct {
				Stop []struct{ Hooks []struct{ Command string } }
			}
		}
		if err := json.Unmarshal([]byte(got), &dec); err != nil || len(dec.Hooks.Stop) != 1 {
			t.Fatalf("settings.json unreadable (%v):\n%s", err, got)
		}
		var out []string
		for _, h := range dec.Hooks.Stop[0].Hooks {
			out = append(out, h.Command)
		}
		return out
	}
	check := func(stage string, want []string) {
		t.Helper()
		got := read()
		if len(got) != len(want) {
			t.Fatalf("%s: %d hooks, want %d", stage, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: hook %d = %q, want %q", stage, i, got[i], want[i])
			}
		}
	}

	if n := ssFixStaleSettingsPaths(c); n != 1 {
		t.Fatalf("stale_paths re-pointed %d roots, want 1", n)
	}
	check("stale_paths", []string{
		`"` + fwdRoot + "/" + platform.LegacyExeRel + `" hook stop`,
		realRoot + oldBack + " hook stop",
		cmds[2],
	})
	if n := ssFixStaleSettingsPaths(c); n != 0 {
		t.Errorf("second stale_paths run re-pointed %d roots", n)
	}
	if n := SsHealExeLayout(c); n != 2 {
		t.Fatalf("exe_layout re-pointed %d paths, want 2", n)
	}
	check("exe_layout", []string{
		`"` + fwdRoot + "/" + platform.PluginExeRel + `" hook stop`,
		realRoot + `\` + filepath.FromSlash(platform.PluginExeRel) + " hook stop",
		cmds[2],
	})
}

// No settings.json string names the former folder: nothing is written.
func TestSsHealExeLayoutLeavesCleanSettings(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	if err := os.MkdirAll(filepath.Join(c.Plan.Root, quality.RpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	const body = `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "echo mine"}]}]}}`
	testkit.WriteFile(t, settings, body)
	if n := SsHealExeLayout(c); n != 0 {
		t.Fatalf("re-pointed %d paths", n)
	}
	if got, _ := testkit.ReadFile(t, settings); got != body {
		t.Fatalf("settings.json rewritten:\n%s", got)
	}
}
