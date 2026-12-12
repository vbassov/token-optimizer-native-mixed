package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain stops the test binary from running itself again. Code under test
// starts os.Executable() as a detached child ("codemap refresh ...", the flush
// worker); in a test that is this binary, which ignores the arguments and runs
// the whole suite, each copy spawning more (hundreds of processes, 10 GB).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A bare run (an old Claude Code dropping an exec-form entry's "args") is a
// hook, which must not exit 2, when Claude Code's variables are set or stdin
// is a pipe or file; NUL with no variables is a console-like start.
func TestBareRunIsHook(t *testing.T) {
	none := func(string) string { return "" }
	env := func(name string) func(string) string {
		return func(k string) string {
			if k == name {
				return "x"
			}
			return ""
		}
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	f, err := os.Create(filepath.Join(t.TempDir(), "in.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	nul, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer nul.Close()
	for _, c := range []struct {
		name   string
		getenv func(string) string
		stdin  *os.File
		want   bool
	}{
		{"plugin root", env("CLAUDE_PLUGIN_ROOT"), nul, true},
		{"project dir", env("CLAUDE_PROJECT_DIR"), nil, true},
		{"pipe", none, pr, true},
		{"file", none, f, true},
		{"nul", none, nul, false},
		{"no stdin", none, nil, false},
	} {
		if got := bareRunIsHook(c.getenv, c.stdin); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
