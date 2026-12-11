package collect

// col_bf_spawn_windows.go: the Popen of sessions._spawn_upgrade_drain on
// Windows: stdio DEVNULL, creationflags DETACHED_PROCESS | CREATE_NO_WINDOW
// (no breakaway retry: Python passes exactly these two flags).

import (
	"os/exec"
	"syscall"
)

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
