//go:build windows

package keepwarm

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// DmCLIFlags takes --plugin-root out of args.
func DmCLIFlags(args []string) (root string, rest []string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--plugin-root" && i+1 < len(args) {
			i++
			root = args[i]
			continue
		}
		rest = append(rest, args[i])
	}
	return
}

// DmCLIContext is the context the daemon helpers need outside a hook.
func DmCLIContext(root string) (*settings.SsCtx, bool) {
	now := time.Now()
	e, ok := quality.PtQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	if root == "" {
		root = dbcore.ExFindPluginRoot()
	}
	if root == "" {
		return nil, false
	}
	platform.PtPluginRoot = root
	return &settings.SsCtx{In: map[string]any{}, Now: now, Plan: settings.HookPlan{Root: root},
		Home: e.ClaudeDir, Snap: snap, Env: e, Stderr: os.Stderr}, true
}
