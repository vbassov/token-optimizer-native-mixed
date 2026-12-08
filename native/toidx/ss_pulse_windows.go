//go:build windows

package main

// ss_pulse_windows.go: the dashboard-daemon pulse of SessionStart
// (ss_quality.go) and UserPromptSubmit (ups_quality.go) without a Python
// interpreter. The reviver the pulse starts is this binary
// (`toidx daemon-revive`, dmReviveArgv), which needs none: with no interpreter
// known it gets `--python ""` and looks one up itself only when it hands off.
// planDaemonPulse (pt_quality_daemon_windows.go) is shared with PostToolUse and
// PreCompact and still refuses an empty interpreter, so the session hooks
// plan through ssPlanDaemonPulse.

// ssPulseNoInterp stands in for the interpreter only to pass planDaemonPulse's
// check; it is cleared before anything reads it.
const ssPulseNoInterp = "<none>"

// ssPlanDaemonPulse is planDaemonPulse(interp, pluginRoot) that also plans
// the pulse when no interpreter is known.
func (e *ptQEnv) ssPlanDaemonPulse(interp, pluginRoot string) *ptQPulse {
	if interp != "" {
		return e.planDaemonPulse(interp, pluginRoot)
	}
	p := e.planDaemonPulse(ssPulseNoInterp, pluginRoot)
	if p != nil {
		p.interp = ""
	}
	return p
}
