//go:build windows

package dashboard

// Delete safety of the flush worker's retention steps. Everything lives under
// t.TempDir(); no process is started and the real home is never resolved.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func TestFlOrphanReclaimKeepsTheTargetOfARegisteredJunction(t *testing.T) {
	dir := platform.ResolveLoose(t.TempDir()) // CI temp paths use 8.3 names
	claude := filepath.Join(dir, "claude")
	base := filepath.Join(claude, "plugins", "data")
	t.Setenv("USERPROFILE", dir)
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("TOKEN_OPTIMIZER_PLUGIN_DATA", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_ORPHAN_RETENTION_DAYS", "30")

	target := filepath.Join(base, "token-optimizer-beta")
	orphan := filepath.Join(base, "token-optimizer-gone")
	old := time.Now().Add(-40 * 24 * time.Hour)
	for _, d := range []string{target, orphan} {
		file := filepath.Join(d, "keep.txt")
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{file, d} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	pgTestJunction(t, filepath.Join(base, "token-optimizer-alpha"), target)
	registry := filepath.Join(claude, "plugins", "installed_plugins.json")
	if err := os.WriteFile(registry, []byte(`{"plugins":{"token-optimizer@alpha":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hookmisc.FlReclaimOrphans()

	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Errorf("data behind the registered junction was removed: %v", err)
	}
	if _, err := os.Stat(orphan); err == nil {
		t.Error("the unreferenced identity was kept, so the step did not run")
	}
}

func TestRetentionBeyondInt64SecondsDeletesNothing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_FILES", "99999999999999999999")
	t.Setenv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_BYTES", "99999999999999999999")
	root := filepath.Join(dir, "tool-archive")
	archived := filepath.Join(root, "session", "a.json")
	cached := filepath.Join(dir, "quality-cache-a.json")
	if err := os.MkdirAll(filepath.Dir(archived), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{archived, cached} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Seconds past int64, then a value past int64 itself.
	for _, hours := range []string{"9999999999999999", "99999999999999999999"} {
		t.Setenv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", hours)
		posttool.PtCleanupOldArchives([]string{root}, "")
		if _, err := os.Stat(archived); err != nil {
			t.Fatalf("retention %s hours removed the archive: %v", hours, err)
		}
	}

	e := &platform.Env{CacheDir: dir, Now: time.Now(), Lookup: func(string) (string, bool) { return "999999999999999", true }}
	quality.CleanupQualityCache(e, false)
	if _, err := os.Stat(cached); err != nil {
		t.Errorf("the quality cache was removed: %v", err)
	}
}
