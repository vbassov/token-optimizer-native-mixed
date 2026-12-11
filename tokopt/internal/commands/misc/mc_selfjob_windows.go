//go:build windows

package cmdmisc

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// McLogged records a command that could not handle its case: a detached job has
// nowhere else to say it.
func McLogged(command string, code int) int {
	if code == keepwarm.DmExitHandoff {
		platform.RgRecordHandOff("selfjob", command+": "+pyx.AvWhy, time.Now())
	}
	return code
}
