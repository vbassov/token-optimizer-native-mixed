//go:build windows

package hookmisc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// A damaged plugin registry now means "no candidates" instead of a hand-off.
// The orphan cleanup deletes whatever is not registered, so it must delete
// nothing then.
func TestPtDamagedRegistryReclaimsNothing(t *testing.T) {
	dir := platform.ResolveLoose(t.TempDir()) // CI temp paths use 8.3 names
	claude := filepath.Join(dir, "claude")
	data := filepath.Join(claude, "plugins", "data", "token-optimizer-old")
	t.Setenv("USERPROFILE", dir)
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("TOKEN_OPTIMIZER_PLUGIN_DATA", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_ORPHAN_RETENTION_DAYS", "30")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(data, old, old); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(claude, "plugins", "installed_plugins.json")
	if err := os.WriteFile(registry, []byte(`{"plugins":`), 0o600); err != nil {
		t.Fatal(err)
	}

	FlReclaimOrphans()

	if _, err := os.Stat(data); err != nil {
		t.Errorf("a damaged registry removed plugin data: %v", err)
	}
}
