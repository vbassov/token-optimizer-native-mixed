//go:build windows

package main

// fl_main_windows.go: `toidx flush-worker`, the detached session-end flush
// worker that every native Stop and SessionEnd starts (st_run.go builds the
// command with flWorkerArgv, fl_spawn_windows.go). Port of
// `measure.py session-end-flush-worker`: keepwarm_safety.run_flush_worker
// (keepwarm_safety.py:765; the keep-warm arm record and the terminal watcher
// are POSIX-only and inert on Windows, so they are not ported) calling
// lifecycle._run_session_end_flush_worker (lifecycle.py:157-300).
//
//	toidx flush-worker [--python PYTHONW] [--measure MEASURE_PY] --root PLUGIN_ROOT
//	    -- WORKER_ARGS   (--trigger stop|end [--quiet] --defer [--session-id S --transcript-path T])
//
// Python's order, its 20 s budget and its per-step error swallowing:
//
//  1. the flush singleton (session_flush_lock.acquire, fl_lock_windows.go);
//     busy: hook-status "stop_flush" = "skipped: another refresh was already running"
//  2. the 20 s budget (HookDeadline: at expiry the process exits 0, no status)
//  3. the 2-minute throttle (_session_refresh_due); a young marker skips 4-6
//  4. collect: deep-backfill markers, the native collect (`toidx collect
//     --worker` as a child, like native_collect.run), its Python hand-off
//  5. dashboard: always Python (another package ports it)
//  6. checkpoint (_flush_capture_checkpoint) with the compact_capture engine,
//     then the retention cleanups (fl_steps_windows.go)
//  7. lock released, then <config>/extensions/post_flush.py (Python, only
//     when such a file may exist)
//  8. hook-status "stop_flush" = "ran" / "skipped: ..." / "timed out: ..."
//
// Whatever this port cannot judge goes to Python before anything is written:
// the whole worker (`measure.py session-end-flush-worker`, detached) when it
// is decided before the lock is taken, otherwise only that step
// (skills/token-optimizer/scripts/flush_worker_steps.py, fl_py_windows.go).
// Reasons go to the native-hook cache's flush-handoffs-<day>.log.
//
// No respawn loop: every process this worker starts carries
// TOKEN_OPTIMIZER_FLUSH_WORKER=1 and a worker that finds it set exits at once;
// neither the Python worker nor flush_worker_steps.py starts a flush worker.

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	flBudget      = 20.0  // _run_session_end_flush_worker(budget_seconds=20)
	flRefreshAge  = 120.0 // _session_refresh_due(min_interval_seconds=120)
	flLockMaxAge  = 120.0 // _acquire_session_end_flush_lock(max_age_seconds=120)
	flMarkerEnv   = "TOKEN_OPTIMIZER_FLUSH_WORKER"
	flStepsScript = "flush_worker_steps.py"

	flResultRan      = "ran"
	flResultSkipped  = "skipped: last refresh and checkpoint were under 2 minutes ago"
	flResultBusy     = "skipped: another refresh was already running"
	flResultTimedOut = "timed out: refresh hit its time budget and resumes next turn"
)

// flOwnPins: the Python this worker mirrors beyond what stPins() already pins
// (lifecycle, continuity, keepwarm_safety, hook_provenance, plugin_env,
// quality_archive, runtime, hook_runtime). A change hands the whole worker to
// Python until the port is checked and the id updated.
var flOwnPins = []struct{ rel, blob string }{
	{"skills/token-optimizer/scripts/_measure/session_flush_lock.py", "dadea5126bb856b43fee7da9fcaf8b30772a1d23"},
	{"skills/token-optimizer/scripts/_measure/lease_candidate_cleanup.py", "87b8e0ceb422b8223ebc85ac74599ace133dc1e6"},
	{"skills/token-optimizer/scripts/_measure/native_collect.py", "d4b4308ba042e49120354522e2e8234b966a5427"},
	{"skills/token-optimizer/scripts/_measure/native_index.py", "a3e81f07a48e7ec792c6b1c730221ef8b3624603"},
	{"skills/token-optimizer/scripts/_measure/cli.py", "8147044025d0f5fbcdca93b3d2f196e494815c22"},
	{"skills/token-optimizer/scripts/archive_result.py", "57c56fa814355ba43d1c70a0149f686bd5fd2ddd"},
	{"skills/token-optimizer/scripts/measure.py", "5d3e80afdc23db0621b0bd7d4297af84ea325b22"},
	{"skills/token-optimizer/scripts/flush_worker_steps.py", "a0fd7f2ad11aaeb7a91535a8f04bf436bfe4d98b"},
}

func flPins() []struct{ rel, blob string } {
	return append(stPins(), flOwnPins...)
}

// flCtx is one worker run.
type flCtx struct {
	python  string   // the detached interpreter (pythonw.exe) the Python worker would run under
	measure string   // measure.py
	root    string   // the plugin root
	args    []string // the worker's own arguments
	script  string   // flush_worker_steps.py next to measure.py

	home string // runtime_env.claude_home()
	snap string // SNAPSHOT_DIR

	end     time.Time // wall-clock end of the budget (zero before it starts)
	pending []string  // Python steps waiting to run, in order
}

// flLog notes a hand-off reason.
func flLog(reason string) { rgRecordHandOff("flush", reason, time.Now()) }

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
		switch a {
		case "--python":
			c.python = argv[i+1]
		case "--measure":
			c.measure = argv[i+1]
		case "--root":
			c.root = argv[i+1]
		default:
			return nil, false
		}
		i++
	}
	// --python and --measure are optional: without them (no Python installed,
	// measure.py gone) the steps that only Python can do are skipped and logged.
	if c.root == "" {
		return nil, false
	}
	scripts := filepath.Join(c.root, "skills", "token-optimizer", "scripts")
	if c.measure != "" {
		scripts = filepath.Dir(c.measure)
	}
	c.script = filepath.Join(scripts, flStepsScript)
	return c, true
}

// runFlushWorker is the entry of `toidx flush-worker`. It always exits 0, like
// cli.py's session-end-flush-worker branch.
func runFlushWorker(argv []string) int {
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
		c.pythonWorker(why)
		return 0
	}
	ptPluginRoot = c.root
	c.run()
	return 0
}

// blocker is why the whole worker must run in Python ("" = native).
func (c *flCtx) blocker() string {
	if rgSwitchOff("FLUSH") {
		return "switch_off"
	}
	if !pinsMatch(c.root, flPins()) {
		return "pins"
	}
	if !ptLocalHost() {
		return "not_local" // _remote_lean_profile and the cloud paths
	}
	var ok bool
	if c.home, ok = ptClaudeHome(); !ok {
		return "claude_home"
	}
	if c.snap, ok = ptSnapshotDir(); !ok {
		return "snap_dir"
	}
	return ""
}

// pythonWorker starts `measure.py session-end-flush-worker WORKER_ARGS`
// detached, as the Stop hook did before this port.
func (c *flCtx) pythonWorker(why string) {
	flLog("worker " + why)
	if c.python == "" || c.measure == "" {
		flLog("worker " + why + ": no interpreter or measure.py, skipped")
		return
	}
	argv := append([]string{c.python, c.measure, "session-end-flush-worker"}, c.args...)
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	if !stSpawnDetached(argv, flChildEnv(), cwd) {
		flLog("worker spawn failed")
	}
}

// flChildEnv is this process's environment plus the no-respawn marker.
func flChildEnv(extra ...string) []string {
	env := setEnv(os.Environ(), flMarkerEnv, "1")
	for i := 0; i+1 < len(extra); i += 2 {
		env = setEnv(env, extra[i], extra[i+1])
	}
	return env
}

// run is _run_session_end_flush_worker(args) after the routing.
func (c *flCtx) run() {
	lock, unsure := flAcquireLock(c.snap, flLockMaxAge)
	if unsure != "" {
		c.pythonWorker("lock " + unsure) // nothing written yet
		return
	}
	if lock == nil {
		c.status("stop_flush", flResultBusy, false)
		return
	}
	dl := startPtDeadline(flBudget, os.Stderr)
	c.end = time.Now().Add(time.Duration(flBudget * float64(time.Second)))
	result := "error: stopped early"
	aborted := false // an exception left the try block: the else branch (post-flush) is skipped
	func() {
		defer func() {
			if r := recover(); r != nil { // Python: `except Exception as exc` records the type and re-raises
				result = "error: " + flPanicName(r)
				aborted = true
			}
		}()
		if !flRefreshDue(c.snap) {
			result = flResultSkipped
		} else {
			result = flResultRan
		}
		if result == flResultRan && c.ranSteps() {
			result = flResultTimedOut
			aborted = true
		}
	}()
	if !aborted {
		// M-5: the lock is released before the extension runs.
		lock.release()
		lock = nil
		if c.postFlushMayExist() {
			c.py([]string{"post-flush"}, true)
		}
	}
	if lock != nil {
		lock.release()
	}
	dl.cancel()
	c.status("stop_flush", result, false)
}

// ranSteps runs the steps of a flush that is due; true when one of them hit
// the time budget (Python's _HookTimeout).
func (c *flCtx) ranSteps() bool {
	for _, step := range []func() bool{
		c.collect,
		c.dashboard,
		c.checkpoint,
		c.qualityCache,
		c.archives,
		c.orphans,
		c.events,
		c.trends,
		c.flush,
	} {
		if step() {
			return true
		}
	}
	return false
}

func flPanicName(r any) string {
	switch x := r.(type) {
	case ptQUnsure:
		return "native port unsure: " + x.why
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
		if ptNow()-float64(st.ModTime().UnixNano())/1e9 < flRefreshAge {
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
// panic, a ptQFail included). Nothing it calls may write.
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
func flEnv() *ptQEnv {
	e, ok := ptQualityEnvLive(time.Now())
	if !ok {
		ptQFail("quality environment")
	}
	return e
}

// postFlushMayExist: _run_post_flush_extensions opens
// <CONFIG_DIR>/extensions/post_flush.py and does nothing more when it is not
// there. CONFIG_DIR is SNAPSHOT_DIR/config (override), <plugin data>/config or
// <claude home>/token-optimizer; every candidate is looked at, so a Python
// process starts whenever the file might exist and decides itself.
func (c *flCtx) postFlushMayExist() bool {
	cands := []string{
		filepath.Join(c.home, "token-optimizer"),
		filepath.Join(c.snap, "config"),
		filepath.Join(filepath.Dir(c.snap), "config"),
	}
	for _, d := range cands {
		_, err := os.Lstat(filepath.Join(d, "extensions", "post_flush.py"))
		if err == nil || !os.IsNotExist(err) {
			return true
		}
	}
	return false
}
