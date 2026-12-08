package main

import (
	"strings"
	"testing"
)

// A credential used as a dictionary key is redacted like any other string.
func TestPtRedactDeepRedactsKeys(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(rdCustomEnv, "")
	rdCustomReset()
	defer rdCustomReset()

	key := "ghp_" + strings.Repeat("B", 36)
	got, ok := ptQRedactDeep(pyObj{{key, "v"}}).(pyObj)
	if !ok || len(got) != 1 || strings.Contains(got[0].k, key) {
		t.Fatalf("key left in clear: %v", got)
	}
}
