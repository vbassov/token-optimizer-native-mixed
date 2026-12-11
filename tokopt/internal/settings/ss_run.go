package settings

import (
	"io"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// SsCtx is what the steps share: the payload, the clock, the capture buffers
// of the running subcommand and the runner's budget bookkeeping.
type SsCtx struct {
	In      map[string]any // the hook payload (never nil; empty = Python's {})
	Now     time.Time
	Plan    HookPlan
	Home    string // measure.CLAUDE_DIR
	Snap    string // measure.SNAPSHOT_DIR
	Env     *platform.Env
	Dl      *quality.PtDeadline
	Stderr  io.Writer // the process's real stderr (only the deadline notice goes there)
	Pending int       // _SUBCOMMANDS_PENDING
	Answer  *PtAnswer // _wrapped: every subcommand's stdout, in dispatch order, printed once (pt_answer.go)
	Lean    bool      // run_ensure_health's _lean (_remote_lean_profile), set by the "lean" block

	Settings ssSettingsRW // settings.json read -> write hand-over (ss_settings.go)

	Out strings.Builder // stdout of the running subcommand (print / redirect_stdout)
	Err strings.Builder // stderr of the running subcommand
}

// Print is print(text): text and a newline on the running subcommand's stdout.
func (c *SsCtx) Print(text string) { c.Out.WriteString(text + "\n") }

// Warn is sys.stderr.write(text): diagnostics, they go to the log file.
func (c *SsCtx) Warn(text string) { c.Err.WriteString(text) }

// SsStep is one subcommand: it prints to c.out and writes diagnostics to c.err.
// A step it cannot reproduce exactly calls pyx.PtQFail (the step is skipped).
type SsStep func(c *SsCtx)
