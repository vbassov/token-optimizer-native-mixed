package settings

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// The script-install hook heal replaces a front-door verb line that names a
// previous root, or the current root with the binary in its 6.0.x folder, and
// leaves one that names the current root and folder alone.
func TestSsHSetReplacesVerbLineOfPreviousRoot(t *testing.T) {
	const tmpl = `\"${CLAUDE_PLUGIN_ROOT}/` + platform.PluginExeRel + `\" hook --root \"${CLAUDE_PLUGIN_ROOT}\" user-prompt-submit`
	lineIn := func(root, exeRel string) string {
		return `"` + root + `/` + exeRel + `" hook --root "` + root + `" user-prompt-submit`
	}
	line := func(root string) string { return lineIn(root, platform.PluginExeRel) }
	settingsWith := func(cmd string) string {
		return `{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": ` +
			jsonQuote(cmd) + `}]}]}}`
	}

	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	root := filepath.Join(c.Env.ClaudeDir, "token-optimizer")
	rootSlash := strings.ReplaceAll(root, `\`, "/")
	testkit.WriteFile(t, filepath.Join(root, "hooks", "hooks.json"),
		`{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "`+tmpl+`"}]}]}}`)

	// a previous root: replaced by the current one
	testkit.WriteFile(t, settings, settingsWith(line("C:/old/plugin")))
	if res := SsHSetSetupAllHooks(c); res.Failed || res.Added != 1 {
		t.Fatalf("previous root: got %+v, want one replacement", res)
	}
	got, _ := testkit.ReadFile(t, settings)
	if strings.Contains(got, "C:/old/plugin") || !strings.Contains(got, jsonQuoteInner(line(rootSlash))) {
		t.Fatalf("verb line not re-pointed:\n%s", got)
	}
	if n := strings.Count(got, "user-prompt-submit"); n != 1 {
		t.Fatalf("want one UserPromptSubmit line, got %d:\n%s", n, got)
	}

	// the current root: nothing to do
	before := got
	if res := SsHSetSetupAllHooks(c); res.Failed || res.Added != 0 {
		t.Fatalf("current root: got %+v, want no change", res)
	}
	if after, _ := testkit.ReadFile(t, settings); after != before {
		t.Fatalf("settings.json rewritten for a current line:\n%s", after)
	}

	// the current root, the binary's 6.0.x folder: re-pointed
	testkit.WriteFile(t, settings, settingsWith(lineIn(rootSlash, platform.LegacyExeRel)))
	if res := SsHSetSetupAllHooks(c); res.Failed || res.Added != 1 {
		t.Fatalf("former folder: got %+v, want one replacement", res)
	}
	got, _ = testkit.ReadFile(t, settings)
	if strings.Contains(got, platform.LegacyBinDirRel) || !strings.Contains(got, jsonQuoteInner(line(rootSlash))) {
		t.Fatalf("former folder not re-pointed:\n%s", got)
	}
}

// An exec-form hooks.json line ("command" plus "args") is copied into
// settings.json as the shell line it spells, root resolved and no "args" left
// with a placeholder in it; the next heal finds it present.
func TestSsHSetCopiesExecFormAsLine(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	root := filepath.Join(c.Env.ClaudeDir, "token-optimizer")
	rootSlash := strings.ReplaceAll(root, `\`, "/")
	testkit.WriteFile(t, filepath.Join(root, "hooks", "hooks.json"),
		`{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/`+
			platform.PluginExeRel+`", "args": ["hook", "--root", "${CLAUDE_PLUGIN_ROOT}", "user-prompt-submit"], "timeout": 20}]}]}}`)
	testkit.WriteFile(t, settings, `{"hooks": {}}`)
	if res := SsHSetSetupAllHooks(c); res.Failed || res.Added != 1 {
		t.Fatalf("got %+v, want one hook added", res)
	}
	got, _ := testkit.ReadFile(t, settings)
	want := `"` + rootSlash + `/` + platform.PluginExeRel + `" hook --root "` + rootSlash + `" user-prompt-submit`
	if !strings.Contains(got, jsonQuoteInner(want)) || strings.Contains(got, `"args"`) || strings.Contains(got, "${") ||
		!strings.Contains(got, `"timeout"`) {
		t.Fatalf("exec-form line not copied as a resolved shell line:\n%s", got)
	}
	if res := SsHSetSetupAllHooks(c); res.Failed || res.Added != 0 {
		t.Fatalf("second heal: got %+v, want no change", res)
	}
}

// jsonQuote is s as a JSON string literal.
func jsonQuote(s string) string {
	return `"` + jsonQuoteInner(s) + `"`
}

// jsonQuoteInner is s escaped for the inside of a JSON string literal.
func jsonQuoteInner(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
}
