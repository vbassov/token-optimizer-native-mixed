//go:build windows

package hookmisc

// fl_main_windows.go: `tokopt flush-worker`, the detached session-end flush
// worker that every Stop and SessionEnd starts (st_run.go builds the command
// with flWorkerArgv, fl_spawn_windows.go). Port of
// lifecycle._run_session_end_flush_worker (the keep-warm arm record and the
// terminal watcher are POSIX-only and inert on Windows, so they are not here).
//
//	tokopt flush-worker --root PLUGIN_ROOT
//	    -- WORKER_ARGS   (--trigger stop|end [--quiet] --defer [--session-id S --transcript-path T])
//
// In order, under a 20 s budget, each step swallowing its own errors:
//
//  1. the flush singleton (session_flush_lock.acquire, fl_lock_windows.go);
//     busy: hook-status "stop_flush" = "skipped: another refresh was already running"
//  2. the 20 s budget: at expiry "stop_flush" names the running step, exit 0
//  3. the 2-minute throttle (_session_refresh_due); a young marker skips 4-6
//  4. collect: deep-backfill markers, `tokopt collect --worker` as a child
//  5. dashboard: no build here; at most every 10 minutes, and only when
//     trends.db changed since the last page, the detached self-heal rebuild
//  6. checkpoint (_flush_capture_checkpoint) with the compact_capture engine,
//     then the retention cleanups (fl_steps_windows.go)
//  7. hook-status "stop_flush" = "ran" / "skipped: ..."
//
// What the worker cannot judge is skipped before anything is written: the whole
// worker when that is decided before the lock is taken, otherwise only that
// step. Reasons go to the native-hook cache's flush-handoffs-<day>.log.
//
// No respawn loop: every process this worker starts carries
// TOKEN_OPTIMIZER_FLUSH_WORKER=1 and a worker that finds it set exits at once.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	flBudget     = 20.0  // _run_session_end_flush_worker(budget_seconds=20)
	flRefreshAge = 120.0 // _session_refresh_due(min_interval_seconds=120)
	flMarkerEnv  = "TOKEN_OPTIMIZER_FLUSH_WORKER"

	flResultRan     = "ran"
	flResultSkipped = "skipped: last refresh and checkpoint were under 2 minutes ago"
	flResultBusy    = "skipped: another refresh was already running"
	flResultBudget  = "budget: the 20 s budget ended during step "
)

// flCtx is one worker run.
type flCtx struct {
	root string   // the plugin root
	args []string // the worker's own arguments

	home string // runtime_env.claude_home()
	snap string // SNAPSHOT_DIR

	end time.Time // wall-clock end of the budget (zero before it starts)

	budget time.Duration // the budget; zero: flBudget (tests shorten it)
	steps  []flStep      // the steps; nil: flCtx.defaultSteps (tests replace them)
}

// flStep is one named step of the flush.
type flStep struct {
	name string
	run  func()
}

func (c *flCtx) defaultSteps() []flStep {
	return []flStep{
		{"collect", c.collect}, {"dashboard", c.dashboard}, {"checkpoint", c.checkpoint},
		{"quality-cache", c.qualityCache}, {"archives", c.archives}, {"stores", c.stores},
		{"orphans", c.orphans}, {"leftovers", c.leftovers}, {"events", c.events}, {"trends", c.trends},
		{"transcript-index", c.transcriptIndex}, {"tool-loading", c.toolLoading},
	}
}

// flLog notes why the worker or a step was skipped.
func flLog(reason string) { platform.RgRecordHandOff("flush", reason, time.Now()) }

func flParseArgs(argv []string) (*flCtx, bool) {
	c := &flCtx{}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			c.args = append([]string(nil), argv[i+1:]...)
			break
		}
		if i+1 >= len(argv) {
			return nil, false
		}
		if a != "--root" {
			return nil, false
		}
		c.root = argv[i+1]
		i++
	}
	return c, c.root != ""
}

// RunFlushWorker is the entry of `tokopt flush-worker`. It always exits 0.
func RunFlushWorker(argv []string) int {
	if os.Getenv(flMarkerEnv) != "" {
		flLog("respawn_refused") // started below a flush worker: never run a second one
		return 0
	}
	c, ok := flParseArgs(argv)
	if !ok {
		flLog("args")
		return 0
	}
	if why := c.blocker(); why != "" {
		flLog("worker " + why)
		return 0
	}
	platform.PluginRoot = c.root
	c.run()
	return 0
}

// blocker is why the whole worker is skipped ("" = it runs).
func (c *flCtx) blocker() string {
	if !platform.LocalHost() {
		return "not_local" // _remote_lean_profile and the cloud paths
	}
	var ok bool
	if c.home, ok = platform.ClaudeHome(); !ok {
		return "claude_home"
	}
	if c.snap, ok = platform.SnapshotDir(); !ok {
		return "snap_dir"
	}
	return ""
}

// flChildEnv is this process's environment plus the no-respawn marker.
func flChildEnv(extra ...string) []string {
	env := platform.SetEnv(os.Environ(), flMarkerEnv, "1")
	for i := 0; i+1 < len(extra); i += 2 {
		env = platform.SetEnv(env, extra[i], extra[i+1])
	}
	return env
}

// run is _run_session_end_flush_worker(args) after the routing.
func (c *flCtx) run() {
	lock := flAcquireLock(c.snap)
	if lock == nil {
		c.status("stop_flush", flResultBusy)
		return
	}
	// The budget: at its end the status names the step that was running, then
	// the process exits 0. finish decides once who writes the status.
	var step atomic.Value
	step.Store("start")
	var finished atomic.Bool
	finish := func() bool { return finished.CompareAndSwap(false, true) }
	budget, steps := c.budget, c.steps
	if budget <= 0 {
		budget = time.Duration(flBudget * float64(time.Second))
	}
	if steps == nil {
		steps = c.defaultSteps()
	}
	exited := make(chan struct{}) // closed only when checkpoint.PtDeadlineExit returns (a test)
	c.end = time.Now().Add(budget)
	dl := time.AfterFunc(time.Until(c.end), func() {
		if !finish() {
			return
		}
		c.status("stop_flush", flResultBudget+step.Load().(string))
		_, _ = io.WriteString(os.Stderr, checkpoint.PtDeadlineNotice)
		checkpoint.PtDeadlineExit()
		close(exited)
	})
	result := flResultRan
	func() {
		defer func() {
			if r := recover(); r != nil {
				result = "error: " + flPanicName(r)
			}
		}()
		if !flRefreshDue(c.snap) {
			result = flResultSkipped
			return
		}
		for _, s := range steps {
			step.Store(s.name)
			s.run()
		}
	}()
	if !finish() {
		// The budget ran out: its timer writes the status and exits the
		// process; only a test's checkpoint.PtDeadlineExit returns and gets here.
		<-exited
		lock.release()
		return
	}
	dl.Stop()
	lock.release()
	c.status("stop_flush", result)
}

func flPanicName(r any) string {
	switch x := r.(type) {
	case pyx.Unsure:
		return "native port unsure: " + x.Why
	case error:
		return x.Error()
	}
	return fmt.Sprint(r)
}

// flRefreshDue is _session_refresh_due(120).
func flRefreshDue(snap string) bool {
	marker := filepath.Join(snap, ".last-session-end-refresh")
	st, err := os.Stat(marker)
	switch {
	case err == nil:
		if platform.Now()-float64(st.ModTime().UnixNano())/1e9 < flRefreshAge {
			return false
		}
	case !os.IsNotExist(err):
		return true // OSError: prefer correctness over staleness
	}
	if os.MkdirAll(snap, 0o777) != nil {
		return true
	}
	_ = flTouch(marker)
	return true
}

// flTouch is Path.touch(): bump the times of an existing file, else create it.
func flTouch(path string) error {
	now := time.Now()
	if os.Chtimes(path, now, now) == nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// flSure runs a planning step; false when the port cannot judge it (any
// panic, a pyx.Fail included). Nothing it calls may write.
func flSure(name string, f func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			flLog("step " + name + ": " + flPanicName(r))
			ok = false
		}
	}()
	f()
	return true
}

// flSwallow is `try: f() except Exception: pass`.
func flSwallow(f func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			raised = true
		}
	}()
	f()
	return false
}

// flEnv is a fresh quality environment (measure's paths, os.environ, now).
func flEnv() *platform.Env {
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		pyx.Fail("quality environment")
	}
	return e
}
