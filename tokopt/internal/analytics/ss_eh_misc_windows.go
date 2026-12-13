//go:build windows

package analytics

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsMiscSpawn starts the recommendations refresh and the subagent-cache scan
// (spawn_utils.spawn_detached, stdio DEVNULL), at below-normal priority.
var SsMiscSpawn = StSpawnDetachedBackground

// SsMiscGuard runs fn with dbcore.SsMiscAbort turned into a silent return.
func SsMiscGuard(fn func()) { platform.CatchAs[dbcore.SsMiscAbort](fn) }

func SsMiscNowS() float64 { return float64(settings.SsMiscNow().UnixNano()) / 1e9 }

// SsMiscChildEnv is os.environ.copy() with TOKEN_OPTIMIZER_RUNTIME set, the
// hook marker popped and one token variable set (the recs / scan children).
func SsMiscChildEnv(c *settings.SsCtx, tokenVar, token string) []string {
	env := platform.SetEnv(ledger.SsMiscBaseEnv(c), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	return platform.SetEnv(env, tokenVar, token)
}
