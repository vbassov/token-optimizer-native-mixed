//go:build windows

package hookmisc

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// ssWinSpawnFlags starts argv with the given creation flags, stdin DEVNULL
// and stdout/stderr on out (nil: DEVNULL). It returns the child pid.
func ssWinSpawnFlags(argv, env []string, cwd string, flags uint32, out *os.File) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = cwd
	if out != nil {
		cmd.Stdout, cmd.Stderr = out, out
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

// SsWinUnlockByte0 is msvcrt.locking(fd, LK_UNLCK, 1) at offset 0.
func SsWinUnlockByte0(f *os.File) {
	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}
