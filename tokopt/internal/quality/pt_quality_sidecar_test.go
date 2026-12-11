package quality

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The scorers' sidecar is the full sidecar without "quality", whatever path
// reads it (fast, or the exact parser), and a rewritten file is read again.
func TestReadCheckpointSidecarSlim(t *testing.T) {
	dir := t.TempDir()
	e := &platform.Env{Now: time.Now()}
	md := filepath.Join(dir, "s-20261210-120000-stop.md")
	side := filepath.Join(dir, "s-20261210-120000-stop.json")
	write := func(text string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(side, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(side, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ name, text string }{
		{"plain", `{"topic": "x", "quality": {"score": 80, "breakdown": {"a": [1, 2]}}, "modified_files": [{"path": "C:\\a.go"}], "recent_reads": ["b"]}`},
		{"duplicate keys", `{"topic": "x", "topic": "y", "quality": 1, "quality": {"z": 2}, "n": 1.5}`},
		{"exact parser", `{"topic": "\ud83d\ude00", "quality": {"s": 1}, "recent_reads": []}`}, // a surrogate pair: not the fast path
		{"no quality", `{"topic": "x"}`},
		{"only quality", `{"quality": {"s": 1}}`},
		{"not a dict", `[1, 2]`},
		{"broken", `{"topic": `},
		{"empty", ``},
	} {
		write(c.text, time.Hour) // a new mtime for every case: the memo must not answer
		full := ReadCheckpointSidecar(e, md)
		want := ptQDropKey(full, "quality")
		got := ReadCheckpointSidecarSlim(e, md)
		if !reflect.DeepEqual(got, want) || (got == nil) != (want == nil) {
			t.Errorf("%s: slim %#v, want %#v", c.name, got, want)
		}
		if again := ReadCheckpointSidecarSlim(e, md); !reflect.DeepEqual(again, want) {
			t.Errorf("%s: second read %#v, want %#v", c.name, again, want)
		}
	}
	if err := os.Remove(side); err != nil {
		t.Fatal(err)
	}
	if got := ReadCheckpointSidecarSlim(e, md); got != nil {
		t.Errorf("missing sidecar: %#v, want nil", got)
	}
}
