package checkpoint

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const PtDeadlineNotice = "[Token Optimizer] hook budget exceeded; skipping\n"

func StartPtDeadline(total float64, stderr io.Writer) *platform.Deadline {
	return StartPtAnswerDeadline(total, stderr, nil, nil)
}

// StartPtAnswerDeadline is StartPtDeadline for a runner that buffers its
// answer: at expiry what the finished handlers said is written to stdout
// (settings.PtAnswer.late) before the process exits.
func StartPtAnswerDeadline(total float64, stderr io.Writer, a *settings.PtAnswer, stdout io.Writer) *platform.Deadline {
	d := &platform.Deadline{Start: time.Now(), Total: total}
	d.Timer = time.AfterFunc(time.Duration(total*float64(time.Second)), func() {
		_, _ = io.WriteString(stderr, PtDeadlineNotice)
		if a != nil {
			// On the timer goroutine, off every recover of the runner: a panic
			// would exit 2, which an exec-form hook hands to Claude Code.
			func() {
				defer func() { _ = recover() }()
				Late(a, stdout)
			}()
		}
		PtDeadlineExit()
	})
	return d
}

// PtDeadlineExit ends the process when the runner deadline fires. Tests
// replace it (pt_deadline_test.go): a slow CI machine must not be able to
// exit the test binary from inside a native run.
var PtDeadlineExit = func() { os.Exit(0) }

func Cancel(d *platform.Deadline) { d.Timer.Stop() }
