package store

import (
	"os"
	"path/filepath"
	"testing"
)

// The sidechain verdict is memoized per file state: a transcript rewritten
// since is read again.
func TestSidechainVerdictFollowsTheFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"type":"user","message":{"content":"hi"}}` + "\n")
	for range 2 {
		if v, _ := ColClassifyJSONLIsSidechain(p, 200); v == nil || *v {
			t.Fatalf("plain transcript: %v", v)
		}
	}
	write(`{"type":"user","isSidechain":true,"message":{"content":"hi"}}` + "\n")
	if v, r := ColClassifyJSONLIsSidechain(p, 200); v == nil || !*v || r != "isSidechain" {
		t.Fatalf("rewritten transcript: %v %q", v, r)
	}
}
