package quality

import (
	"io"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// PtRun is the state of one native run.
type PtRun struct {
	Snap       string
	statusOnce sync.Once
	Stdout     io.Writer
	Stderr     io.Writer
	Dl         *platform.PtDeadline // the runner's deadline (leases wait at most its remaining time)
}

// redactStatus is the first credential_patterns._custom_state() call of the
// process (its status file write).
func (r *PtRun) RedactStatus() {
	r.statusOnce.Do(func() { redact.WriteRedactStatus(time.Now()) })
}
