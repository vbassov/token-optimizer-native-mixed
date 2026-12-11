//go:build windows

package main

// st_spawn_windows.go: the Windows pieces of the Stop / SessionEnd port: the
// detached worker spawn (spawn_utils.spawn_detached) and the keep-warm state
// lock
// (hook_provenance._acquire(path, 0, busy=False, nofollow=True), which on
// Windows is msvcrt.locking(fd, LK_NBLCK, 1) on byte 0 of the lock file).

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"golang.org/x/sys/windows"
)

// stSpawnDetached is spawn_detached(argv, stdin/stdout/stderr=DEVNULL, cwd,
// env): DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB
// | CREATE_NO_WINDOW, retried once without the breakaway flag. false when
// neither start worked (the caller logs the failure like _log_spawn_failure).
func stSpawnDetached(argv, env []string, cwd string) bool {
	flags := uint32(quality.PtQDetachedProcess | quality.PtQNewProcessGroup | quality.PtQBreakawayFromJob | quality.PtQCreateNoWindow)
	spawn := func(fl uint32) error {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = env
		cmd.Dir = cwd
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: fl}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	if err := spawn(flags); err == nil {
		return true
	}
	return spawn(flags&^quality.PtQBreakawayFromJob) == nil
}

// stLogSpawnFailure is trends._log_spawn_failure(msg): one line in
// <snapshot>/logs/spawn-failures.log.
func stLogSpawnFailure(snap, msg string) {
	dir := filepath.Join(snap, "logs")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	_ = platform.PtAppendLog(filepath.Join(dir, "spawn-failures.log"),
		[]byte(time.Now().Format("2006-01-02T15:04:05")+" "+msg+"\r\n"), 0o666, colBfAppendLogMax+1)
}

// stStateLock takes the keep-warm state lock <dir>/.keepwarm-pauses-v2.lock
// without waiting. held=false covers both "busy" and "storage unusable", which
// mark_ended treats alike. release must be called when held.
func stStateLock(dir string) (held bool, release func()) {
	path := filepath.Join(dir, ".keepwarm-pauses-v2.lock")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false, nil
	}
	if _, err := os.Lstat(path); err == nil {
		if fst, err := os.Stat(path); err != nil || !fst.Mode().IsRegular() {
			return false, nil // lexists and not a regular file (or not stat-able): unusable
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return false, nil
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return false, nil
	}
	ol := new(windows.Overlapped) // offset 0
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if err != nil {
		_ = f.Close()
		return false, nil
	}
	return true, func() { _ = f.Close() }
}
