package main

// col_bf_spawn_windows.go: the Popen of sessions._spawn_upgrade_drain on
// Windows: stdio DEVNULL, creationflags DETACHED_PROCESS | CREATE_NO_WINDOW
// (no breakaway retry: Python passes exactly these two flags).

import (
	"errors"
	"os/exec"
	"syscall"
)

// colBfRunHidden runs argv with env without a console window, waits, and
// returns its exit code (1 when it cannot start).
func colBfRunHidden(argv, env []string) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: colBfCreateNoWindow}
	if err := cmd.Run(); err != nil {
		var x *exec.ExitError
		if errors.As(err, &x) {
			return x.ExitCode()
		}
		return 1
	}
	return 0
}

const (
	colBfDetachedProcess = 0x00000008 // subprocess.DETACHED_PROCESS
	colBfCreateNoWindow  = 0x08000000 // subprocess.CREATE_NO_WINDOW
)

// colBfStartDetached starts argv with env and returns the child's pid.
func colBfStartDetached(argv, env []string) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: colBfDetachedProcess | colBfCreateNoWindow}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}
