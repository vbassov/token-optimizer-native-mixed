package prompt

// The cold-guard prune deletes files: only markers past the 14-day window go,
// and only names the marker pattern matches. Everything lives under
// t.TempDir(); no process is started.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpsColdPruneRemovesOnlyExpiredMarkers(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-15 * 24 * time.Hour)
	expired := filepath.Join(dir, strings.Repeat("a", 64)+".json")
	fresh := filepath.Join(dir, strings.Repeat("b", 64)+".json")
	other := filepath.Join(dir, "notes.json") // not a marker name
	for _, p := range []string{expired, fresh, other} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{expired, other} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	upsColdPrune(dir, now)

	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Errorf("expired marker kept: %v", err)
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed: %v", filepath.Base(p), err)
		}
	}
}
