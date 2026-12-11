//go:build windows

package main

// A converted lease (newPtLeaseOS, here the tool-archive session lock) next
// to a 6.0.x binary, which takes only the lease file (newPtLease). Leases of
// one process stand for separate processes: the OS lock belongs to a handle,
// and the lease's reclaim of another holder needs it released or expired.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	old := newPtLease(path, 0, false)
	if !old.acquire() {
		t.Fatal("legacy acquire failed")
	}
	waiter := ptArchiveSessionLease(root, "s1", 0.075, false)
	if waiter.acquire() {
		t.Fatal("the new lease was taken while a legacy holder had the lease file")
	}
	if waiter.held != nil {
		t.Fatal("a failed acquire kept its OS lock")
	}
	if lk, busy := ptOSLockTake(path+".lock", 0); lk == nil || busy {
		t.Fatalf("OS lock after a failed acquire = %v, busy %v; want free", lk, busy)
	} else {
		lk.release()
	}
	old.release()

	// The new binary holds both: an old binary is kept out by the lease
	// file, a new one by the OS lock before it touches the lease file.
	mine := ptArchiveSessionLease(root, "s1", 0.075, false)
	if !mine.acquire() {
		t.Fatal("new acquire after the legacy release failed")
	}
	if mine.held == nil {
		t.Fatal("the new lease holds no OS lock")
	}
	if newPtLease(path, 0, false).acquire() {
		t.Fatal("a legacy acquire took the lease while the new holder had it")
	}
	before := ptLeaseCandidates(t, locks)
	if ptArchiveSessionLease(root, "s1", 0, false).acquire() {
		t.Fatal("a second new acquire took the lease while the first held it")
	}
	if after := ptLeaseCandidates(t, locks); after != before {
		t.Fatalf("a new acquire stopped by the OS lock touched the lease file: %d -> %d candidates", before, after)
	}

	// Released: both kinds can take it again, and the lock file stays.
	mine.release()
	if mine.held != nil || mine.acquired {
		t.Fatal("release left the lease or its OS lock held")
	}
	again := newPtLease(path, 0, false)
	if !again.acquire() {
		t.Fatal("legacy acquire after the new release failed")
	}
	again.release()
	last := ptArchiveSessionLease(root, "s1", 0, false)
	if !last.acquire() {
		t.Fatal("new acquire after the legacy release failed")
	}
	last.release()
	if st, err := os.Stat(path + ".lock"); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("lock file after release: %v", err)
	}
	if n := ptLeaseCandidates(t, locks); n != 0 {
		t.Fatalf("%d candidate files left after every release", n)
	}
}
