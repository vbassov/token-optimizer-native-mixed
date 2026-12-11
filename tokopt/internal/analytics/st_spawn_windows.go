//go:build windows

package analytics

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

// StLogSpawnFailure is trends._log_spawn_failure(msg): one line in
// <snapshot>/logs/spawn-failures.log.
func StLogSpawnFailure(snap, msg string) {
	dir := filepath.Join(snap, "logs")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	_ = platform.PtAppendLog(filepath.Join(dir, "spawn-failures.log"),
		[]byte(time.Now().Format("2006-01-02T15:04:05")+" "+msg+"\r\n"), 0o666, collect.ColBfAppendLogMax+1)
}
