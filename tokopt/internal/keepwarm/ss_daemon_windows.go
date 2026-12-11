//go:build windows

package keepwarm

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// SsDmnRemoteLean is runtime._remote_lean_profile(). The run only starts where
// remote_host() is "" or "remote" (ssRun skips a cloud / Cowork VM), where
// is_claude_code_cloud() is False, so the answer is always False here.
func SsDmnRemoteLean(c *settings.SsCtx) bool {
	switch strings.ToLower(pyx.StripSpace(store.EnvOr(c.Env, "TOKEN_OPTIMIZER_REMOTE_LEAN"))) {
	case "0", "false", "no", "off":
		return false
	}
	if !platform.PtLocalHost() {
		pyx.PtQFail("remote host for the lean profile")
	}
	return false
}
