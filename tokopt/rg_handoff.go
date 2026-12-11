package main

// rg_handoff.go: the shared front of the guard / codemap / stop ports
// (rg_*, ch_*, st_*): one dispatch entry for hook.go, the hand-off log with a
// per-hook file prefix, and the stdin step every native hook starts with.
//
// A hook reads its payload the way hook_io does (readHookInput), decides in a
// read-only plan and only then writes. Whatever the plan is not certain of it
// leaves alone: no output, no writes, exit 0, and the reason is appended to a
// per-day log next to the PostToolUse one:
//
//	~/.cache/token-optimizer/native-hook/<kind>-handoffs-YYYY-MM-DD.log
//
// where <kind> is guard, codemap or stop.

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// nativeHookRun is one hook's entry.
type nativeHookRun func(plan hookPlan, scriptArgs []string) int

// nativeHookFor picks the entry of the hooks ported in rg_, ch_ and st_
// (nil = none).
func nativeHookFor(scriptRel string, scriptArgs []string) nativeHookRun {
	switch {
	case rgEligible(scriptRel, scriptArgs):
		return runGuard
	case chEligible(scriptRel, scriptArgs):
		return runCodemap
	case stEligible(scriptRel, scriptArgs):
		return runStop
	case ssEligible(scriptRel, scriptArgs):
		return runSessionStart
	case pfEligible(scriptRel, scriptArgs):
		return runFanout
	case pcEligible(scriptRel, scriptArgs):
		return runCompact
	}
	return nil
}

// rgSafe runs one attempt; a panic (a shape this port did not expect) skips
// the call instead of failing the hook.
func rgSafe(attempt func() bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			platform.PtHandOff("panic")
			ok = false
		}
	}()
	return attempt()
}

// rgNativeStdin reads the hook's stdin like hook_io.read_stdin_hook_input for
// a payload of at most capBytes. in == nil when this process has no stdin.
func rgNativeStdin(capBytes int) *hookInput {
	stdin := platform.HookStdin()
	if stdin == nil {
		return nil
	}
	return readHookInput(stdin, capBytes, hookStdinSilence, hookStdinTotal)
}

// rgSkip ends a call the hook does not answer: the reason is logged and
// nothing else happens.
func rgSkip(kind, reason string, now time.Time) int {
	platform.RgRecordHandOff(kind, reason, now)
	if kind == "sessionstart" { // the others do not show a hook's systemMessage reliably
		redact.RdHandOffNotice(ptTextStdout(os.Stdout))
	}
	return 0
}
