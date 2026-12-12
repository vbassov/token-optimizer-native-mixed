package ledger

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// While another writer holds transcript-index.db (another pass, or the daily
// prune's VACUUM), a read serves the records indexed so far instead of
// failing, and the file still reads as incomplete; rows that no longer
// describe the file are never served. Everything is under t.TempDir().
func TestTranscriptIndexReadWhileLocked(t *testing.T) {
	snap := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	line := func(i int) string {
		return `{"type":"user","timestamp":"2026-12-10T10:00:0` + pyx.Itoa64(int64(i%10)) + `Z","message":{"content":"m` +
			pyx.Itoa64(int64(i)) + `"}}` + "\n"
	}
	var body strings.Builder
	for i := range 5 {
		body.WriteString(line(i))
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := func() (int, error) {
		t.Helper()
		r, err := quality.ColTSOpenIndexed(path)
		if err != nil {
			return 0, err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Count(b, []byte("\n")), nil
	}
	if n, err := lines(); err != nil || n != 5 {
		t.Fatalf("first pass: %d lines, %v", n, err)
	}

	// The transcript grows, then a writer takes the index.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 5; i < 8; i++ {
		_, _ = f.WriteString(line(i))
	}
	_ = f.Close()
	holder, err := platform.SQLConnect(filepath.Join(snap, "transcript-index.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if n, err := lines(); err != nil || n != 5 {
		t.Errorf("locked index: %d lines, %v; want the 5 indexed so far", n, err)
	}
	if !ColTSIncomplete(path) {
		t.Error("a file read from a locked index reads as complete")
	}

	// Rewritten in place (same size, other bytes): the stored rows are stale.
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte(`"m`), []byte(`"x`)), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if n, err := lines(); err == nil {
		t.Errorf("locked index served %d stale lines of a rewritten file", n)
	}

	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := lines(); err != nil || n != 8 {
		t.Errorf("unlocked: %d lines, %v; want 8", n, err)
	}
	if ColTSIncomplete(path) {
		t.Error("fully indexed file reads as incomplete")
	}

	// A pass over the fully indexed, unchanged file (no process memo) serves
	// the same records and commits nothing: data_version, which moves when
	// another connection commits, stays put.
	t.Setenv("TOKEN_OPTIMIZER_NATIVE_INDEX", "0")
	version := func() int64 {
		t.Helper()
		row, err := holder.QueryRow("PRAGMA data_version")
		if err != nil || row == nil {
			t.Fatal(err)
		}
		return row[0].(int64)
	}
	before := version()
	if n, err := lines(); err != nil || n != 8 {
		t.Errorf("fully indexed: %d lines, %v; want 8", n, err)
	}
	if after := version(); after != before {
		t.Errorf("a pass with nothing to add committed (data_version %d -> %d)", before, after)
	}
	// One more record: the pass takes the write lock and indexes it.
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(line(8))
	_ = f.Close()
	if n, err := lines(); err != nil || n != 9 {
		t.Errorf("grown again: %d lines, %v; want 9", n, err)
	}
	if after := version(); after == before {
		t.Error("the pass over the grown file committed nothing")
	}
}
