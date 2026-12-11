//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// settings.json strings that run this install's binary from its 6.0.x folder
// (legacyBinDirRel, under the current or former name, either separator) are
// re-pointed to pluginExeRel; another folder's binary and the user's own lines
// stay as they are; a second run writes nothing.
func TestSsHealExeLayoutRepointsThisInstall(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	root := c.plan.root
	if err := os.MkdirAll(filepath.Join(root, rpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	realRoot, ok := resolveExisting(root)
	if !ok {
		t.Fatal("temp root does not resolve")
	}
	fwd := strings.ReplaceAll(realRoot, `\`, "/")
	other := strings.ReplaceAll(filepath.Join(t.TempDir(), "elsewhere"), `\`, "/")
	oldExe := fwd + "/" + legacyExeRel
	oldNamed := fwd + "/" + legacyBinDirRel + "/" + LegacyBinName + ".exe"
	oldBack := strings.ReplaceAll(realRoot+`\`+filepath.FromSlash(legacyExeRel), `\`, `\\`)
	compact := "[ -r " + oldExe + " ] || exit 0; " + oldExe + " compact-capture --trigger auto"
	body := `{
  "hooks": {
    "PreCompact": [{"hooks": [{"type": "command", "command": ` + jsonQuote(compact) + `}]}],
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": ` + jsonQuote(`"`+oldNamed+`" hook --root "`+fwd+`" user-prompt-submit; exit 0`) + `}]}],
    "Stop": [{"hooks": [
      {"type": "command", "command": ` + jsonQuote(other+"/"+legacyExeRel+" compact-capture --trigger stop") + `},
      {"type": "command", "command": "echo mine"}
    ]}]
  },
  "permissions": {"allow": ["Bash(` + oldBack + ` expand:*)"]}
}
`
	snWrite(t, settings, body)

	if n := ssHealExeLayout(c); n != 4 {
		t.Fatalf("re-pointed %d paths, want 4", n)
	}
	got, _ := snRead(t, settings)
	newExe := fwd + "/" + pluginExeRel
	for _, want := range []string{
		jsonQuoteInner("[ -r " + newExe + " ] || exit 0; " + newExe + " compact-capture --trigger auto"),
		jsonQuoteInner(`"` + newExe + `" hook --root "` + fwd + `" user-prompt-submit; exit 0`),
		strings.ReplaceAll(realRoot+`\`+filepath.FromSlash(pluginExeRel), `\`, `\\`) + " expand:*",
		other + "/" + legacyExeRel + " compact-capture --trigger stop",
		"echo mine",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("settings.json lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, fwd+"/"+legacyBinDirRel) || strings.Contains(got, oldBack) {
		t.Errorf("a path of this install still names the former folder:\n%s", got)
	}

	if n := ssHealExeLayout(c); n != 0 {
		t.Errorf("second run re-pointed %d paths", n)
	}
	if again, _ := snRead(t, settings); again != got {
		t.Errorf("second run rewrote settings.json:\n%s", again)
	}
}

// No settings.json string names the former folder: nothing is written.
func TestSsHealExeLayoutLeavesCleanSettings(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	if err := os.MkdirAll(filepath.Join(c.plan.root, rpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	const body = `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "echo mine"}]}]}}`
	snWrite(t, settings, body)
	if n := ssHealExeLayout(c); n != 0 {
		t.Fatalf("re-pointed %d paths", n)
	}
	if got, _ := snRead(t, settings); got != body {
		t.Fatalf("settings.json rewritten:\n%s", got)
	}
}
