//go:build windows

package keepwarm

// ss_eh_misc_sys_windows.go: the Windows primitives the housekeeping blocks
// of ensure-health need: subprocess.Popen with explicit creation flags,
// shutil.which, CreateProcess's search for a bare program name,
// msvcrt.locking(fd, LK_NBLCK, 1) on byte 0, and
// lease_candidate_cleanup.owner_is_gone.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"golang.org/x/sys/windows"
)

// SsWinPathExt is os.getenv("PATHEXT") or shutil's default, split.
func SsWinPathExt(c *settings.SsCtx) []string {
	src, _ := c.Env.Getenv("PATHEXT")
	if src == "" {
		src = ".COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC"
	}
	var out []string
	for _, e := range strings.Split(src, ";") {
		if e != "" {
			out = append(out, e)
		}
	}
	return out
}

func SsWinPathDirs(c *settings.SsCtx) []string {
	p, _ := c.Env.Getenv("PATH")
	if p == "" {
		return nil
	}
	return strings.Split(p, ";")
}

func SsWinNeedCwd(c *settings.SsCtx) bool {
	_, set := c.Env.Getenv("NoDefaultCurrentDirectoryInExePath")
	return !set
}

func SsWinIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// ssWinSearchExe is CreateProcess(NULL, "<name> ...")'s search: ".exe" is
// appended to a name without an extension, then the current directory, the
// system directories, the Windows directory and PATH are tried in order.
func ssWinSearchExe(c *settings.SsCtx, name string) (string, bool) {
	if filepath.Ext(name) == "" {
		name += ".exe"
	}
	var dirs []string
	if SsWinNeedCwd(c) {
		if cwd, err := os.Getwd(); err == nil {
			dirs = append(dirs, cwd)
		}
	}
	if sys, err := windows.GetSystemDirectory(); err == nil {
		dirs = append(dirs, sys)
	}
	if win, err := windows.GetWindowsDirectory(); err == nil {
		dirs = append(dirs, filepath.Join(win, "System"), win)
	}
	dirs = append(dirs, SsWinPathDirs(c)...)
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if p := filepath.Join(d, name); SsWinIsFile(p) {
			return p, true
		}
	}
	return "", false
}

// SsWinLockByte0 is lseek(fd, 0) + msvcrt.locking(fd, LK_NBLCK, 1): true
// when locked. msvcrt reports every failure as EACCES (busy).
func SsWinLockByte0(f *os.File) bool {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol) == nil
}

// SsWinOwnerIsGone is lease_candidate_cleanup.owner_is_gone(pid) on Windows
// (an unknown answer counts as alive).
func SsWinOwnerIsGone(pid int64) bool {
	if pid <= 0 {
		return false
	}
	if pid > 0xFFFFFFFF {
		pyx.PtQFail("owner pid wider than a DWORD") // ctypes' masking vs ArgumentError: not pinned
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code != 259 // STILL_ACTIVE
}
