package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// A broken custom pattern file must never let a secret through: the heal log
// shows no command, and the settings backup still flags built-in shapes.
func TestSsRedactionBrokenPatternsHide(t *testing.T) {
	home := rdIsolateHome(t)
	rdSeedPatterns(t, filepath.Join(home, ".claude"), `{"patterns": `, "")
	t.Cleanup(rdCustomReset)
	secret := "AKIA" + strings.Repeat("A", 16)

	c := &ssCtx{env: &ptQEnv{}}
	if got := ssHHealEchoCommand(c, "run --key "+secret, 200); got != "(command not shown)" {
		t.Errorf("echo = %q", got)
	}
	s := &ssScrubber{c: &ssCtx{env: &ptQEnv{}}}
	if !s.flagged("run --key " + secret) {
		t.Error("a built-in secret was not flagged")
	}
	if s.flagged("run the tests") {
		t.Error("plain text was flagged")
	}
}
