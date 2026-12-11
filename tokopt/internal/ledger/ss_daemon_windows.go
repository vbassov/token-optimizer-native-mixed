//go:build windows

package ledger

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsDmnMeasureCLI is _measure_cli() on Windows: `python "<measure.py>"`; the
// tokopt binary once measure.py is gone (settings.RpMeasureCLI).
func SsDmnMeasureCLI(c *settings.SsCtx) string {
	s, ok := settings.RpMeasureCLI(c.Plan.Root)
	if !ok {
		pyx.PtQFail("measure.py path")
	}
	return s
}
