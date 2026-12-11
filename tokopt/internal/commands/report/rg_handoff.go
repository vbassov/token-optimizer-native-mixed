package report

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
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// nativeHookRun is one hook's entry.
type nativeHookRun func(plan settings.HookPlan, scriptArgs []string) int

// NativeHookFor picks the entry of the hooks ported in rg_, ch_ and st_
// (nil = none).
func NativeHookFor(scriptRel string, scriptArgs []string) nativeHookRun {
	switch {
	case hookmisc.RgEligible(scriptRel, scriptArgs):
		return hookmisc.RunGuard
	case codemap.ChEligible(scriptRel, scriptArgs):
		return codemap.RunCodemap
	case hookmisc.StEligible(scriptRel, scriptArgs):
		return hookmisc.RunStop
	case sessionstart.SsEligible(scriptRel, scriptArgs):
		return sessionstart.RunSessionStart
	case hookmisc.PfEligible(scriptRel, scriptArgs):
		return hookmisc.RunFanout
	case hookmisc.PcEligible(scriptRel, scriptArgs):
		return hookmisc.RunCompact
	}
	return nil
}
