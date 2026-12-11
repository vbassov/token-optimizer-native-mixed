//go:build windows

package main

// dsh_cli_windows.go: `tokopt dashboard`, cli.py "dashboard":
// _measure/dashboard.py _dispatch_dashboard, the console side of
// generate_standalone_dashboard and _open_dashboard, with
// quality_archive._running_under_hook / _dashboard_hook_budget_seconds /
// _arm_dashboard_selfheal_on_timeout, hook_runtime.HookDeadline,
// lifecycle._spawn_detached_dashboard_selfheal / _dashboard_selfheal_build_lock,
// selfheal_guard and dashboard_history.save.
//
// The page is the dashboard-build port (db_*.go); --coord-path is
// dsh_audit_windows.go, --serve dsh_serve_windows.go. Where the port is unsure
// (a unit that hands off, a value Go cannot judge) the command runs
// `python measure.py dashboard ...` itself with this process's stdio, after
// releasing what it holds; exit 75 when no interpreter or plugin tree is found.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dshDefaultPort       = 8080
	dshDefaultHost       = "127.0.0.1"
	dshHookBudgetDefault = 20.0  // _DASHBOARD_HOOK_BUDGET_S
	dshSelfhealMaxS      = 600.0 // selfheal_guard._DEFAULT_MAX_SECONDS
	dshSelfhealLockName  = "dashboard.selfheal.build.lock"
)

type dshOpts struct {
	coord    string
	serve    bool
	port     int64
	host     string
	quiet    bool
	force    bool
	choice   any // nil: the persisted window; "all" or int64 from --days
	explicit bool
	cached   bool // open the saved page now and rebuild it in a detached child
}

// dshRun is one `dashboard` command and what a hand-off has to let go of first.
type dshRun struct {
	args  []string
	watch *dshWatch
	lock  *os.File
	guard chan struct{}
}

func runDashboard(args []string) int {
	r := &dshRun{args: args}
	code, why := r.main()
	if why != "" {
		return r.handOff(why)
	}
	return code
}

// main returns the exit code, or the reason it cannot handle this run.
func (r *dshRun) main() (code int, why string) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(pyx.PtQUnsure)
			if !ok {
				panic(p)
			}
			code, why = 0, u.Why
		}
	}()
	o, code, why := dshParse(r.args)
	if code >= 0 || why != "" {
		return code, why
	}
	if o.coord != "" {
		return r.coordPath(o)
	}
	return r.standalone(o)
}

// handOff ends a case this binary does not handle: one line, exit 1.
func (r *dshRun) handOff(why string) int {
	r.releaseLock()
	if r.guard != nil {
		close(r.guard)
		r.guard = nil
	}
	r.stopWatch()
	fmt.Fprintf(os.Stderr, "tokopt dashboard: cannot handle this (%s)\n", strings.ReplaceAll(why, "\n", " "))
	return 1
}

func dshPrint(s string) { _, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), s+"\n") }

// dshParse is the argument scan of _dispatch_dashboard (each index is looked
// at, values included). code >= 0 ends the command; why != "" hands off.
func dshParse(args []string) (o dshOpts, code int, why string) {
	o.port, o.host, code = dshDefaultPort, dshDefaultHost, -1
	for i, a := range args {
		switch {
		case a == "--coord-path" && i+1 < len(args):
			o.coord = args[i+1]
		case a == "--serve":
			o.serve = true
		case a == "--host" && i+1 < len(args):
			o.host, o.serve = args[i+1], true
		case a == "--port" && i+1 < len(args):
			v, valid, sure := pyx.IntStr(args[i+1])
			switch {
			case !sure:
				return o, -1, "a --port value int() may read differently"
			case !valid:
				dshPrint("[Error] Invalid --port value: " + args[i+1])
				return o, 1, ""
			}
			o.port, o.serve = v, true
		}
	}
	if o.serve && (o.port < 1 || o.port > 65535) {
		return o, -1, "a --port socket.bind refuses (OverflowError) or picks at random (0)"
	}
	if o.coord != "" {
		return o, -1, ""
	}
	o.quiet = settings.ContainsStr(args, "--quiet") || settings.ContainsStr(args, "-q")
	o.force = settings.ContainsStr(args, "--force")
	o.cached = settings.ContainsStr(args, "--cached")
	for i, a := range args {
		if a != "--days" || i+1 >= len(args) {
			continue
		}
		if args[i+1] == "all" {
			o.choice, o.explicit = "all", true
			continue
		}
		n, valid, sure := pyx.IntStr(args[i+1])
		if !sure {
			return o, -1, "a --days value int() may read differently"
		}
		if !valid || n < 1 || n > dbMaxDays {
			dshPrint("[Error] --days must be a positive integer or all")
			return o, 1, ""
		}
		o.choice, o.explicit = n, true
	}
	return o, -1, ""
}

// dshContext is the build context of this process; why != "" hands off.
func dshContext() (*dbcore.DbCtx, string) {
	now, err := dbcore.DbClock(os.Getenv)
	if err != nil {
		return nil, "dashboard clock: " + err.Error()
	}
	var c *dbcore.DbCtx
	if err := dbRecover(func() (err error) {
		c, err = dbcore.DbNewCtx(now)
		return err
	}); err != nil {
		return nil, err.Error()
	}
	if c.PluginRoot == "" {
		return nil, "plugin root unknown"
	}
	platform.PtPluginRoot = c.PluginRoot // the reused hook and collect ports read it
	return c, ""
}

// dshResolveChoice is dashboard_history.resolve_days(choice, TRENDS_DB);
// nil is load(RUNTIME_DIR) first.
func dshResolveChoice(c *dbcore.DbCtx, choice any) int {
	switch v := choice.(type) {
	case nil:
		return dbLoadDays(c)
	case int64:
		return int(v)
	}
	return dbAllDays(c)
}

// ---- the standalone page ------------------------------------------------------------

func (r *dshRun) standalone(o dshOpts) (int, string) {
	c, why := dshContext()
	if why != "" {
		return 0, why
	}
	days := dshResolveChoice(c, o.choice)
	c.Days, c.Quiet, c.Force = days, o.quiet, o.force || o.explicit
	if !o.serve && dshUnderHook() {
		budget := dshHookBudget()
		r.watch = dshStartWatch(budget)
		dshNoteHookBounded(r.args, budget)
	}
	selfheal := os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL") == "1"
	if o.cached && !o.serve && !o.quiet && !selfheal {
		return dshOpenCached(c, days), ""
	}
	if selfheal {
		limit := dshSelfhealMaxSeconds() // may hand off: before the lock is taken
		if !r.takeLock(c.SnapshotDir) {
			r.stopWatch()
			return 0, ""
		}
		r.startGuard(c.SnapshotDir, limit)
	}
	var arm func()
	if w := r.watch; w != nil {
		arm = func() { w.add(func() { dshSpawnSelfheal(c, days) }) }
	}
	out, err := dshGenerate(c, arm)
	if errors.Is(err, errDbFallback) {
		return 0, err.Error()
	}
	if err != nil {
		out = ""
	}
	if out != "" && selfheal {
		_ = os.Remove(filepath.Join(c.SnapshotDir, ssDashBackoffName)) // selfheal_guard.clear_backoff
	}
	r.releaseLock()
	r.stopWatch()
	if out != "" && o.explicit && os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL") == "" {
		dshSaveHistory(c.RuntimeDir, o.choice)
	}
	switch {
	case out != "" && o.serve:
		return dshServe(c, out, o.port, o.host), ""
	case out != "" && !o.quiet:
		dshOpen(out)
	}
	if out == "" {
		return 1, ""
	}
	return 0, ""
}

// dshGenerate is generate_standalone_dashboard on the dashboard-build units:
// the page path, "" for Python's None, errDbFallback (wrapped) for a hand-off.
// arm runs where Python arms the self-heal of a hook run (after the throttle).
func dshGenerate(c *dbcore.DbCtx, arm func()) (string, error) {
	if missing := c.Registry().Missing(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not ported yet: %s", errDbFallback, strings.Join(missing, ", "))
	}
	var path string
	err := dbRecover(func() (err error) {
		path, err = dshGeneratePage(c, arm)
		return err
	})
	return path, err
}

func dshFallback(err error) error {
	if errors.Is(err, errDbFallback) {
		return err
	}
	return fmt.Errorf("%w: %v", errDbFallback, err)
}

func dshGeneratePage(c *dbcore.DbCtx, arm func()) (string, error) {
	dbResolveDays(c)
	if dbThrottled(c) {
		return c.DashboardPath, nil
	}
	if arm != nil {
		arm()
	}
	version, err := dbcore.DbVersion(c)
	if err != nil {
		return "", dshFallback(err)
	}
	if dbOnDiskIsNewer(c.DashboardPath, version) {
		if !c.Quiet {
			dshPrint("  [Token Optimizer] Skipping dashboard write: the on-disk dashboard was written by a newer version than this build (v" + version + ").")
		}
		return c.DashboardPath, nil
	}
	built, err := dbBuild(c, nil)
	if err != nil {
		return "", dshFallback(err)
	}
	if len(built.Failed) > 0 {
		return "", dshFallback(errors.New(dshFailures(built)))
	}
	html, err := dbRender(dbAssets(), built.Data)
	if err != nil {
		return "", dshFallback(err)
	}
	remote := ""
	if !c.Quiet {
		// hint_python() and _display_path(Path(__file__).resolve()); unsure before the write
		// Once measure.py is gone the hint names tokopt, and measure.py is never resolved.
		if dbcore.RpScriptGone(c.PluginRoot, "measure.py") {
			remote = c.DisplayPath(settings.RpBinPath(c.PluginRoot)) + " dashboard --serve"
		} else {
			remote = "python " + c.DisplayPath(settings.SsMeasurePy(&settings.SsCtx{Plan: settings.HookPlan{Root: c.PluginRoot}})) + " dashboard --serve"
		}
		plan, _ := dbcore.DbGet(built.Data, "plan")
		lines := []string{"  Measuring current token overhead...", "  Collecting usage trends...",
			"  Checking session health...", "  Generating auto-recommendations..."}
		if n := dshRecCount(plan); n > 0 {
			lines = append(lines, fmt.Sprintf("  Found %d auto-recommendations", n))
		}
		lines = append(lines, "  Generating coach data...", "  Analyzing context quality...",
			"  Collecting management data...", "  Collecting per-turn data for recent sessions...")
		dshPrint(strings.Join(lines, "\n"))
	}
	path, ok := dbWriteDashboard(c, html, version)
	if !ok {
		if !c.Quiet {
			dshPrint("  [Error] Failed to write dashboard to any path")
		}
		return "", nil
	}
	if !c.Quiet {
		dshPrint("  Dashboard: " + c.DashboardPath)
		dshPrint("  Local:  " + faAsURI(c.DashboardPath))
		dshPrint("  Remote: " + remote)
	}
	return path, nil
}

func dshFailures(built *dbBuilt) string {
	reasons := make([]string, 0, len(built.Failed))
	for _, why := range built.Failed {
		reasons = append(reasons, why)
	}
	sortStrings(reasons)
	return strings.Join(reasons, "; ")
}

// dshRecCount is the rec_count of generate_auto_recommendations: one
// "- [ ] " item per recommendation, each after a blank line.
func dshRecCount(plan any) int {
	s, _ := plan.(string)
	return strings.Count(s, "\n\n- [ ] ")
}

// dshOpen is _open_dashboard(fallback_filepath=path).
func dshOpen(path string) {
	if dbTurnsDaemonRunning() {
		url := "http://localhost:" + strconv.Itoa(quality.PtQDaemonPort) + "/token-optimizer"
		if faStartFile(url) == nil {
			dshPrint("  Opened: " + url)
		} else {
			dshPrint("\n  Could not auto-open browser. Open manually:\n  " + url)
		}
		return
	}
	if faStartFile(path) != nil {
		dshPrint("\n  Could not auto-open browser. Open manually:")
		dshPrint("  " + faAsURI(path))
	}
}

// dshSaveHistory is dashboard_history.save(RUNTIME_DIR, choice); OSError is ignored.
func dshSaveHistory(runtimeDir string, choice any) {
	v := choice
	if n, ok := choice.(int64); ok {
		v = json.Number(strconv.FormatInt(n, 10))
	}
	path := filepath.Join(runtimeDir, "token-optimizer", "dashboard-history.json")
	dbReplaceFile(path, ".history-*", pyx.JsonDumps(pyx.JsonObj{{K: "days", V: v}}, true, false))
}

// ---- hook detection and the hook budget ------------------------------------------------

// dshUnderHook is _running_under_hook() (sys.argv is this process's argv).
func dshUnderHook() bool {
	if settings.SsHSetEnvOn(os.Getenv("TOKEN_OPTIMIZER_INTERACTIVE")) {
		return false
	}
	if settings.ContainsStr(os.Args, "--hook") {
		return true
	}
	if settings.SsHSetEnvOn(os.Getenv("TOKEN_OPTIMIZER_HOOK")) {
		return true
	}
	if settings.ContainsStr(os.Args, "--user") {
		return false
	}
	return !settings.SsHSetStdinIsTTY()
}

// dshHookBudget is _dashboard_hook_budget_seconds().
func dshHookBudget() float64 {
	v := dshHookBudgetDefault
	if raw := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_HOOK_BUDGET")); raw != "" {
		f, valid, sure := pyx.ParseFloatStr(raw)
		if !sure {
			pyx.PtQFail("dsh_hook_budget_float")
		}
		if valid {
			v = f
		}
	}
	if math.IsNaN(v) {
		return 1 // max(1.0, min(nan, 600.0))
	}
	return max(1, min(v, 600))
}

// dshNoteHookBounded is _note_hook_bounded(): one stderr line unless --quiet.
func dshNoteHookBounded(args []string, budget float64) {
	if settings.ContainsStr(args, "--quiet") || settings.ContainsStr(args, "-q") {
		return
	}
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), "[Token Optimizer] dashboard: stdin is not a terminal, so this run "+
		"is treated as a hook and the rebuild is capped at a "+strconv.FormatFloat(budget, 'g', 6, 64)+
		"s budget; it may be killed before it finishes or opens. Pass --user to force an interactive run.\n")
}

// dshWatch is the HookDeadline of a hook run: when it fires it runs the armed
// callbacks (each bounded to 1 s), writes the notice and exits 0.
type dshWatch struct {
	mu      sync.Mutex
	start   time.Time
	total   float64
	timer   *time.Timer
	onFire  []func()
	stopped bool
}

func dshStartWatch(total float64) *dshWatch {
	w := &dshWatch{start: time.Now(), total: total}
	w.timer = time.AfterFunc(time.Duration(total*float64(time.Second)), w.fire)
	return w
}

func (w *dshWatch) add(fn func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onFire = append(w.onFire, fn)
}

func (w *dshWatch) fire() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	fns := append([]func(){}, w.onFire...)
	w.mu.Unlock()
	for _, fn := range fns {
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = recover() }()
			fn()
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), checkpoint.PtDeadlineNotice)
	os.Exit(0)
}

// stop is _clear_hook_budget: the seconds that were left.
func (w *dshWatch) stop() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
	return w.total - time.Since(w.start).Seconds()
}

func (r *dshRun) stopWatch() {
	if r.watch != nil {
		r.watch.stop()
		r.watch = nil
	}
}

// ---- the detached self-heal --------------------------------------------------------------

// dshSpawnSelfheal is _spawn_detached_dashboard_selfheal(days=days, force=True)
// as the armed callback runs it: claim, then the detached unbounded child
// (this binary), the launch marker naming the child.
func dshSpawnSelfheal(c *dbcore.DbCtx, days int) {
	defer func() { _ = recover() }() // the callback's `except Exception: pass`
	sc := &settings.SsCtx{In: map[string]any{}, Now: time.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	exe, err := os.Executable()
	if err != nil || !ssDashClaim(sc) {
		return
	}
	argv := []string{exe, "dashboard", "--quiet", "--days", strconv.Itoa(days), "--force"}
	env := os.Environ()
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL", "1")
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	marker := filepath.Join(c.SnapshotDir, ssDashHealLock)
	me := strconv.Itoa(os.Getpid())
	pid, err := ssMiscSpawnFlags(argv, env, "", uint32(quality.PtQDetachedProcess|quality.PtQCreateNoWindow), nil)
	if err != nil {
		if data, rerr := os.ReadFile(marker); rerr == nil && pyx.StripSpace(string(data)) == me {
			_ = os.Remove(marker)
		}
		stLogSpawnFailure(c.SnapshotDir, "dashboard self-heal spawn failed: OSError: "+err.Error())
		return
	}
	ssDashReplacePid(marker, me, strconv.Itoa(pid))
}

// dshCachedMaxSeconds bounds the detached rebuild a click starts; a cold build of a long
// history can outrun the self-heal's own 600 s ceiling, which would set a 24 h backoff.
const dshCachedMaxSeconds = "1800"

// dshOpenCached is `dashboard --cached`, the desktop button: it never makes the caller wait
// for a build. A saved page opens at once and a detached child rebuilds it (reload to see
// the new one); with no saved page the child builds and opens it when done.
func dshOpenCached(c *dbcore.DbCtx, days int) int {
	st, err := os.Stat(c.DashboardPath)
	saved := err == nil && st.Mode().IsRegular() && st.Size() >= dbMinValidBytes
	started, running := dshSpawnRebuild(c, days, !saved)
	if saved {
		dshOpen(c.DashboardPath)
		age := c.Now().Sub(st.ModTime()).Round(time.Minute)
		msg := "  Opened the saved dashboard (built " + dshAge(age) + " ago)."
		switch {
		case started:
			msg += " Refreshing it in the background: reload the page in a few minutes."
		case running:
			msg += " A refresh is already running: reload the page in a few minutes."
		}
		dshPrint(msg)
		return 0
	}
	switch {
	case started:
		dshPrint("  Building the dashboard in the background. It opens in your browser when it is ready.")
	case running:
		dshPrint("  The dashboard is already being built. It opens in your browser when it is ready.")
	default:
		dshPrint("  [Error] Could not start the dashboard build.")
		return 1
	}
	return 0
}

func dshAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + " h"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + " days"
}

// dshSpawnRebuild starts the detached rebuild of a click. A person asked for it, so a
// backoff left by a slow hook-started rebuild does not stop it. running: another rebuild
// already holds the claim. open: the child opens the page when it is done.
func dshSpawnRebuild(c *dbcore.DbCtx, days int, open bool) (started, running bool) {
	defer func() {
		if recover() != nil {
			started = false
		}
	}()
	sc := &settings.SsCtx{In: map[string]any{}, Now: time.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	exe, err := os.Executable()
	if err != nil {
		return false, false
	}
	_ = os.Remove(filepath.Join(c.SnapshotDir, ssDashBackoffName))
	if !ssDashClaim(sc) {
		return false, true
	}
	argv := []string{exe, "dashboard", "--days", strconv.Itoa(days), "--force"}
	if open {
		argv = append(argv, "--user")
	} else {
		argv = append(argv, "--quiet")
	}
	env := os.Environ()
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_SELFHEAL_MAX_SECONDS", dshCachedMaxSeconds)
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	marker := filepath.Join(c.SnapshotDir, ssDashHealLock)
	me := strconv.Itoa(os.Getpid())
	pid, err := ssMiscSpawnFlags(argv, env, "", uint32(quality.PtQDetachedProcess|quality.PtQCreateNoWindow), nil)
	if err != nil {
		if data, rerr := os.ReadFile(marker); rerr == nil && pyx.StripSpace(string(data)) == me {
			_ = os.Remove(marker)
		}
		stLogSpawnFailure(c.SnapshotDir, "dashboard rebuild spawn failed: OSError: "+err.Error())
		return false, false
	}
	ssDashReplacePid(marker, me, strconv.Itoa(pid))
	return true, false
}

// takeLock is _dashboard_selfheal_build_lock(): false when another rebuild
// holds it or the lock is unusable (logged, as Python logs it).
func (r *dshRun) takeLock(snap string) bool {
	fail := func(msg string) bool {
		stLogSpawnFailure(snap, "dashboard self-heal lock failed: "+msg)
		return false
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return fail(err.Error())
	}
	f, err := os.OpenFile(filepath.Join(snap, dshSelfhealLockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fail(err.Error())
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return fail("[Errno 22] dashboard self-heal lock is not a regular file")
	}
	if !keepwarm.SsWinLockByte0(f) {
		_ = f.Close()
		return false
	}
	r.lock = f
	return true
}

func (r *dshRun) releaseLock() {
	if r.lock != nil {
		ssWinUnlockByte0(r.lock)
		_ = r.lock.Close()
		r.lock = nil
	}
}

// dshSelfhealMaxSeconds is selfheal_guard.max_seconds().
func dshSelfhealMaxSeconds() float64 {
	f, valid, sure := pyx.ParseFloatStr(os.Getenv("TOKEN_OPTIMIZER_SELFHEAL_MAX_SECONDS"))
	if !sure {
		pyx.PtQFail("dsh_selfheal_max_seconds_float")
	}
	if valid && f > 0 {
		return f
	}
	return dshSelfhealMaxS
}

// startGuard is selfheal_guard.start(SNAPSHOT_DIR): past the wall-clock
// ceiling the child leaves the backoff marker and exits 3. (Windows has no
// peak-RSS reading, so the memory ceiling never applies, as in Python.)
func (r *dshRun) startGuard(snap string, limit float64) {
	stop := make(chan struct{})
	r.guard = stop
	start := time.Now()
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			elapsed := time.Since(start).Seconds()
			if elapsed <= limit {
				continue
			}
			reason := fmt.Sprintf("time %ds > %ds", int64(elapsed), int64(limit))
			if os.MkdirAll(snap, 0o777) == nil {
				_ = os.WriteFile(filepath.Join(snap, ssDashBackoffName), []byte(reason+"\r\n"), 0o666)
			}
			os.Exit(3)
		}
	}()
}
