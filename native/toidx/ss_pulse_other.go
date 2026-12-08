//go:build !windows

package main

// ss_pulse_other.go: the project targets Windows only; elsewhere the pulse
// hands off as planDaemonPulse does.

func (e *ptQEnv) ssPlanDaemonPulse(interp, pluginRoot string) *ptQPulse {
	return e.planDaemonPulse(interp, pluginRoot)
}
