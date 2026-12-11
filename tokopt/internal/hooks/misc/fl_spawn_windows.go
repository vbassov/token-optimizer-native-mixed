//go:build windows

package hookmisc

// fl_spawn_windows.go: the command st_run.go starts detached after a Stop or
// SessionEnd.

import "os"

// flWorkerArgv is `tokopt flush-worker` of this binary (fl_main_windows.go).
// nil, nothing to start: this process already runs below a flush worker (no
// respawn), or this binary's path is unknown.
func flWorkerArgv(root string, workerArgs []string) []string {
	if os.Getenv(flMarkerEnv) != "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return nil
	}
	return append([]string{exe, "flush-worker", "--root", root, "--"}, workerArgs...)
}
