//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A lock owner pid no Windows process can have is a damaged marker: the lock
// is taken over instead of blocking every later flush.
func TestFlLockTakesOverImpossibleOwner(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, ".session-end-flush.lock")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marker, "owner"), []byte("99999999999 "+strings.Repeat("a", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := flAcquireLock(root, flLockMaxAge)
	if lock == nil {
		t.Fatal("not acquired")
	}
	lock.release()
}

// A hook-status.json this port cannot read is replaced, not left in place.
func TestFlStatusReplacesUnreadableFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"old": "\ud800"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	flWriteStatus(home, "stop_flush", "ran", time.Unix(0, 0))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"stop_flush"`) || strings.Contains(string(data), `"old"`) {
		t.Fatalf("got %s", data)
	}
}
