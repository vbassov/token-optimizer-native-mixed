package hookmisc

// rg_guard.go: the retired PreToolUse hook on `mcp__.*`. It denied a repeated
// MCP call, but no hook can know before a call that its answer is the same: a
// status poll was blocked on the call that would have said "done". hooks.json
// no longer lists it; sessions opened before the update and script installs
// still run it, and get no output, which allows the call.

import "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

const rgScriptRel = "skills/token-optimizer/scripts/refetch_guard.py"

func RgEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == rgScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

// RunGuard allows every call.
func RunGuard(settings.HookPlan, []string) int { return 0 }
