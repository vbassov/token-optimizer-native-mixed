package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Once measure.py is gone the hooks name toidx, need no interpreter, and are
// recognised again by status and uninstall.
func TestHwCompactCommandsWithoutPython(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, rpScriptsDirRel), 0o777); err != nil {
		t.Fatal(err)
	}
	c := &ssCtx{plan: hookPlan{root: root}} // interp is empty: no Python found
	commands := mcCompactCommands(c)
	if len(commands) != len(mcCompactEvents) {
		t.Fatalf("got %d commands", len(commands))
	}
	for _, cmd := range commands {
		if strings.Contains(cmd, "python") || strings.Contains(cmd, "measure.py") {
			t.Errorf("command names Python: %q", cmd)
		}
		if !mcIsToidxCompact(root, cmd) || !mcIsToidxCompact(root, cmd+" --new-session-only") {
			t.Errorf("command not recognised: %q", cmd)
		}
	}
	if mcIsToidxCompact(root, "echo compact-restore") {
		t.Error("a user's command is claimed")
	}
}

// A line written under the former binary name is still ours to remove; the
// same line pointing into another folder is not.
func TestHwCompactRecognisesFormerBinaryName(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "native", "bin", "tokopt.exe")
	if err := os.MkdirAll(filepath.Dir(exe), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range mcToidxCompactCommands(root) {
		old := strings.ReplaceAll(cmd, "/tokopt.exe", "/toidx.exe")
		if old == cmd || !mcIsToidxCompact(root, old) {
			t.Errorf("former line not recognised: %q", old)
		}
		if mcIsToidxCompact(root, strings.ReplaceAll(old, "/native/bin/", "/other/native/bin/")) {
			t.Errorf("another folder's line is claimed: %q", old)
		}
	}
}

// Every command hooks.json ships must be provably ours without the Python
// module, or the healer would leave copies of it in settings.json.
func TestHwShippedContextsCoverHooksJSON(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	parsed, ok := ssHHealParseContexts(rpShippedHookContextsSrc, "SHIPPED_HOOK_CONTEXTS")
	if !ok {
		t.Fatal("embedded templates do not parse")
	}
	have := map[ssHHealCtx]bool{}
	for _, x := range ssHHealRenamed(parsed) {
		have[x] = true
	}
	for event, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if !have[ssHHealCtx{event: event, matcher: g.Matcher, typ: h.Type, cmd: h.Command}] {
					t.Errorf("%s %q not shipped: %s", event, g.Matcher, h.Command)
				}
			}
		}
	}
}
