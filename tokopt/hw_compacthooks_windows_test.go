package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The hooks name the binary, need no interpreter, and are recognised again by
// status and uninstall.
func TestHwCompactCommandsWithoutPython(t *testing.T) {
	root := t.TempDir()
	commands := mcToidxCompactCommands(root)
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
		old := strings.ReplaceAll(cmd, "/tokopt.exe", "/"+LegacyBinName+".exe")
		if old == cmd || !mcIsToidxCompact(root, old) {
			t.Errorf("former line not recognised: %q", old)
		}
		if mcIsToidxCompact(root, strings.ReplaceAll(old, "/native/bin/", "/other/native/bin/")) {
			t.Errorf("another folder's line is claimed: %q", old)
		}
	}
}

// A SessionEnd line left by a script install is removed, never rewritten; the
// user's own line stays.
func TestHwFossilIsRemovedNotRewritten(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "plugin")
	snap := filepath.Join(dir, "snap")
	for _, d := range []string{filepath.Join(root, rpScriptsDirRel), snap} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	mp := filepath.ToSlash(filepath.Join(dir, "token-optimizer", rpScriptsDirRel, "measure.py"))
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionEnd": []any{
		map[string]any{"hooks": []any{
			map[string]any{"type": "command", "command": "python3 " + mp + " collect --quiet"},
			map[string]any{"type": "command", "command": "echo mine"},
		}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), data, 0o666); err != nil {
		t.Fatal(err)
	}
	c := &ssCtx{plan: hookPlan{root: root}, home: dir, snap: snap, env: &ptQEnv{
		claudeDir: dir,
		now:       time.Now(),
		lookup:    func(string) (string, bool) { return "", false },
	}}

	v, _ := ssReadSettingsChecked(c)
	settings, _ := v.(jsonObj)
	res := &ssHHealFossilResult{}
	out, changed := ssHHealApplyFossil(c, settings, res)
	got := jsonDumps(out, true, false)
	if !changed || res.removed != 1 {
		t.Fatalf("changed=%v removed=%d", changed, res.removed)
	}
	if strings.Contains(got, "measure.py") || !strings.Contains(got, "echo mine") {
		t.Errorf("settings = %s", got)
	}
}

// Every command hooks.json ships must be provably ours without the Python
// module, or the healer would leave copies of it in settings.json.
func TestHwShippedContextsCoverHooksJSON(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "hooks", "hooks.json"))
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
