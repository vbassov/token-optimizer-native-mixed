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
	"path/filepath"
	"strings"
	"time"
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

// rgRecordHandOff appends one "HH:MM:SS reason" line to the day file of kind
// (posttool, preread, prompt, guard, codemap, stop, sessionstart, flush, ...):
// the one hand-off log writer. Best effort, never fails the hook; a day
// file's first line prunes that kind's files older than ptHandOffKeepDays.
func rgRecordHandOff(kind, reason string, now time.Time) {
	dir, ok := hookStateDir()
	if !ok {
		return
	}
	prefix := kind + "-handoffs-"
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
			rgPruneHandOffLogs(dir, prefix, now)
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func rgPruneHandOffLogs(dir, prefix string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
	for _, m := range matches {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
		if len(day) == len("2006-01-02") && day < cutoff {
			_ = os.Remove(m)
		}
	}
}

// rgSafe runs one attempt; a panic (a shape this port did not expect) skips
// the call instead of failing the hook.
func rgSafe(attempt func() bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ptHandOff("panic")
			ok = false
		}
	}()
	return attempt()
}

// rgNativeStdin reads the hook's stdin like hook_io.read_stdin_hook_input for
// a payload of at most capBytes. in == nil when this process has no stdin.
func rgNativeStdin(capBytes int) *hookInput {
	stdin := hookStdin()
	if stdin == nil {
		return nil
	}
	return readHookInput(stdin, capBytes, hookStdinSilence, hookStdinTotal)
}

// rgSkip ends a call the hook does not answer: the reason is logged and
// nothing else happens.
func rgSkip(kind, reason string, now time.Time) int {
	rgRecordHandOff(kind, reason, now)
	if kind == "sessionstart" { // the others do not show a hook's systemMessage reliably
		rdHandOffNotice(ptTextStdout(os.Stdout))
	}
	return 0
}
