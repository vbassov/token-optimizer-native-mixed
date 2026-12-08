package main

import (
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
