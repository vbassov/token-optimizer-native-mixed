package quality

import (
	"io"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// PtRun is the state of one native run.
type PtRun struct {
	Snap       string
	statusOnce sync.Once
	Stdout     io.Writer
	Stderr     io.Writer
	Dl         *PtDeadline // the runner's deadline (leases wait at most its remaining time)
}

// redactStatus is the first credential_patterns._custom_state() call of the
// process (its status file write).
func (r *PtRun) RedactStatus() {
	r.statusOnce.Do(func() { redact.WriteRedactStatus(time.Now()) })
}

// PtRedactStatusSure: redact.WriteRedactStatus would write (it is certain of
// Python's path and content, and of the custom pattern state redaction
// uses), checked before any native run that redacts.
func PtRedactStatusSure() bool {
	_, why := redact.RdCustomLoad()
	redact.RdNoteFailedLoad(why)
	return why == ""
}

// PtRedactStatusWhy names why PtRedactStatusSure said no.
func PtRedactStatusWhy() string {
	if _, why := redact.RdCustomLoad(); why != "" {
		return why
	}
	return redact.RdWhyStatus
}

// PtDeadline is the runner's HookDeadline: at expiry the process writes the
// notice, gives the late answer (startPtAnswerDeadline) and exits 0.
type PtDeadline struct {
	Start time.Time
	Total float64
	Timer *time.Timer
}

func (d *PtDeadline) Remaining() float64 {
	return min(d.Total, max(0, d.Total-time.Since(d.Start).Seconds()))
}
