//go:build windows

package hookmisc

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A marker left behind is taken over whenever the guard byte lock is free:
// whatever pid it names (impossible, reused by a live process, or none).
// While another flush holds the guard, nothing is touched.
func TestFlLockMarkerFollowsTheGuard(t *testing.T) {
	for name, owner := range map[string]string{
		"impossible pid": "99999999999 " + strings.Repeat("a", 32),
		"live pid":       strconv.Itoa(os.Getpid()) + " " + strings.Repeat("b", 32),
		"garbage":        "not an owner line",
		"no owner file":  "",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			marker := filepath.Join(root, ".session-end-flush.lock")
			if err := os.Mkdir(marker, 0o700); err != nil {
				t.Fatal(err)
			}
			if owner != "" {
				if err := os.WriteFile(filepath.Join(marker, "owner"), []byte(owner), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			lock := flAcquireLock(root)
			if lock == nil {
				t.Fatal("not acquired")
			}
			if raw, err := os.ReadFile(filepath.Join(marker, "owner")); err != nil || string(raw) != lock.owner {
				t.Fatalf("owner = %q, %v; want %q", raw, err, lock.owner)
			}
			if again := flAcquireLock(root); again != nil {
				again.release()
				t.Fatal("acquired twice while the guard is held")
			}
			if raw, _ := os.ReadFile(filepath.Join(marker, "owner")); string(raw) != lock.owner {
				t.Fatalf("a refused acquire changed the owner file: %q", raw)
			}
			lock.release()
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("marker left after release: %v", err)
			}
		})
	}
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
