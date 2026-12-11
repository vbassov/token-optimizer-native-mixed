//go:build windows

package maint

import (
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// read-cache-clear deletes cache files: without a plugin root the setup
// must still find the snapshot dir instead of handing off.
func TestHwReadCacheSetupNoRoot(t *testing.T) {
	snap := t.TempDir()
	t.Setenv("CLAUDE_PLUGIN_ROOT", "")
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	for _, k := range []string{"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"CLAUDE_CODE_REMOTE_SESSION_ID", "CLAUDE_CODE_CONTAINER_ID", "TOKEN_OPTIMIZER_REMOTE_HOST",
		"CLAUDE_CODE_REMOTE", "CLAUDE_PLUGIN_DATA"} {
		t.Setenv(k, "")
	}
	saved := platform.PtPluginRoot
	defer func() { platform.PtPluginRoot = saved }()
	platform.PtPluginRoot = "" // no plugin root found at process start
	var got string
	handed := func() (handed bool) {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(pyx.PtQUnsure); !ok {
					panic(r)
				}
				handed = true
			}
		}()
		got, _ = mtReadCacheSetup()
		return false
	}()
	if handed {
		t.Fatal("read-cache setup handed off")
	}
	if got == "" {
		t.Error("no snapshot dir")
	}
}
