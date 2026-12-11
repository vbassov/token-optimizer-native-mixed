//go:build windows

package main

// dm_cli_windows.go: the daemon commands run outside a hook:
//
//	tokopt setup-daemon [--dry-run] [--uninstall] [--this-install-only]
//	tokopt daemon-revive
//	tokopt daemon-status
//
// (daemon.py _setup_daemon_cli / setup_daemon / _uninstall_task_scheduler_daemon,
// cli.py "daemon-revive" and "daemon-status"). Install, ensure, heal and restart
// are the SessionStart port's (ss_dmn2_windows.go); this file only adds the
// command surface around them. All take --plugin-root. Where the port refuses
// to guess (pyx.PtQFail) the command says why and exits 1.

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

// dmSchedulerRefusal is measure._SCHEDULER_REFUSAL.
const dmSchedulerRefusal = "refused: HOME is redirected away from this account's real home, or this " +
	"account's existing Token Optimizer job belongs to a different install " +
	"(another CLAUDE_CONFIG_DIR or data dir); scheduler jobs are per account. " +
	"Run `setup-daemon --uninstall` from the install that owns it first, or set " +
	"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER=1 to override"

// dmCLIFlags takes --plugin-root out of args.
func dmCLIFlags(args []string) (root string, rest []string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--plugin-root" && i+1 < len(args) {
			i++
			root = args[i]
			continue
		}
		rest = append(rest, args[i])
	}
	return
}

// dmCLIContext is the context the daemon helpers need outside a hook.
func dmCLIContext(root string) (*ssCtx, bool) {
	now := time.Now()
	e, ok := ptQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	if root == "" {
		root = exFindPluginRoot()
	}
	if root == "" {
		return nil, false
	}
	platform.PtPluginRoot = root
	return &ssCtx{in: map[string]any{}, now: now, plan: hookPlan{root: root},
		home: e.ClaudeDir, snap: snap, env: e, stderr: os.Stderr}, true
}

// dmCLICommand runs fn; a pyx.PtQFail anywhere discards its output, says why and
// exits 1.
func dmCLICommand(name string, args []string, fn func(c *ssCtx, args []string) int) int {
	fail := func(why string) int {
		_, _ = io.WriteString(ptTextStdout(os.Stderr), "tokopt "+name+": cannot handle this ("+why+")\n")
		return 1
	}
	root, rest := dmCLIFlags(args)
	c, ok := dmCLIContext(root)
	if !ok {
		return fail("no home, data dir or plugin root")
	}
	code, why := dmCLIGuard(c, rest, fn)
	if why != "" {
		return fail(why)
	}
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	return code
}

func dmCLIGuard(c *ssCtx, args []string, fn func(c *ssCtx, args []string) int) (code int, why string) {
	if err := platform.CatchSkip(func() { code = fn(c, args) }); err != nil {
		return 0, platform.SkipWhy(err)
	}
	return code, ""
}

// dmReviveArgv is the detached `daemon-revive` child of the SessionStart and
// mid-session pulses: this binary (nil under `go test`: a test binary must never
// start itself).
func dmReviveArgv(root string) []string {
	exe, err := os.Executable()
	if err != nil || testing.Testing() {
		return nil
	}
	return []string{exe, "daemon-revive", "--plugin-root", root}
}

// ---- setup-daemon -----------------------------------------------------------

func runSetupDaemon(args []string) int {
	return dmCLICommand("setup-daemon", args, dmSetupDaemon)
}

func dmSetupDaemon(c *ssCtx, args []string) int {
	dry := containsStr(args, "--dry-run")
	uninstall := containsStr(args, "--uninstall")
	only := containsStr(args, "--this-install-only")

	refused := false
	if uninstall {
		refused = ssDmnSandboxed(c)
	} else {
		refused = ssDmn2SchedulerRefused(c)
	}
	if refused {
		detail := ""
		if !uninstall && !ssDmnSandboxed(c) {
			detail = ssDmn2JobPointsElsewhere(c)
		}
		if detail != "" {
			detail = " (existing job: " + detail + ")"
		}
		c.Print("[Token Optimizer] setup-daemon " + dmSchedulerRefusal + detail)
		return 1
	}

	if uninstall {
		dmUninstallDaemon(c, only, dry)
		if !dry {
			c.writeConfigFlag("daemon_disabled", true)
		} else {
			c.Print("  [Token Optimizer] (dry run: sticky opt-out NOT written -- " +
				"the daemon will be reinstalled at next SessionStart. Run " +
				"`setup-daemon --uninstall` without --dry-run to opt out for good.)")
		}
		return 0
	}

	host := dmPersistHost(c, !dry)
	if dry {
		dmInstallDryRun(c, host)
		return 0
	}
	// An explicit install is an explicit opt-in.
	c.writeConfigFlag("daemon_disabled", false)
	_ = os.Remove(filepath.Join(c.snap, ssDmnThrash))

	// ssDmn2Install is the soft_fail=True installer: its failures are on c.err,
	// and the one silent failure is a held install lock. Here (soft_fail=False)
	// they go to stdout and exit 1.
	before := c.err.Len()
	ok, exc := ssDmn2Install(c, host)
	if exc != nil {
		c.Warn("[Token Optimizer] setup-daemon failed: " + exc.Error() + "\n")
		return 1
	}
	if !ok {
		failure := c.err.String()[before:]
		if failure == "" {
			failure = "[Error] Another setup-daemon is already running.\n" +
				"  Lock file: " + filepath.Join(c.snap, ssDmn2LockName) + "\n" +
				"  If you're sure no other run is active, remove the lock and retry.\n"
		}
		rest := c.err.String()[:before]
		c.err.Reset()
		c.err.WriteString(rest)
		c.out.WriteString(failure)
		return 1
	}
	ssDmnClearMarker(c)
	return 0
}

// dmPersistHost is _persist_dashboard_host(persist).
func dmPersistHost(c *ssCtx, persist bool) string {
	host := ssDmn2EffectiveHost(c) // warns about an invalid value
	raw, ok := c.env.Getenv("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	if !ok {
		raw = store.EnvOr(c.env, "TOKEN_OPTIMIZER_HOST")
	}
	switch raw = pyx.StripSpace(raw); raw {
	case "127.0.0.1", "localhost", "0.0.0.0":
		if !persist {
			break
		}
		path := filepath.Join(c.snap, ssDmn2HostName)
		err := os.MkdirAll(c.snap, 0o777)
		if err == nil {
			err = os.WriteFile(path, []byte(raw+"\r\n"), 0o600)
		}
		if err != nil {
			c.Warn("[Token Optimizer] Warning: could not persist dashboard host to " + path + ": " + err.Error() + "\n")
		}
	}
	return host
}

func dmInstallDryRun(c *ssCtx, host string) {
	c.Print("[Token Optimizer] Dry run (Windows). Would install:\n")
	c.Print("  A tiny web server that makes your dashboard available at:")
	c.Print("    " + ssDmn2URL + "\n")
	c.Print("  What it does:")
	c.Print("    - Registers a per-user Scheduled Task (no UAC / admin rights needed)")
	c.Print("    - Starts automatically when you log into Windows")
	c.Print("    - Launched hidden by the Scheduled Task (tokopt.exe of this plugin)")
	if host == "0.0.0.0" {
		c.Print("    - Network mode: reachable on your LAN (bound 0.0.0.0)")
		c.Print("    - Token auth still required for any change (toggle/disable)")
	} else {
		c.Print("    - Only accessible from your machine (localhost)")
	}
	c.Print("    - Uses ~2MB of memory\n")
	c.Print("  Files it creates:")
	c.Print("    " + filepath.Join(c.snap, ssDmn2TokenName))
	c.Print("    Scheduled Task: " + ptQDaemonTaskName + "\n")
	c.Print("  No changes written.")
}

// ---- uninstall --------------------------------------------------------------

// dmSweepDirSafe is _daemon_sweep_dir_is_safe(dir): a real directory whose
// real path is under the plugin-data base (or is this install's own), so a
// linked "data" child cannot redirect the deletions.
func dmSweepDirSafe(dir, snap, base string) bool {
	lst, err := os.Lstat(dir)
	if err != nil || lst.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	resolved, ok := platform.ResolveExisting(dir)
	if !ok {
		return false
	}
	if strings.EqualFold(resolved, platform.ResolveLoose(snap)) {
		return true
	}
	return ssDmn2RelTo(resolved, platform.ResolveLoose(base))
}

// dmIdentityDirs is _daemon_identity_snapshot_dirs(this_install_only).
func dmIdentityDirs(c *ssCtx, only bool) []string {
	if only {
		return []string{c.snap}
	}
	dirs := []string{c.snap}
	home, ok := platform.ClaudeHome()
	if !ok {
		pyx.PtQFail("claude home for the uninstall sweep")
	}
	base := filepath.Join(home, "plugins", "data")
	entries, _ := os.ReadDir(base)
	for _, entry := range entries {
		if !strings.HasPrefix(strings.ToLower(entry.Name()), "token-optimizer-") {
			continue
		}
		ident := filepath.Join(base, entry.Name())
		data := filepath.Join(ident, "data")
		if dmSweepDirSafe(ident, c.snap, base) && dmSweepDirSafe(data, c.snap, base) {
			dirs = append(dirs, data)
		}
	}
	sort.Strings(dirs)
	seen := map[string]bool{}
	out := dirs[:0]
	for _, d := range dirs {
		key := strings.ToLower(platform.ResolveLoose(d))
		if !seen[key] {
			seen[key] = true
			out = append(out, d)
		}
	}
	return out
}

func dmSchtasksXMLs(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, entry := range entries {
		if ok, _ := filepath.Match("*schtasks-daemon*.xml", strings.ToLower(entry.Name())); ok {
			out = append(out, filepath.Join(dir, entry.Name()))
		}
	}
	return out
}

// dmDaemonFiles are the per-identity artifacts the uninstall deletes.
func dmDaemonFiles(dir string) []string {
	var out []string
	for _, name := range []string{ssDmnScriptName, ssDmnLauncherName, ssDmn2TokenName, ssDmn2HostName} {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// dmTombstone is _write_uninstall_tombstone(dir).
func dmTombstone(c *ssCtx, dir string) {
	path := filepath.Join(dir, ssDmnThrash)
	err := os.MkdirAll(dir, 0o777)
	if err == nil {
		err = os.WriteFile(path, []byte("uninstalled"), 0o666) // _UNINSTALL_TOMBSTONE_MARKER
	}
	if err != nil {
		c.Warn("[Token Optimizer] Warning: could not write uninstall tombstone at " + path + ": " + err.Error() + "\n" +
			"  If the daemon is still running after uninstall, remove the LaunchAgent/task/unit manually.\n")
	}
}

type dmSwept struct {
	dir   string
	items []string
}

// dmUninstallDaemon is _uninstall_task_scheduler_daemon(only, dry).
func dmUninstallDaemon(c *ssCtx, only, dry bool) {
	if dry {
		var would []string
		var per []dmSwept
		for _, dir := range dmIdentityDirs(c, only) {
			var items []string
			for _, p := range dmDaemonFiles(dir) {
				if _, err := os.Stat(p); err == nil {
					items = append(items, p)
				}
			}
			items = append(items, dmSchtasksXMLs(dir)...)
			if len(items) > 0 {
				per = append(per, dmSwept{dir, items})
				would = append(would, items...)
			}
		}
		if len(would) == 0 {
			c.Print("[Token Optimizer] No daemon artifacts found. Nothing to remove.")
			return
		}
		c.Print("[Token Optimizer] Dashboard daemon would be removed.")
		for _, p := range would {
			c.Print("  Would delete: " + p)
		}
		if !only {
			c.Print("  Would sweep all token-optimizer-* identities:")
			for _, s := range per {
				c.Print("    " + s.dir + ": " + strconv.Itoa(len(s.items)) + " file(s)")
			}
		}
		return
	}
	dirs := dmIdentityDirs(c, only) // may hand off: before the first write
	dmTombstone(c, c.snap)          // first, so a racing respawn exits
	var removed, failed []string
	var per []dmSwept
	ssDmn2Schtasks([]string{"/End", "/TN", ptQDaemonTaskName}, 10*time.Second)
	if p := ssDmn2Schtasks([]string{"/Delete", "/TN", ptQDaemonTaskName, "/F"}, 10*time.Second); p.err == nil && !p.missing && p.rc == 0 {
		removed = append(removed, "Scheduled Task: "+ptQDaemonTaskName)
		dbHealthTasksForget(c.snap)
		for _, dir := range dirs {
			dbHealthTasksForget(dir)
		}
	}
	for _, dir := range dirs {
		var items []string
		for _, p := range dmDaemonFiles(dir) {
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if ssDmn2Unlink(p) == nil {
				items = append(items, p)
			} else {
				failed = append(failed, p)
			}
		}
		// The tombstone stays: only a reinstall clears it.
		dmTombstone(c, dir)
		for _, x := range dmSchtasksXMLs(dir) {
			if ssDmn2Unlink(x) == nil {
				items = append(items, x)
			}
		}
		if len(items) > 0 {
			per = append(per, dmSwept{dir, items})
			removed = append(removed, items...)
		}
	}
	// _print_identity_sweep_report
	if len(removed) > 0 {
		c.Print("[Token Optimizer] Dashboard daemon removed.")
		for _, p := range removed {
			c.Print("  Deleted: " + p)
		}
		if len(per) > 0 && !only && len(failed) == 0 {
			c.Print("  Swept all token-optimizer-* identities:")
			for _, s := range per {
				c.Print("    " + s.dir + ": " + strconv.Itoa(len(s.items)) + " file(s)")
			}
		}
	} else if len(failed) == 0 {
		c.Print("[Token Optimizer] No daemon artifacts found. Nothing to remove.")
	}
	if len(failed) > 0 {
		c.Print("  WARNING: " + strconv.Itoa(len(failed)) + " daemon artifact(s) could NOT be removed (permission denied or in use).")
		for _, p := range failed {
			c.Print("    Survived: " + p)
		}
		c.Print("    A surviving daemon-token is a live CSRF secret -- delete these manually, then re-run.")
	}
}

// ---- daemon-revive ----------------------------------------------------------

func runDaemonRevive(args []string) int {
	return dmCLICommand("daemon-revive", args, dmDaemonRevive)
}

func dmDaemonRevive(c *ssCtx, _ []string) int {
	status := func() (status string) {
		defer func() {
			if r := recover(); r != nil {
				if _, is := r.(pyx.PtQUnsure); is {
					panic(r) // dmCLICommand says why
				}
				status = "exception:panic"
			}
		}()
		return ssDmn2EnsureDashboardDaemon(c, true)
	}()
	// The last outcome, one overwritten line.
	if os.MkdirAll(c.snap, 0o777) == nil {
		_ = os.WriteFile(filepath.Join(c.snap, "daemon-revive-last.json"),
			[]byte(pyx.JsonDumps(pyx.JsonObj{{K: "ts", V: ssDmnNow().Unix()}, {K: "status", V: status}}, true, false)), 0o666)
	}
	return 0
}

// ---- daemon-status ----------------------------------------------------------

// runDaemonStatus is the identity probe of the daemon port: DAEMON_RUNNING
// (exit 0), DAEMON_FOREIGN or DAEMON_NOT_RUNNING (exit 1).
func runDaemonStatus([]string) int {
	status := dmProbeStatus([]string{"127.0.0.1", "::1"}, strconv.Itoa(ssDmn2Port))
	_, _ = io.WriteString(ptTextStdout(os.Stdout), status+"\n")
	if status == "DAEMON_RUNNING" {
		return 0
	}
	return 1
}

func dmProbeStatus(hosts []string, port string) string {
	status := "DAEMON_NOT_RUNNING"
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for _, host := range hosts {
		addr := net.JoinHostPort(host, port)
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			// Windows reports a refused loopback connect only after ~2 s, so
			// a timeout is "nothing listening" too (Python says FOREIGN).
			var ne net.Error
			if errors.Is(err, windows.WSAECONNREFUSED) || errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			status = "DAEMON_FOREIGN"
			continue
		}
		_ = conn.Close()
		resp, err := client.Get("http://" + addr + "/__to_ping")
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(ssDmn2Magic)+8)))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if err != nil {
				continue
			}
			if strings.TrimSpace(string(body)) == ssDmn2Magic {
				return "DAEMON_RUNNING"
			}
		}
		status = "DAEMON_FOREIGN"
	}
	return status
}
