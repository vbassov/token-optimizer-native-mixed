package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHwPullListString(t *testing.T) {
	got := mcPullList(pyObj{{"decisions", "añ"}}, "decisions")
	if len(got) != 2 || got[0] != "a" || got[1] != "ñ" {
		t.Errorf("got %#v", got)
	}
}

func TestHwStarterContextsFallBackToEmbedded(t *testing.T) {
	scripts := t.TempDir()
	want, ok := pgStarterContexts(scripts) // no file at all
	if !ok || len(want) == 0 {
		t.Fatalf("embedded copy: %d, %v", len(want), ok)
	}
	if err := os.WriteFile(filepath.Join(scripts, "shipped_starter_hooks.py"), []byte("\xff\xfe broken"), 0o666); err != nil {
		t.Fatal(err)
	}
	got, ok := pgStarterContexts(scripts)
	if !ok || len(got) != len(want) {
		t.Errorf("broken file: %d, %v", len(got), ok)
	}
}
