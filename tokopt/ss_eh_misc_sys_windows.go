//go:build windows

package main

// ss_eh_misc_sys_windows.go: the Windows primitives the housekeeping blocks
// of ensure-health need: subprocess.Popen with explicit creation flags,
// shutil.which, CreateProcess's search for a bare program name,
// msvcrt.locking(fd, LK_NBLCK, 1) on byte 0, and
// lease_candidate_cleanup.owner_is_gone.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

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

// ssWinWhich is shutil.which(name) is not None for a bare name on Windows.
func ssWinWhich(c *settings.SsCtx, name string) bool {
	exts := keepwarm.SsWinPathExt(c)
	files := []string{}
	lname := strings.ToLower(name)
	hasExt := false
	for _, e := range exts {
		if strings.HasSuffix(lname, strings.ToLower(e)) {
			hasExt = true
		}
	}
	if hasExt {
		files = append(files, name)
	} else {
		for _, e := range exts {
			files = append(files, name+e)
		}
	}
	dirs := keepwarm.SsWinPathDirs(c)
	if keepwarm.SsWinNeedCwd(c) {
		dirs = append([]string{"."}, dirs...)
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, f := range files {
			if keepwarm.SsWinIsFile(filepath.Join(d, f)) {
				return true
			}
		}
	}
	return false
}

// ssWinUnlockByte0 is msvcrt.locking(fd, LK_UNLCK, 1) at offset 0.
func ssWinUnlockByte0(f *os.File) {
	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}
