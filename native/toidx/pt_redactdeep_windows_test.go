package main

import (
	"strings"
	"testing"
)

// A credential used as a dictionary key is redacted like any other string.
func TestPtRedactDeepRedactsKeys(t *testing.T) {
	// Not CLAUDE_CONFIG_DIR: CI temp paths use 8.3 names, which redaction does
	// not accept there.
	rdIsolateHome(t)
	rdCustomReset()
	t.Cleanup(rdCustomReset)
	defer func() { // a hand-off panics and would stop the whole test binary
		if r := recover(); r != nil {
			t.Fatalf("redaction handed off: %v", r)
		}
	}()

	key := "ghp_" + strings.Repeat("B", 36)
	got, ok := ptQRedactDeep(jsonObj{{key, "v"}}).(jsonObj)
	if !ok || len(got) != 1 || strings.Contains(got[0].k, key) {
		t.Fatalf("key left in clear: %v", got)
	}
}
