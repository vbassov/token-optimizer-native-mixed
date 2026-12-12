package redact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWriteStatusSkipsUnchanged: an unchanged state within rdStatusFresh
// keeps the file as it is; a changed state or an older file is written.
func TestWriteStatusSkipsUnchanged(t *testing.T) {
	home := rdIsolateHome(t)
	CustomReset()
	t.Cleanup(CustomReset)
	claude := filepath.Join(home, ".claude")
	path := filepath.Join(claude, "token-optimizer", "redact-patterns-status.json")
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	t1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	t2 := t1.Add(30 * time.Second)
	t3 := t1.Add(time.Hour)
	if !WriteStatus(t1) {
		t.Fatal("WriteStatus = false")
	}
	first := read()
	if !WriteStatus(t2) {
		t.Fatal("WriteStatus = false")
	}
	if got := read(); got != first {
		t.Errorf("unchanged state rewritten:\n%q\n%q", first, got)
	}

	// A changed state is written at once.
	rdSeedPatterns(t, claude, `{"patterns": ["MYCO-[0-9]{8}"]}`, "")
	if !WriteStatus(t2) {
		t.Fatal("WriteStatus = false")
	}
	changed := read()
	if !strings.Contains(changed, `"patterns_loaded": 1`) || !strings.Contains(changed, "2026-12-01T08:00:30+00:00") {
		t.Errorf("changed state not written: %q", changed)
	}

	// An unchanged state in a file older than rdStatusFresh is written.
	old := time.Now().Add(-2 * rdStatusFresh)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if !WriteStatus(t3) {
		t.Fatal("WriteStatus = false")
	}
	if got := read(); !strings.Contains(got, "2026-12-01T09:00:00+00:00") {
		t.Errorf("stale file not rewritten: %q", got)
	}

	// A file whose tail is not the one written is replaced.
	if err := os.WriteFile(path, []byte(strings.TrimSuffix(changed, "}")+"x}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !WriteStatus(t3) {
		t.Fatal("WriteStatus = false")
	}
	if got := read(); !strings.HasSuffix(got, "\"2026-12-01T09:00:00+00:00\"\r\n}") {
		t.Errorf("odd tail kept: %q", got)
	}
}
