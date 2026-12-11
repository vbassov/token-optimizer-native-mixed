package platform

import (
	"time"
)

// PrrRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/preread-handoffs-YYYY-MM-DD.log.
func PrrRecordHandOff(reason string, now time.Time) {
	RgRecordHandOff("preread", reason, now)
}
