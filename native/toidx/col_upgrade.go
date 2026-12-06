package main

// col_upgrade.go: `toidx upgrade-drain [--quiet]`, the detached child that
// colSpawnUpgradeDrain starts (cli.py: `measure.py upgrade-drain` ->
// sessions._run_upgrade_drain(quiet="--quiet" in args)).
//
// The child inherits TOKEN_OPTIMIZER_UPGRADE_DRAIN=1, and colRunUpgradeDrain
// forces drain "full" as well, so colUpgradeDrainEnd only marks the drain done
// and never spawns another child. On a hand-off the native work is rolled back
// and `python measure.py upgrade-drain [--quiet]` runs in its place, with the
// same environment (Python's drain child never spawns either).

import (
	"os"
	"time"
)

// runColUpgradeDrain is the entry of `toidx upgrade-drain`: exit 0 when the
// drain ran natively (or another drain held the lock), else Python's exit code.
func runColUpgradeDrain(args []string) int {
	quiet := false
	for _, a := range args {
		if a == "--quiet" {
			quiet = true
		}
	}
	ptPluginRoot = exFindPluginRoot() // prices.json, measure.py for hints and the fallback
	e, ok := newColEnvLive(time.Now())
	if ok {
		e.Quiet = quiet
		logf := func(m string) { colLogHandoff(e, "upgrade-drain: "+m) }
		if colDispatchRun(logf, func() { colRunUpgradeDrain(e, 0) }) {
			return 0
		}
	}
	return colUpgradeDrainPython(quiet)
}

// colUpgradeDrainPython runs Python's upgrade-drain in this process's place.
func colUpgradeDrainPython(quiet bool) int {
	argv, err := colBfPythonDrainArgv()
	if err != nil {
		if snap, ok := ptSnapshotDir(); ok {
			colBfLogSpawnFailure(snap, "upgrade drain hand-off failed: "+err.Error())
		}
		return 1
	}
	if !quiet {
		argv = argv[:len(argv)-1] // without --quiet
	}
	env := unsetEnv(os.Environ(), "TOKEN_OPTIMIZER_HOOK")
	env = setEnv(env, "TOKEN_OPTIMIZER_UPGRADE_DRAIN", "1")
	return colBfRunHidden(argv, env)
}
