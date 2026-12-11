//go:build windows

package hookmisc

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Concurrent writers of different keys keep each other's keys (the lock).
func TestStStatusUpdateKeepsConcurrentKeys(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	defer func(w time.Duration) { stStatusLockWait = w }(stStatusLockWait)
	stStatusLockWait = 5 * time.Second // the queue of 8 here, not the fail-open path
	var wg sync.WaitGroup
	const n = 8
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			flWriteStatus(home, "k"+strconv.Itoa(i), "ran", time.Unix(0, 0))
		}()
	}
	wg.Wait()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data, unsure := stStatusParse(raw, nil)
	if unsure {
		t.Fatalf("unjudgeable result %q", raw)
	}
	for i := range n {
		if _, ok := pyx.DictGet(data, "k"+strconv.Itoa(i)); !ok {
			t.Errorf("key k%d lost: %s", i, raw)
		}
	}
}

// A held lock delays the update by at most the wait, then it runs anyway.
// The lock stays held for the whole test, so an update that blocked on it
// would never return; the deadline is the configured wait plus slack for a
// machine busy with the other test binaries, not a timing claim.
func TestStStatusUpdateFailsOpen(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	l, busy := platform.OSLockTake(path+".lock", 0)
	if l == nil || busy {
		t.Fatal("lock not taken")
	}
	defer l.Release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		flWriteStatus(home, "stop_flush", "ran", time.Unix(0, 0))
	}()
	select {
	case <-done:
	case <-time.After(stStatusLockWait + 10*time.Second):
		t.Fatalf("the update blocked on the held lock past its %v wait", stStatusLockWait)
	}
	raw, _ := os.ReadFile(path)
	data, _ := stStatusParse(raw, nil)
	if _, ok := pyx.DictGet(data, "stop_flush"); !ok {
		t.Fatalf("not written under a held lock: %q", raw)
	}
}
