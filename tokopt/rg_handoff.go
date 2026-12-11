package main

// rg_handoff.go: the shared front of the guard / codemap / stop ports
// (rg_*, ch_*, st_*): one dispatch entry for hook.go, the hand-off log with a
// per-hook file prefix, and the stdin step every native hook starts with.
//
// A hook reads its payload the way hook_io does (codemap.ReadHookInput), decides in a
// read-only plan and only then writes. Whatever the plan is not certain of it
// leaves alone: no output, no writes, exit 0, and the reason is appended to a
// per-day log next to the PostToolUse one:
//
//	~/.cache/token-optimizer/native-hook/<kind>-handoffs-YYYY-MM-DD.log
//
// where <kind> is guard, codemap or stop.

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// nativeHookRun is one hook's entry.
type nativeHookRun func(plan settings.HookPlan, scriptArgs []string) int

// nativeHookFor picks the entry of the hooks ported in rg_, ch_ and st_
// (nil = none).
func nativeHookFor(scriptRel string, scriptArgs []string) nativeHookRun {
	switch {
	case rgEligible(scriptRel, scriptArgs):
		return runGuard
	case codemap.ChEligible(scriptRel, scriptArgs):
		return codemap.RunCodemap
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
