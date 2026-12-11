package checkpoint

import (
	"bytes"
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const PtDeadlineNotice = "[Token Optimizer] hook budget exceeded; skipping\n"

func StartPtDeadline(total float64, stderr io.Writer) *quality.PtDeadline {
	return StartPtAnswerDeadline(total, stderr, nil, nil)
}

// StartPtAnswerDeadline is StartPtDeadline for a runner that buffers its
// answer: at expiry what the finished handlers said is written to stdout
// (settings.PtAnswer.late) before the process exits.
func StartPtAnswerDeadline(total float64, stderr io.Writer, a *settings.PtAnswer, stdout io.Writer) *quality.PtDeadline {
	d := &quality.PtDeadline{Start: time.Now(), Total: total}
	d.Timer = time.AfterFunc(time.Duration(total*float64(time.Second)), func() {
		_, _ = io.WriteString(stderr, PtDeadlineNotice)
		if a != nil {
			Late(a, stdout)
		}
		PtDeadlineExit()
	})
	return d
}

// PtDeadlineExit ends the process when the runner deadline fires. Tests
// replace it (pt_deadline_test.go): a slow CI machine must not be able to
// exit the test binary from inside a native run.
var PtDeadlineExit = func() { os.Exit(0) }

func Cancel(d *quality.PtDeadline) { d.Timer.Stop() }

// ptTextWriter mirrors Python's text-mode stdout on Windows, which writes
// every "\n" as "\r\n".
type ptTextWriter struct{ w io.Writer }

func (t ptTextWriter) Write(b []byte) (int, error) {
	if _, err := t.w.Write(bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(b), nil
}

func PtTextStdout(w io.Writer) io.Writer { return ptTextWriter{w} }
