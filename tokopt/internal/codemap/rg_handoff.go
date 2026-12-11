package codemap

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// RgSafe runs one attempt; a panic (a shape this port did not expect) skips
// the call instead of failing the hook.
func RgSafe(attempt func() bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			platform.PtHandOff("panic")
			ok = false
		}
	}()
	return attempt()
}

// RgNativeStdin reads the hook's stdin like hook_io.read_stdin_hook_input for
// a payload of at most capBytes. in == nil when this process has no stdin.
func RgNativeStdin(capBytes int) *HookInput {
	stdin := platform.HookStdin()
	if stdin == nil {
		return nil
	}
	return ReadHookInput(stdin, capBytes, HookStdinSilence, HookStdinTotal)
}

// RgSkip ends a call the hook does not answer: the reason is logged and
// nothing else happens.
func RgSkip(kind, reason string, now time.Time) int {
	platform.RgRecordHandOff(kind, reason, now)
	if kind == "sessionstart" { // the others do not show a hook's systemMessage reliably
		redact.RdHandOffNotice(checkpoint.PtTextStdout(os.Stdout))
	}
	return 0
}
