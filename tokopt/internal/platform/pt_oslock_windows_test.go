//go:build windows

package main

// The OS lock (pt_oslock_windows.go). LockFileEx locks belong to a handle, so
// two ptOSLockTake calls in one process stand for two processes.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// One holder at a time; the lock file stays after release and is reused.
func TestPtOSLockExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	a, busy := ptOSLockTake(path, 0)
	if a == nil || busy {
		t.Fatalf("first take = %v, busy %v; want held", a, busy)
	}
	if b, busy := ptOSLockTake(path, 0); b != nil || !busy {
		b.release()
		t.Fatalf("second take while held = %v, busy %v; want busy", b, busy)
	}
	a.release()
	b, busy := ptOSLockTake(path, 0)
	if b == nil || busy {
		t.Fatalf("take after release = %v, busy %v; want held", b, busy)
	}
	b.release()
	b.release() // a second release is a no-op
	if st, err := os.Stat(path); err != nil || st.Size() != 0 {
		t.Fatalf("lock file after release: %v, %v; want a 0-byte file", st, err)
	}
}

// A waiter gives up once its wait has passed, not before.
func TestPtOSLockWaitIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	a, _ := ptOSLockTake(path, 0)
	if a == nil {
		t.Fatal("first take failed")
	}
	defer a.release()
	start := time.Now()
	b, busy := ptOSLockTake(path, 100*time.Millisecond)
	elapsed := time.Since(start)
	if b != nil || !busy {
		b.release()
		t.Fatalf("take while held = %v, busy %v; want busy", b, busy)
	}
	if elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("waited %v; want about 100 ms", elapsed)
	}
}

// A waiter gets the lock as soon as the holder lets go within its wait.
func TestPtOSLockWaiterGetsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	a, _ := ptOSLockTake(path, 0)
	if a == nil {
		t.Fatal("first take failed")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		a.release()
	}()
	b, busy := ptOSLockTake(path, 5*time.Second)
	if b == nil || busy {
		t.Fatalf("waiter = %v, busy %v; want held", b, busy)
	}
	b.release()
}

// Closing the handle without an unlock (what a killed process does) frees
// the lock.
func TestPtOSLockReleasedOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	a, _ := ptOSLockTake(path, 0)
	if a == nil {
		t.Fatal("first take failed")
	}
	if err := windows.CloseHandle(a.h); err != nil {
		t.Fatal(err)
	}
	a.h = 0
	b, busy := ptOSLockTake(path, 0)
	if b == nil || busy {
		t.Fatalf("take after close = %v, busy %v; want held", b, busy)
	}
	b.release()
}

// The lock file cannot be deleted while it is held, so no waiter can end up
// locking a different file than the holder.
func TestPtOSLockFileNotDeletableWhileHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	a, _ := ptOSLockTake(path, 0)
	if a == nil {
		t.Fatal("first take failed")
	}
	defer a.release()
	if err := os.Remove(path); err == nil {
		t.Fatal("the held lock file was deleted")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file gone: %v", err)
	}
}

// A directory in the lock file's place is unusable, not busy.
func TestPtOSLockDirectoryIsUnusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if l, busy := ptOSLockTake(path, 0); l != nil || busy {
		l.release()
		t.Fatalf("take on a directory = %v, busy %v; want unusable", l, busy)
	}
}
