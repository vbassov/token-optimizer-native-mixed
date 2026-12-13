//go:build windows

package ledger

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The heartbeat refreshes only a lock that still holds the job's token, and
// never changes its content.
func TestLockHeartbeatRefreshesOnlyItsOwnLock(t *testing.T) {
	saved := ssMiscHeartbeatEvery
	ssMiscHeartbeatEvery = 20 * time.Millisecond
	t.Cleanup(func() { ssMiscHeartbeatEvery = saved })
	lock := filepath.Join(t.TempDir(), "job.lock")
	old := time.Now().Add(-time.Hour)
	set := func(token string) {
		t.Helper()
		if err := os.WriteFile(lock, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(lock, old, old); err != nil {
			t.Fatal(err)
		}
	}
	mtime := func() time.Time {
		t.Helper()
		fi, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	set("mine")
	stop := SsMiscLockHeartbeat(lock, "mine")
	deadline := time.Now().Add(5 * time.Second)
	for !mtime().After(old.Add(time.Minute)) {
		if time.Now().After(deadline) {
			t.Fatal("the held lock was not refreshed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	stop() // twice is fine
	if b, _ := os.ReadFile(lock); string(b) != "mine" {
		t.Fatalf("content changed: %q", b)
	}
	// Taken over by another job: left alone.
	set("theirs")
	stop = SsMiscLockHeartbeat(lock, "mine")
	time.Sleep(100 * time.Millisecond)
	stop()
	if mtime().After(old.Add(time.Minute)) {
		t.Fatal("refreshed a lock another job holds")
	}
}

// A job that runs past ssMiscHeartbeatMax is taken for hung: its lock is no
// longer refreshed, so it goes stale and SessionStart starts the job again.
func TestLockHeartbeatStopsAfterItsLimit(t *testing.T) {
	savedEvery, savedMax := ssMiscHeartbeatEvery, ssMiscHeartbeatMax
	ssMiscHeartbeatEvery, ssMiscHeartbeatMax = 10*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { ssMiscHeartbeatEvery, ssMiscHeartbeatMax = savedEvery, savedMax })
	lock := filepath.Join(t.TempDir(), "job.lock")
	old := time.Now().Add(-time.Hour)
	if err := os.WriteFile(lock, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	stop := SsMiscLockHeartbeat(lock, "mine") // never stopped before the check: the job hangs
	defer stop()
	refreshed := func() bool {
		fi, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime().After(old.Add(time.Minute))
	}
	deadline := time.Now().Add(5 * time.Second)
	for !refreshed() {
		if time.Now().After(deadline) {
			t.Fatal("the held lock was not refreshed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // past the limit
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // ten refresh periods
	if refreshed() {
		t.Fatal("the lock of a hung job was still refreshed past the limit")
	}
}
