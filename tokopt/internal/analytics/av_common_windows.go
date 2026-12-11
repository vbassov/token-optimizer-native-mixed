//go:build windows

package analytics

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

type AvCtx struct {
	C  *settings.SsCtx   // paths, environment, buffered output
	Db *dbcore.DbCtx     // the dashboard ports
	Sc *keepwarm.McScEnv // subagent cache and usage recommendations
}

// components is measure_components().
func (x *AvCtx) Components() (comps pyx.JsonObj) {
	if settings.SsStructCatch(func() {
		m := settings.NewSSStructM(x.C)
		if m == nil {
			settings.SsStructRaiseNow("Path.cwd() raised")
		}
		comps = m.Measure()
	}) {
		pyx.PtQFail("measure_components raised")
	}
	return comps
}
