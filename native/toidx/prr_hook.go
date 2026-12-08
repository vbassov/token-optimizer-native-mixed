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
	"path/filepath"
	"strings"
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
// ~/.cache/token-optimizer/native-hook/preread-handoffs-YYYY-MM-DD.log
// (best effort, never fails the hook; day files older than 30 days go).
func prrRecordHandOff(reason string, now time.Time) {
	dir, ok := hookStateDir()
	if !ok {
		return
	}
	const prefix = "preread-handoffs-"
	path := filepath.Join(dir, prefix+now.Format("2006-01-02")+".log")
	line := now.Format("15:04:05") + " " + strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return '_'
		}
		return r
	}, reason) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
			cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
			for _, m := range matches {
				day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
				if len(day) == len("2006-01-02") && day < cutoff {
					_ = os.Remove(m)
				}
			}
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// runPreRead is the Read hook.
func runPreRead(plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil || os.Getenv("TOKEN_OPTIMIZER_NATIVE_PREREAD") == "0" {
		return 0
	}
	in := readHookInput(stdin, prrStdinCap+1, hookStdinSilence, hookStdinTotal)
	now := time.Now()
	ptPluginRoot = plan.root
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
