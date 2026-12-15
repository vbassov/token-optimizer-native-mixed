package collect

// col_upgrade.go: `tokopt upgrade-drain [--quiet]`, the detached child that
// colSpawnUpgradeDrain starts (sessions._run_upgrade_drain).
//
// The child inherits TOKEN_OPTIMIZER_UPGRADE_DRAIN=1, and colRunUpgradeDrain
// forces drain "full" as well, so colUpgradeDrainEnd only marks the drain done
// and never spawns another child. A case this binary does not handle rolls the
// work back, logs why and exits 1.

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// RunColUpgradeDrain is the entry of `tokopt upgrade-drain`: exit 0 when the
// drain ran (or another drain held the lock), else 1.
func RunColUpgradeDrain(args []string) int {
	quiet := false
	for _, a := range args {
		if a == "--quiet" {
			quiet = true
		}
	}
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		if snap, ok := platform.SnapshotDir(); ok {
			BfLogSpawnFailure(snap, "upgrade drain: no home or data dir")
		}
		return 1
	}
	e.Quiet = quiet
	quality.ColTSCatchUp = true // as in RunCollect
	logf := func(m string) { colLogHandoff(e, "upgrade-drain: "+m) }
	if colDispatchRun(logf, func() { colRunUpgradeDrain(e, 0) }) {
		return 0
	}
	return 1
}
