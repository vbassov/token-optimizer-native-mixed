//go:build windows

package analytics

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const (
	SsRecsLockName  = "usage_recommendations_refresh.lock" // _RECS_LOCK_NAME
	SsRecsToken     = "TO_USAGE_RECS_REFRESH_TOKEN"        // _RECS_TOKEN_ENV
	SsRecsLockStale = 300                                  // _RECS_LOCK_STALE
	ssRecsRefreshS  = 86400                                // _RECS_REFRESH_SECONDS
)

// SsEHRecsFresh is _recs_ensure_fresh(): spawn the detached refresh when the
// usage-recommendations record is missing or older than a day (a
// provisional one: older than the lock's stale age).
func SsEHRecsFresh(c *settings.SsCtx) {
	SsMiscGuard(func() {
		if v, _ := c.Env.Getenv("PYTEST_CURRENT_TEST"); v != "" {
			return
		}
		if rec := ledger.SsRecsReadRecord(c); rec != nil {
			limit := float64(ssRecsRefreshS)
			if p, _ := pyx.JsonObjGet(rec, "provisional"); pyx.PtQTruthy(p) {
				limit = SsRecsLockStale
			}
			mts, _ := pyx.JsonObjGet(rec, "measured_ts")
			var m any = int64(0)
			if pyx.PtQTruthy(mts) {
				m = mts
			}
			if f, st := pyx.FloatAny(m); st == pyx.FloatOK && SsMiscNowS()-f < limit {
				return
			}
		}
		argv := McSelfJob(c, "recommendations", "refresh")
		lock := filepath.Join(c.Snap, SsRecsLockName)
		token, ok := ledger.SsMiscLockAcquire(lock, SsRecsLockStale, SsMiscNowS())
		if !ok {
			return
		}
		if !SsMiscSpawn(argv, SsMiscChildEnv(c, SsRecsToken, token), "") {
			ledger.SsMiscLockRelease(lock, token)
			StLogSpawnFailure(c.Snap, "usage recommendations refresh spawn failed")
		}
	})
}
