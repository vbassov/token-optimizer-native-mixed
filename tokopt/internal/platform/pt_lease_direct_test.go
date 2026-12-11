package platform

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A lease created directly (no hard links on its filesystem) is removed on
// release only by its own holder: another lease's release leaves it alone.
func TestPtLeaseDirectReleaseOnlyOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.lease")
	mine := NewPtLease(path, 0, false)
	if r := mine.createDirect(mine.metadata()); r != 1 {
		t.Fatalf("createDirect = %d, want 1", r)
	}
	mine.direct, mine.Acquired = true, true

	other := NewPtLease(path, 0, false)
	if r := other.createDirect(other.metadata()); r != 0 {
		t.Fatalf("second createDirect = %d, want 0 (exists)", r)
	}
	other.direct, other.Acquired = true, true
	other.Release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("another lease's release removed the lease: %v", err)
	}

	mine.Release()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("own release left the lease: %v", err)
	}
	if mine.Acquired || mine.direct {
		t.Fatal("release left the lease marked held")
	}
	ptLeaseNoLeftovers(t, filepath.Dir(path), "")
}

// ptLeaseNoHardLinks makes every lease link fail as on exFAT
// (ERROR_INVALID_FUNCTION), for the rest of the test.
func ptLeaseNoHardLinks(t *testing.T) {
	t.Helper()
	saved := ptLeaseLink
	ptLeaseLink = func(string, string) error {
		return &os.LinkError{Op: "link", Err: syscall.Errno(1)}
	}
	t.Cleanup(func() { ptLeaseLink = saved })
}

// ptLeaseNoLeftovers: nothing but keep (when set) is left in dir.
func ptLeaseNoLeftovers(t *testing.T, dir, keep string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.Name() != keep {
			t.Errorf("leftover file %q", e.Name())
		}
	}
}

const ptLeaseExpiredMeta = `{"created_wall":1000.5,"expires_wall":1010.5,"nonce":"old","pid":1,"released":0,"reuse_wall":1000.5}`

// An expired direct lease is reclaimed without hard links: it is moved aside,
// checked and deleted, and the new holder takes the name.
func TestPtLeaseDirectExpiredIsReclaimed(t *testing.T) {
	ptLeaseNoHardLinks(t)
	path := filepath.Join(t.TempDir(), "q.lease")
	if err := os.WriteFile(path, []byte(ptLeaseExpiredMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewPtLease(path, 0, false)
	if !l.Acquire() {
		t.Fatal("an expired direct lease was not reclaimed")
	}
	if !l.direct {
		t.Fatal("the new lease is not direct")
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(raw, []byte(`"nonce":"`+l.Nonce+`"`)) {
		t.Fatalf("lease after reclaim = %q, %v; want the new holder's", raw, err)
	}
	ptLeaseNoLeftovers(t, filepath.Dir(path), "q.lease")
	l.Release()
	ptLeaseNoLeftovers(t, filepath.Dir(path), "")
}

// A malformed direct lease past its grace is reclaimed too.
func TestPtLeaseDirectStaleMalformedIsReclaimed(t *testing.T) {
	ptLeaseNoHardLinks(t)
	path := filepath.Join(t.TempDir(), "q.lease")
	if err := os.WriteFile(path, []byte(`{"nonce":`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	l := NewPtLease(path, 0, false)
	if !l.Acquire() {
		t.Fatal("a stale malformed direct lease was not reclaimed")
	}
	l.Release()
	ptLeaseNoLeftovers(t, filepath.Dir(path), "")
}

// A live direct lease is not reclaimed, and is left exactly as it was.
func TestPtLeaseDirectLiveIsHeld(t *testing.T) {
	ptLeaseNoHardLinks(t)
	path := filepath.Join(t.TempDir(), "q.lease")
	holder := NewPtLease(path, 0, false)
	if !holder.Acquire() || !holder.direct {
		t.Fatal("first direct acquire failed")
	}
	before, _ := os.ReadFile(path)
	if NewPtLease(path, 0, false).Acquire() {
		t.Fatal("a live direct lease was taken")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("live lease changed: %q -> %q (%v)", before, after, err)
	}
	ptLeaseNoLeftovers(t, filepath.Dir(path), "q.lease")
}

// A file that is not the one judged is never deleted: it is put back while the
// name is free, and when a newer lease took the name meanwhile, that one stays
// and the moved file is kept aside, not deleted.
func TestPtLeaseDirectRemoveIfNeverDeletesAnother(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "q.lease")
	successor := []byte(strings.Replace(ptLeaseExpiredMeta, `"old"`, `"successor"`, 1))
	if err := os.WriteFile(path, successor, 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewPtLease(path, 0, false)
	if l.removeDirectIf(func(string) bool { return false }) {
		t.Fatal("a rejected file counted as reclaimed")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, successor) {
		t.Fatalf("rejected lease not put back: %q, %v", got, err)
	}
	ptLeaseNoLeftovers(t, dir, "q.lease")

	newer := []byte(strings.Replace(ptLeaseExpiredMeta, `"old"`, `"newer"`, 1))
	if l.removeDirectIf(func(string) bool {
		// a newer lease takes the name while the judged one is aside
		if err := os.WriteFile(path, newer, 0o600); err != nil {
			t.Fatal(err)
		}
		return false
	}) {
		t.Fatal("a rejected file counted as reclaimed")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, newer) {
		t.Fatalf("the newer lease was overwritten: %q, %v", got, err)
	}
	ents, _ := os.ReadDir(dir)
	kept := false
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".q.lease.stale-") {
			got, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			kept = bytes.Equal(got, successor)
		}
	}
	if !kept {
		t.Fatal("the moved lease was deleted")
	}
}
