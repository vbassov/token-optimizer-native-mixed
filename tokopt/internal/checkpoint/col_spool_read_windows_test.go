//go:build windows

package checkpoint

// Ported from upstream tests/test_spool_drain_before_read.py (f41b3ec2): a
// capture publishes the session's queued events before it reads the store,
// within its budget. Everything lives under t.TempDir(); all data is invented.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

func TestDrainForReadPublishesQueuedEventsWithinItsBudget(t *testing.T) {
	s := store.NewPtStore(t.TempDir(), "synthetic-compact")
	db, err := s.Connect()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	spool := filepath.Join(s.StoreDir, s.Sid+".spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	event := `{"tool_name": "Read", "tool_use_id": "t1", "summary": "read a synthetic file", ` +
		`"output_chars": 7, "timestamp": 1.0, "kind": "intel", "id": "` + id + `"}`
	if err := os.WriteFile(filepath.Join(spool, id+".pending"), []byte(event), 0o600); err != nil {
		t.Fatal(err)
	}
	// An event that can never be applied stays queued and does not hold the read.
	broken := filepath.Join(spool, "ffffffffffffffffffffffffffffffff.pending")
	if err := os.WriteFile(broken, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	drainForRead(s, db, time.Second)
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("drainForRead took %v with an event it cannot apply", took)
	}
	row, err := db.QueryRow("SELECT summary FROM context_intel_events WHERE tool_use_id = 't1'")
	if err != nil || row == nil || row[0] != "read a synthetic file" {
		t.Errorf("queued intel event not published: %v %v", row, err)
	}
	if _, err := os.Lstat(filepath.Join(spool, id+".pending")); err == nil {
		t.Error("published event still queued")
	}
	if _, err := os.Lstat(broken); err != nil {
		t.Errorf("an event that was not applied was removed: %v", err)
	}
}
