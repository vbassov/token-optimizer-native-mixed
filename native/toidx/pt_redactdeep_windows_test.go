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
	key := "ghp_" + strings.Repeat("B", 36)
	v, redOK := ptQRedactDeep(jsonObj{{key, "v"}})
	got, ok := v.(jsonObj)
	if !redOK || !ok || len(got) != 1 || strings.Contains(got[0].k, key) {
		t.Fatalf("key left in clear: %v", got)
	}
}
