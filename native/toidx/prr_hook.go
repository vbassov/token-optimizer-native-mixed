package main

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
)

const (
	prrScriptRel = "skills/token-optimizer/scripts/read_cache.py"
	// hook_io.read_stdin_hook_input(1_000_000) stops reading at this many bytes.
	prrStdinCap = 1_000_000
	// hook_runtime.BUDGET_PRETOOL: module_runner arms a silent deadline that
	// ends the process with exit code 0 and no output.
	prrBudgetS = 0.75
)

func prrEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == prrScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

// prrWhy is the reason the current call was skipped ("" = none noted).
var prrWhy string

// prrHandOff notes a reason unless a more specific one is already set.
func prrHandOff(reason string) {
	if prrWhy == "" {
		prrWhy = reason
	}
}

func prrHandOffReason(fallback string) string {
	if prrWhy != "" {
		return prrWhy
	}
	return fallback
}

// prrRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/preread-handoffs-YYYY-MM-DD.log.
func prrRecordHandOff(reason string, now time.Time) {
	rgRecordHandOff("preread", reason, now)
}

// runPreRead is the Read hook.
func runPreRead(plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil {
		return 0
	}
	in := readHookInput(stdin, prrStdinCap+1, hookStdinSilence, hookStdinTotal)
	now := time.Now()
	switch {
	case !in.eof:
		prrRecordHandOff("stdin", now) // no EOF in time
	case len(in.buf) >= prrStdinCap:
		prrRecordHandOff("stdin_big", now)
	case prrNative(in.buf, now):
		hookTrace("preread-native")
		return 0
	default:
		prrRecordHandOff(prrHandOffReason("plan"), now)
	}
	rdHandOffNotice(ptTextStdout(os.Stdout))
	return 0
}
