//go:build windows

package main

// mc_kwtick_windows.go: `toidx keepwarm-tick [--dry-run] [--quiet]`, the
// port of cli.py "keepwarm-tick" -> cache_policy.keepwarm_tick ->
// keepwarm_safety.scheduler_tick (the production path, gate=None).
//
// Native scope: the gate and the single-instance lock. A --dry-run whose
// gate refuses, or whose tick lock another scheduler holds, prints Python's
// summary JSON here. Everything that can ping or book spend hands off
// (exit 75, nothing printed, nothing written, no log rotated):
//
//   - every run without --dry-run (log rotation, recover_pending,
//     keepwarm_detect_realized, compact_keepwarm_sidecar, the pings and the
//     tick observability are not ported);
//   - a --dry-run whose gate allows (latest_terminal_arms,
//     classify_keepwarm_record and the per-session decisions are not ported).
//
// The gate is keepwarm_safety.scheduler_gate exactly: headless_disabled
// (ping process, kill switch, settings opt-out, declined consent, the
// unproved-ping latch), then the platform gap (remote lean profile or a
// runtime other than Claude Code), then the tripwire.

import (
	"path/filepath"

	"golang.org/x/sys/windows"
)

const mcKwTickLockName = ".keepwarm-tick-v2.lock" // _KEEPWARM_TICK_LOCK_NAME

func runKeepwarmTick(args []string) int {
	_, _, rest := dmCLIFlags(args)
	if !containsStr(rest, "--dry-run") {
		return dmExitHandoff
	}
	return mcScWith(args, mcKwTickDry)
}

// mcKwTickDry is keepwarm_tick(dry_run=True) and its print.
func mcKwTickDry(x *mcScEnv, _ []string) int {
	dk := x.dk
	reason := dk.kwHeadlessDisabled()
	if reason == "" && (ssDmnRemoteLean(x.c) || x.e.colDetectRuntime() != "claude") {
		reason = "platform-gap"
	}
	if reason == "" && dk.kwTripwireMode() == "off" {
		reason = "tripwire-off"
	}
	allowed := reason == ""
	if allowed {
		reason = "headless-enabled"
	}
	summary := func(reason string) pyObj {
		return pyObj{{"allowed", allowed}, {"reason", reason}, {"decisions", []any{}},
			{"fired", int64(0)}, {"skipped", int64(0)}, {"errors", int64(0)}}
	}
	lock := dkModOSLock(filepath.Join(x.e.SnapDir, mcKwTickLockName), 0)
	if lock == nil {
		x.line(pyDumps(summary("tick-already-running"), true, false))
		return 0
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, new(windows.Overlapped))
		_ = lock.Close()
	}()
	if allowed {
		ptQFail("keep-warm dry run with the gate open: per-session decisions are not ported")
	}
	x.line(pyDumps(summary(reason), true, false))
	return 0
}
