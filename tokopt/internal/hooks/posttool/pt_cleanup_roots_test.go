package posttool

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// TestArchiveRootsOKAgrees: the archive plan's cheap check refuses exactly
// where ArchiveRoots fails (the retention pass that deletes archives lists
// the roots only when due), including a profile path that is a malformed glob.
func TestArchiveRootsOKAgrees(t *testing.T) {
	cases := []struct {
		name, dir  string
		data, reg  bool
		wantRootOK bool
	}{
		{"plain, glob", "plain", true, false, true},
		{"plain, registered", "plain", true, true, true},
		{"unbalanced bracket, registered", "a[b", true, true, false},
		{"unbalanced bracket, no data dir", "a[b", false, false, true},
		{"balanced bracket, registered", "a[b]c", true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testkit.IsolateHome(t, "TOKEN_OPTIMIZER_SNAPSHOT_DIR", "TOKEN_OPTIMIZER_PLUGIN_DATA", "CLAUDE_PLUGIN_DATA")
			home := filepath.Join(t.TempDir(), c.dir)
			t.Setenv("USERPROFILE", home)
			claude := filepath.Join(home, ".claude")
			if c.data {
				if err := os.MkdirAll(filepath.Join(claude, "plugins", "data", "token-optimizer-mkt"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.MkdirAll(claude, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.reg {
				testkit.WriteFile(t, filepath.Join(claude, "plugins", "installed_plugins.json"),
					`{"plugins": {"token-optimizer@mkt": []}}`)
			}
			_, ok := ArchiveRoots()
			if ok != c.wantRootOK {
				t.Fatalf("ArchiveRoots ok=%v, want %v", ok, c.wantRootOK)
			}
			if got := archiveRootsOK(); got != ok {
				t.Errorf("archiveRootsOK=%v, ArchiveRoots ok=%v", got, ok)
			}
		})
	}
}
