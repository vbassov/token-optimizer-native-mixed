//go:build windows

package posttool

// A converted lease (platform.NewPtLeaseOS, here the tool-archive session lock) next
// to a 6.0.x binary, which takes only the lease file (platform.NewPtLease). Leases of
// one process stand for separate processes: the OS lock belongs to a handle,
// and the lease's reclaim of another holder needs it released or expired.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// ptLeaseCandidates counts the lease candidate files in dir.
func ptLeaseCandidates(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.Contains(e.Name(), ".candidate-") {
			n++
		}
	}
	return n
}

func TestPtLeaseOSExcludesLegacyBothWays(t *testing.T) {
	root := t.TempDir()
	locks := filepath.Join(root, ".locks")
	path := filepath.Join(locks, "s1.lease")

	// An old binary holds the lease file: the new one, though its OS lock
	// is free, is kept out, and lets go of the OS lock when it gives up.
	old := platform.NewPtLease(path, 0, false)
	if !old.Acquire() {
		t.Fatal("legacy acquire failed")
	}
	waiter := PtArchiveSessionLease(root, "s1", 0.075, false)
	if waiter.Acquire() {
		t.Fatal("the new lease was taken while a legacy holder had the lease file")
	}
	if waiter.Held != nil {
		t.Fatal("a failed acquire kept its OS lock")
	}
	if lk, busy := platform.PtOSLockTake(path+".lock", 0); lk == nil || busy {
		t.Fatalf("OS lock after a failed acquire = %v, busy %v; want free", lk, busy)
	} else {
		lk.Release()
	}
	old.Release()

	// The new binary holds both: an old binary is kept out by the lease
	// file, a new one by the OS lock before it touches the lease file.
	mine := PtArchiveSessionLease(root, "s1", 0.075, false)
	if !mine.Acquire() {
		t.Fatal("new acquire after the legacy release failed")
	}
	if mine.Held == nil {
		t.Fatal("the new lease holds no OS lock")
	}
	if platform.NewPtLease(path, 0, false).Acquire() {
		t.Fatal("a legacy acquire took the lease while the new holder had it")
	}
	before := ptLeaseCandidates(t, locks)
	if PtArchiveSessionLease(root, "s1", 0, false).Acquire() {
		t.Fatal("a second new acquire took the lease while the first held it")
	}
	if after := ptLeaseCandidates(t, locks); after != before {
		t.Fatalf("a new acquire stopped by the OS lock touched the lease file: %d -> %d candidates", before, after)
	}

	// Released: both kinds can take it again, and the lock file stays.
	mine.Release()
	if mine.Held != nil || mine.Acquired {
		t.Fatal("release left the lease or its OS lock held")
	}
	again := platform.NewPtLease(path, 0, false)
	if !again.Acquire() {
		t.Fatal("legacy acquire after the new release failed")
	}
	again.Release()
	last := PtArchiveSessionLease(root, "s1", 0, false)
	if !last.Acquire() {
		t.Fatal("new acquire after the legacy release failed")
	}
	last.Release()
	if st, err := os.Stat(path + ".lock"); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("lock file after release: %v", err)
	}
	if n := ptLeaseCandidates(t, locks); n != 0 {
		t.Fatalf("%d candidate files left after every release", n)
	}
}
