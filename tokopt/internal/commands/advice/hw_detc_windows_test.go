package advice

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// A transcript over LARGE_BYTES is read through transcript-index.db.
func TestHwDetcOpenLarge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", filepath.Join(dir, "snap"))
	path := filepath.Join(dir, "big.jsonl")
	line := `{"type":"user","message":{"content":"hi"},"toolUseResult":"x"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o666); err != nil {
		t.Fatal(err)
	}
	r, maxLine, err := detcOpen(path, transcript.LargeBytes+1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var got []string
	inBudget, err := detcEachLine(r, maxLine, math.Inf(1), func(b []byte) { got = append(got, string(b)) })
	want := `{"type":"user","message":{"content":"hi"}}` + "\n"
	if err != nil || !inBudget || len(got) != 1 || got[0] != want {
		t.Fatalf("got %q, inBudget %v, err %v", got, inBudget, err)
	}
}
