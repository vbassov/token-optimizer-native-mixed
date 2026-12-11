package preread

// prr_hook.go: the PreToolUse:Read hook (hooks.json runs
// `run.py skills/token-optimizer/scripts/read_cache.py --quiet` on every Read)
// answered when the plan (prr_plan.go) is certain of the outcome of every step
// read_cache.main takes.
//
// Answered: the allow and deny paths (first reads with their shadow,
// periphery, big non-code preview (prr_bignoncode.go) and re-promoted outline
// (prr_revive.go); re-reads with structure maps, code-map outlines, deltas and
// blocks; .contextignore; binary-ingestion warnings) with every row, file and
// byte they leave behind. What the plan cannot judge exactly is skipped, the
// Read goes through, and the reason is logged: odd shapes of payloads, files,
// store rows and sidecars, text whose Unicode handling may differ.

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	prrScriptRel = "skills/token-optimizer/scripts/read_cache.py"
	// hook_io.read_stdin_hook_input(1_000_000) stops reading at this many bytes.
	prrStdinCap = 1_000_000
	// hook_runtime.BUDGET_PRETOOL: module_runner arms a silent deadline that
	// ends the process with exit code 0 and no output.
	prrBudgetS = 0.75
)

func PrrEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == prrScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

func prrHandOffReason(fallback string) string {
	if codemap.PrrWhy != "" {
		return codemap.PrrWhy
	}
	return fallback
}

// RunPreRead is the Read hook.
func RunPreRead(plan settings.HookPlan) int {
	stdin := platform.HookStdin()
	if stdin == nil {
		return 0
	}
	in := codemap.ReadHookInput(stdin, prrStdinCap+1, codemap.HookStdinSilence, codemap.HookStdinTotal)
	now := time.Now()
	switch {
	case !in.Eof:
		platform.PrrRecordHandOff("stdin", now) // no EOF in time
	case len(in.Buf) >= prrStdinCap:
		platform.PrrRecordHandOff("stdin_big", now)
	case prrNative(in.Buf, now):
		codemap.HookTrace("preread-native")
		return 0
	default:
		platform.PrrRecordHandOff(prrHandOffReason("plan"), now)
	}
	redact.RdHandOffNotice(checkpoint.PtTextStdout(os.Stdout))
	return 0
}
