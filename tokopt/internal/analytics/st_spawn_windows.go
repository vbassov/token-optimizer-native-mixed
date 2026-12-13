//go:build windows

package analytics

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// StSpawnDetached is spawn_detached(argv, stdin/stdout/stderr=DEVNULL, cwd,
// env): DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_BREAKAWAY_FROM_JOB
// | CREATE_NO_WINDOW, retried once without the breakaway flag. false when
// neither start worked (the caller logs the failure like _log_spawn_failure).
func StSpawnDetached(argv, env []string, cwd string) bool {
	return stSpawnDetachedFlags(argv, env, cwd, 0)
}

// stBelowNormalPriority is BELOW_NORMAL_PRIORITY_CLASS.
const stBelowNormalPriority = 0x00004000

// StSpawnDetachedBackground is StSpawnDetached for a long background job (the
// recommendations refresh, the subagent-cache scan): the process runs at
// below-normal priority, so the sessions and hooks running beside it keep the
// CPU first.
func StSpawnDetachedBackground(argv, env []string, cwd string) bool {
	return stSpawnDetachedFlags(argv, env, cwd, stBelowNormalPriority)
}

func stSpawnDetachedFlags(argv, env []string, cwd string, extra uint32) bool {
	flags := uint32(quality.PtQDetachedProcess|quality.PtQNewProcessGroup|quality.PtQBreakawayFromJob|quality.PtQCreateNoWindow) | extra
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

// StLogSpawnFailure is trends._log_spawn_failure(msg): one line in
// <snapshot>/logs/spawn-failures.log.
func StLogSpawnFailure(snap, msg string) {
	dir := filepath.Join(snap, "logs")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	_ = platform.AppendLog(filepath.Join(dir, "spawn-failures.log"),
		[]byte(time.Now().Format("2006-01-02T15:04:05")+" "+msg+"\r\n"), 0o666, collect.BfAppendLogMax+1)
}
