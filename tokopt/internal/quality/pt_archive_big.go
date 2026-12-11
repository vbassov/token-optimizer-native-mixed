package quality

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// PtCompressionLogSure: the redactions inside log_compression_event are
// certain (no custom patterns, status file path known).
func PtCompressionLogSure() bool {
	return !redact.CustomRedactionInPlay() && redact.PtRedactStatusSure()
}
