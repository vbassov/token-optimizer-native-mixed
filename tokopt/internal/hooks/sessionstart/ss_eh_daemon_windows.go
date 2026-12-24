//go:build windows

package sessionstart

// ss_eh_daemon_windows.go: the dashboard-daemon / scheduler blocks of
// run_ensure_health (skills/token-optimizer/scripts/_measure/lifecycle.py),
// registered with settings.SsEHRegister:
//
//	daemon_revive_first lifecycle._ensure_health_daemon_revive_first
//	lean                _lean = _remote_lean_profile()
//	daemon_update       the daemon-script auto-update block
//	daemon_ensure       daemon._ensure_dashboard_daemon + its three notices
//	keepwarm_repair     cache_policy.keepwarm_scheduler_repair
//	keepwarm_plist      lifecycle._heal_keepwarm_plist_path
//	console_flash       daemon._heal_windows_console_flash
//
// What these blocks cannot judge is skipped (pyx.Fail) before anything is
// written.

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	settings.SsEHRegister("daemon_revive_first", ssEHDaemonReviveFirst)
	settings.SsEHRegister("daemon_prefetch", ssEHDaemonPrefetch)
	settings.SsEHRegister("lean", func(c *settings.SsCtx) { c.Lean = keepwarm.SsDmnRemoteLean(c) })
	settings.SsEHRegister("daemon_update", ssEHDaemonUpdate)
	settings.SsEHRegister("daemon_ensure", ssEHDaemonEnsure)
	settings.SsEHRegister("keepwarm_repair", ssEHKeepwarmRepair)
	settings.SsEHRegister("keepwarm_plist", ssEHKeepwarmPlist)
	settings.SsEHRegister("console_flash", ssEHConsoleFlash)
}

// ssEHDaemonReviveFirst is _ensure_health_daemon_revive_first(): fire a
// detached `tokopt daemon-revive` child (stdio DEVNULL, the hook process's
// environment and cwd) unless remote-lean or sandboxed.
func ssEHDaemonReviveFirst(c *settings.SsCtx) {
	if keepwarm.SsDmnRemoteLean(c) || DmnSandboxed(c) {
		return // noop-remote / noop-sandbox
	}
	argv := quality.DmReviveArgv(c.Plan.Root)
	if argv == nil {
		return
	}
	var env []string
	if len(c.Plan.Env) > 0 {
		env = append([]string(nil), c.Plan.Env...)
	}
	if !ssDmnSpawn(argv, env, "") {
		analytics.StLogSpawnFailure(c.Snap, "SessionStart daemon-revive spawn failed")
	}
}

// ssEHDaemonPrefetch has no Python twin: it starts the one scheduler query
// that daemon_update, daemon_ensure and console_flash read (ssDmnTaskQuery),
// so it runs beside the blocks before them. It writes and prints nothing, and
// it starts nothing when those blocks would not ask: sandboxed, remote-lean,
// opted out or install-failed. A gate it cannot judge just leaves the blocks
// to query for themselves (and meet the same gate there).
func ssEHDaemonPrefetch(c *settings.SsCtx) {
	why := pyx.Why()
	defer func() {
		if recover() != nil {
			pyx.SetWhy(why)
		}
	}()
	if DmnSandboxed(c) || keepwarm.SsDmnRemoteLean(c) ||
		pyx.PtQTruthy(c.ReadConfigFlag("daemon_disabled", false)) || DmnMarkerPresent(c) {
		return
	}
	ssDmnTaskPrefetch()
}

// ssEHDaemonUpdate is the daemon auto-update: an installed task that does not
// start this plugin version's binary is moved to it, and a daemon of an older
// version of this plugin that still serves is replaced.
func ssEHDaemonUpdate(c *settings.SsCtx) {
	if DmnSandboxed(c) || c.Lean {
		return
	}
	ssDmn2MoveTask(c)
	ssDmn2ReplaceStale(c)
}

// ssEHDaemonEnsure is _ensure_dashboard_daemon() and run_ensure_health's
// handling of its result: the no-op outcomes, the marker clear on a
// verified-live daemon, the noop-install-failed systemMessage and a due
// install / restart.
func ssEHDaemonEnsure(c *settings.SsCtx) {
	if DmnSandboxed(c) || keepwarm.SsDmnRemoteLean(c) {
		return // noop-sandbox / noop-remote
	}
	if pyx.PtQTruthy(c.ReadConfigFlag("daemon_disabled", false)) {
		return // noop-disabled
	}
	if DmnMarkerPresent(c) {
		if SsDmnVerifyPort() {
			DmnClearMarker(c)
			return // noop-healthy
		}
		reason, ok := DmnInstallFailedReason(c)
		if !ok || reason == "" { // `_mk_reason or 'reason unknown'`
			reason = "reason unknown"
		}
		c.Print(pyx.Dumps(pyx.Dict{{K: "systemMessage",
			V: "  [Token Optimizer] Dashboard daemon self-heal disabled: " +
				"install failed permanently (" + reason + "). " +
				"Retry: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon"}}, true, false))
		return // noop-install-failed
	}
	// Both are read-only probes: the port is probed while the task query
	// (prefetched by daemon_prefetch) finishes.
	aliveWait := platform.Async(SsDmnVerifyPort)
	installed := ssDmnInstalledNow()
	alive := aliveWait()
	if alive {
		ssDmn2ForgetSilent(c)
	}
	if installed && alive {
		return // noop-healthy
	}
	// A repair is due: _scheduler_install_refused() (noop-sandbox) and the
	// attempt throttle (noop-throttled) both end silently and write nothing,
	// so a throttled attempt is answered here whatever the job check says.
	if ssDmnThrottled(c, "last_daemon_ensure_attempt") {
		return
	}
	// The stamp, then _restart_dashboard_daemon / _install_task_scheduler_daemon
	// ("installed" / "restarted" / "restart-stale" notices).
	ssDmn2EnsureDue(c, installed)
}

// ssEHKeepwarmRepair is keepwarm_scheduler_repair(). On Windows every outcome
// is a silent no-op: no marker -> noop-no-marker; a marker -> the read-only
// consent gate, then noop-gate / noop-unowned / noop-fresh (the repair itself
// is macOS-only, `_normalized_platform() != "Darwin"` -> noop-gate). None of
// them prints or writes, so nothing is left to do here.
func ssEHKeepwarmRepair(c *settings.SsCtx) {}

// ssEHKeepwarmPlist is _heal_keepwarm_plist_path(): a macOS LaunchAgent plist
// rewrite. On Windows the plist (~/Library/LaunchAgents/
// com.token-optimizer.keepwarm.plist) never exists, so the heal is False;
// one that does exist is not handled.
func ssEHKeepwarmPlist(c *settings.SsCtx) {
	if DmnSandboxed(c) {
		return
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.Fail("home for the keep-warm plist")
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", "com.token-optimizer.keepwarm.plist")
	if st, err := os.Stat(plist); err == nil && st.Mode().IsRegular() {
		pyx.Fail("keepwarm_plist_present")
	}
}

// ssEHConsoleFlash is _heal_windows_console_flash(): once per ensure-throttle
// window, re-register a Scheduled Task whose action flashes a console (an old
// Python launcher) or points at nothing.
func ssEHConsoleFlash(c *settings.SsCtx) {
	if DmnResurrectionBlocked(c) {
		return
	}
	if ssDmnNowS()-ssDmnFlagFloat(c, "last_windows_task_action_check") < ssDmnThrottleS(c) {
		return
	}
	if ssDmnTaskHealDue(c) {
		ssDmn2ConsoleFlashHeal(c)
		return
	}
	c.WriteConfigFlag("last_windows_task_action_check", SsDmnNow().Unix())
}

// ssDmnFlagFloat is float(_read_config_flag(key, 0) or 0), 0.0 where float()
// raises.
func ssDmnFlagFloat(c *settings.SsCtx, key string) float64 {
	if f, ok := quality.PtQFloatOrZero(c.ReadConfigFlag(key, int64(0))); ok {
		return f
	}
	return 0
}

// ssDmnTaskHealDue: _heal_windows_task_action(stop_first=True, throttle=True)
// would get past its read-only gates (registered, enabled, a console flasher
// or dead action, the flash-heal attempt throttle).
func ssDmnTaskHealDue(c *settings.SsCtx) bool {
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return false
	}
	if !ssDmnIsConsoleFlasher(command) && !ssDmnIsDeadPath(command) {
		return false
	}
	return !ssDmnThrottled(c, "last_daemon_flash_heal_attempt")
}
