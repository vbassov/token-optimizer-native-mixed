package ledger

import (
	"io"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// Monotonic is time.monotonic() in seconds.
func Monotonic(e *store.ColEnv) float64 { return time.Since(e.T0).Seconds() }

// printf is print() to stdout, unless quiet is the caller's concern.
func ColEnvPrint(e *store.ColEnv, s string) {
	if e.Out != nil {
		io.WriteString(e.Out, s+"\n")
	}
}
