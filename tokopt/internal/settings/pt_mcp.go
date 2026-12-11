package settings

import (
	"math"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PtPyFromTimestampISO is datetime.fromtimestamp(t).isoformat() (local time,
// microseconds rounded half to even).
func PtPyFromTimestampISO(t float64) string {
	sec, frac := math.Modf(t)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		sec++
		us -= 1e6
	} else if us < 0 {
		sec--
		us += 1e6
	}
	return pyx.PtPyNowISO(time.Unix(int64(sec), int64(us)*1000))
}
