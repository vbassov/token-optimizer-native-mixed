//go:build windows

package main

// fl_spawn_windows.go: the command st_run.go starts detached after a native
// Stop or SessionEnd.

import "os"

// flWorkerArgv is `toidx flush-worker` of this binary (fl_main_windows.go),
// or the Python worker `<pythonw> measure.py session-end-flush-worker ...`
// when the native one is switched off (TOKEN_OPTIMIZER_NATIVE_FLUSH=0), this
// binary's path is unknown, or this process already runs below a flush
// worker (no respawn).
func flWorkerArgv(pythonw, measure, root string, workerArgs []string) []string {
	python := append([]string{pythonw, measure, "session-end-flush-worker"}, workerArgs...)
	if rgSwitchOff("FLUSH") || os.Getenv(flMarkerEnv) != "" {
		return python
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return python
	}
	argv := []string{exe, "flush-worker", "--python", pythonw, "--measure", measure, "--root", root, "--"}
	return append(argv, workerArgs...)
}
