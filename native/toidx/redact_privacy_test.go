package main

import (
	"strings"
	"testing"
)

// Ported from upstream tests/test_path_privacy.py (302555b5). Secrets are
// assembled at runtime, as upstream does (push protection scans test files).

var (
	ppAWS     = "AKIA" + "Q7ZK3M9XW2PL5RTV"
	ppGH      = "ghp_" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	ppURLPW   = "hunter2" + "pwQ9"
	ppSecrets = []string{ppAWS, ppGH, ppURLPW}
	ppPaths   = []string{"/Users/a/" + ppAWS + "/x.py", "/Users/a/" + ppGH + "/x.py", "/srv/https://bob:" + ppURLPW + "@host.io/x.py"}
	ppNormal  = "/Users/alex/proj/skills/password_reset/app.py"
)

func ppClean(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range ppSecrets {
		if strings.Contains(text, s) {
			t.Errorf("%s: credential leaked: %q", what, text)
		}
	}
}

func TestSafePathHidesCredentials(t *testing.T) {
	rdIsolateHome(t)
	for _, p := range ppPaths {
		got := rdSafePath(p)
		ppClean(t, "safe_path", got)
		if got == rdPathWithheld {
			t.Errorf("safe_path(%q) withheld; want a redacted copy", p)
		}
	}
	if got := rdSafePath(ppNormal); got != ppNormal {
		t.Errorf("a normal path changed: %q", got)
	}
	shown := rdShownList(ppPaths)
	if len(shown) != len(ppPaths) {
		t.Fatalf("shown_list kept %d of %d", len(shown), len(ppPaths))
	}
	for _, s := range shown {
		ppClean(t, "shown_list", s)
	}
	if got := rdShownList(nil); got == nil || len(got) != 0 {
		t.Errorf("shown_list(nil) = %#v, want an empty list", got)
	}
}

func TestSafePathWithoutARedactorIsWithheld(t *testing.T) {
	rdIsolateHome(t)
	// A relative custom pattern path is a failed load: the redactor refuses.
	t.Setenv(rdCustomEnv, "relative-patterns.json")
	if _, ok := rdRedacted("/a/b.py"); ok {
		t.Fatal("redacted() succeeded with a failed custom pattern load")
	}
	if got := rdSafePath("/a/b.py"); got != rdPathWithheld {
		t.Errorf("safe_path = %q, want %q", got, rdPathWithheld)
	}
	if got := rdSafePath(ppPaths[1]); got != rdPathWithheld {
		t.Errorf("safe_path = %q, want %q", got, rdPathWithheld)
	}
}
