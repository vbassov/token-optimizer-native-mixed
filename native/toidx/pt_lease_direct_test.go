package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A lease created directly (no hard links on its filesystem) is removed on
// release only by its own holder: another lease's release leaves it alone.
func TestPtLeaseDirectReleaseOnlyOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.lease")
	mine := newPtLease(path, 0, false)
	if r := mine.createDirect(mine.metadata()); r != 1 {
		t.Fatalf("createDirect = %d, want 1", r)
	}
	mine.direct, mine.acquired = true, true

	other := newPtLease(path, 0, false)
	if r := other.createDirect(other.metadata()); r != 0 {
		t.Fatalf("second createDirect = %d, want 0 (exists)", r)
	}
	other.direct, other.acquired = true, true
	other.release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("another lease's release removed the lease: %v", err)
	}

	mine.release()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("own release left the lease: %v", err)
	}
	if mine.acquired || mine.direct {
		t.Fatal("release left the lease marked held")
	}
}
