package codemap

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// RgSkip ends a call the hook does not answer: the reason is logged and
// nothing else happens.
func RgSkip(kind, reason string, now time.Time) int {
	platform.RgRecordHandOff(kind, reason, now)
	if kind == "sessionstart" { // the others do not show a hook's systemMessage reliably
		redact.RdHandOffNotice(platform.PtTextStdout(os.Stdout))
	}
	return 0
}
