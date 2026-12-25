package hookmisc

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// PlanForced plans one `quality-cache --force` of sj against the current state.
// nil: Env.ScanUntil ended the scan.
func PlanForced(e *platform.Env, sj, cachePath string) *checkpoint.PcPost {
	f := &checkpoint.PcPost{E: e, Bootstrap: !quality.PtQExists(cachePath)}
	f.Plan = quality.PlanQualityCacheBody(e, sj, cachePath)
	if f.Plan == nil {
		return nil
	}
	f.Msgs = quality.PlanTickMessages(e, f.Plan)
	f.PlanFollow()
	quality.TickCheckpoints(e, f.Plan, f.FinalResult, f.FinalWrite, true)
	return f
}
