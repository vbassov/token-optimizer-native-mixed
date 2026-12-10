//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// The script-install hook heal replaces a front-door verb line that names a
// previous root, and leaves one that names the current root alone.
func TestSsHSetReplacesVerbLineOfPreviousRoot(t *testing.T) {
	const tmpl = `\"${CLAUDE_PLUGIN_ROOT}/native/bin/tokopt.exe\" hook --root \"${CLAUDE_PLUGIN_ROOT}\" user-prompt-submit`
	line := func(root string) string {
		return `"` + root + `/native/bin/tokopt.exe" hook --root "` + root + `" user-prompt-submit`
	}
	settingsWith := func(cmd string) string {
		return `{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": ` +
			jsonQuote(cmd) + `}]}]}}`
	}

	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	root := filepath.Join(c.env.claudeDir, "token-optimizer")
	rootSlash := strings.ReplaceAll(root, `\`, "/")
	snWrite(t, filepath.Join(root, "hooks", "hooks.json"),
		`{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "`+tmpl+`"}]}]}}`)

	// a previous root: replaced by the current one
	snWrite(t, settings, settingsWith(line("C:/old/plugin")))
	if res := ssHSetSetupAllHooks(c); res.failed || res.added != 1 {
		t.Fatalf("previous root: got %+v, want one replacement", res)
	}
	got, _ := snRead(t, settings)
	if strings.Contains(got, "C:/old/plugin") || !strings.Contains(got, jsonQuoteInner(line(rootSlash))) {
		t.Fatalf("verb line not re-pointed:\n%s", got)
	}
	if n := strings.Count(got, "user-prompt-submit"); n != 1 {
		t.Fatalf("want one UserPromptSubmit line, got %d:\n%s", n, got)
	}

	// the current root: nothing to do
	before := got
	if res := ssHSetSetupAllHooks(c); res.failed || res.added != 0 {
		t.Fatalf("current root: got %+v, want no change", res)
	}
	if after, _ := snRead(t, settings); after != before {
		t.Fatalf("settings.json rewritten for a current line:\n%s", after)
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
