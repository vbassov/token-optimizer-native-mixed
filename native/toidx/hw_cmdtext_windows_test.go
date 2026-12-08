package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHwCmdText(t *testing.T) {
	root := t.TempDir()
	scripts := filepath.Join(root, rpScriptsDirRel)
	if err := os.MkdirAll(scripts, 0o777); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(scripts, "measure.py")
	if err := os.WriteFile(script, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		"usage: measure.py apply-safe",
		"Usage: python3 measure.py pilot-report [--json]",
		"  Health check: python3 $MEASURE_PY doctor",
	}
	for _, s := range lines {
		if got := mcCmdText(root, s); got != s {
			t.Errorf("measure.py ships: got %q, want %q", got, s)
		}
	}
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	for _, s := range lines {
		got := mcCmdText(root, s)
		if !strings.Contains(got, ptShellPath(rpToidxPath(root))) ||
			strings.Contains(got, "measure.py") || strings.Contains(got, "$MEASURE_PY") ||
			strings.Contains(got, "python3 ") {
			t.Errorf("measure.py gone: got %q", got)
		}
	}
}
