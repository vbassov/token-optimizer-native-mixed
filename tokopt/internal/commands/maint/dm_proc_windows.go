//go:build windows

package maint

// dm_proc_windows.go: the Windows process flags of the daemon's children
// (subprocess.CREATE_NO_WINDOW: python.exe is a console binary, a spawn without
// the flag flashes a cmd window).

import (
	"os/exec"
	"syscall"
)

const dmCreateNoWindow = 0x08000000

func DmHideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: dmCreateNoWindow}
}
