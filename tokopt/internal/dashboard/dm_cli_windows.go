//go:build windows

package dashboard

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"golang.org/x/sys/windows"
)

// dmCLICommand runs fn; a pyx.Fail anywhere discards its output, says why and
// exits 1.
func dmCLICommand(name string, args []string, fn func(c *settings.SsCtx, args []string) int) int {
	fail := func(why string) int {
		_, _ = io.WriteString(platform.TextStdout(os.Stderr), "tokopt "+name+": cannot handle this ("+why+")\n")
		return 1
	}
	root, rest := keepwarm.DmCLIFlags(args)
	c, ok := keepwarm.DmCLIContext(root)
	if !ok {
		return fail("no home, data dir or plugin root")
	}
	code, why := dmCLIGuard(c, rest, fn)
	if why != "" {
		return fail(why)
	}
	_, _ = io.WriteString(platform.TextStdout(os.Stdout), c.Out.String())
	_, _ = io.WriteString(platform.TextStdout(os.Stderr), c.Err.String())
	return code
}

func dmCLIGuard(c *settings.SsCtx, args []string, fn func(c *settings.SsCtx, args []string) int) (code int, why string) {
	if err := platform.CatchSkip(func() { code = fn(c, args) }); err != nil {
		return 0, platform.SkipWhy(err)
	}
	return code, ""
}

func RunSetupDaemon(args []string) int {
	return dmCLICommand("setup-daemon", args, dmSetupDaemon)
}

func dmSetupDaemon(c *settings.SsCtx, args []string) int {
	dry := settings.ContainsStr(args, "--dry-run")
	uninstall := settings.ContainsStr(args, "--uninstall")
	only := settings.ContainsStr(args, "--this-install-only")

	refused := false
	if uninstall {
		refused = sessionstart.DmnSandboxed(c)
	} else {
		refused = sessionstart.Dmn2SchedulerRefused(c)
	}
	if refused {
		detail := ""
		if !uninstall && !sessionstart.DmnSandboxed(c) {
			detail = sessionstart.Dmn2JobPointsElsewhere(c)
		}
		if detail != "" {
			detail = " (existing job: " + detail + ")"
		}
		c.Print("[Token Optimizer] setup-daemon " + cmdmisc.DmSchedulerRefusal + detail)
		return 1
	}

	if uninstall {
		cmdmisc.DmUninstallDaemon(c, only, dry)
		if !dry {
			if !c.WriteConfigFlag("daemon_disabled", true) {
				c.Print("[Error] The opt-out was not saved, so a later session may install the daemon again: " + settings.ConfigNotWritten)
				return 1
			}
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
	c.WriteConfigFlag("daemon_disabled", false)
	_ = os.Remove(filepath.Join(c.Snap, sessionstart.DmnThrash))

	// sessionstart.Dmn2Install is the soft_fail=True installer: its failures are on c.err,
	// and the one silent failure is a held install lock. Here (soft_fail=False)
	// they go to stdout and exit 1.
	before := c.Err.Len()
	ok, exc := sessionstart.Dmn2Install(c, host)
	if exc != nil {
		c.Warn("[Token Optimizer] setup-daemon failed: " + exc.Error() + "\n")
		return 1
	}
	if !ok {
		failure := c.Err.String()[before:]
		if failure == "" {
			failure = "[Error] Another setup-daemon is already running.\n" +
				"  Lock file: " + filepath.Join(c.Snap, sessionstart.Dmn2LockName) + "\n" +
				"  If you're sure no other run is active, remove the lock and retry.\n"
		}
		rest := c.Err.String()[:before]
		c.Err.Reset()
		c.Err.WriteString(rest)
		c.Out.WriteString(failure)
		return 1
	}
	sessionstart.DmnClearMarker(c)
	return 0
}

// dmPersistHost is _persist_dashboard_host(persist).
func dmPersistHost(c *settings.SsCtx, persist bool) string {
	host := sessionstart.Dmn2EffectiveHost(c) // warns about an invalid value
	raw, ok := c.Env.Getenv("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	if !ok {
		raw = store.EnvOr(c.Env, "TOKEN_OPTIMIZER_HOST")
	}
	switch raw = pyx.StripSpace(raw); raw {
	case "127.0.0.1", "localhost", "0.0.0.0":
		if !persist {
			break
		}
		path := filepath.Join(c.Snap, sessionstart.SsDmn2HostName)
		err := os.MkdirAll(c.Snap, 0o777)
		if err == nil {
			err = os.WriteFile(path, []byte(raw+"\r\n"), 0o600)
		}
		if err != nil {
			c.Warn("[Token Optimizer] Warning: could not persist dashboard host to " + path + ": " + err.Error() + "\n")
		}
	}
	return host
}

func dmInstallDryRun(c *settings.SsCtx, host string) {
	c.Print("[Token Optimizer] Dry run (Windows). Would install:\n")
	c.Print("  A tiny web server that makes your dashboard available at:")
	c.Print("    " + sessionstart.SsDmn2URL + "\n")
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
	c.Print("    " + filepath.Join(c.Snap, sessionstart.SsDmn2TokenName))
	c.Print("    Scheduled Task: " + quality.PtQDaemonTaskName + "\n")
	c.Print("  No changes written.")
}

func RunDaemonRevive(args []string) int {
	return dmCLICommand("daemon-revive", args, dmDaemonRevive)
}

func dmDaemonRevive(c *settings.SsCtx, _ []string) int {
	status := func() (status string) {
		defer func() {
			if r := recover(); r != nil {
				if _, is := r.(pyx.Unsure); is {
					panic(r) // dmCLICommand says why
				}
				status = "exception:panic"
			}
		}()
		return sessionstart.Dmn2EnsureDashboardDaemon(c, true)
	}()
	// The last outcome, one overwritten line.
	if os.MkdirAll(c.Snap, 0o777) == nil {
		_ = os.WriteFile(filepath.Join(c.Snap, "daemon-revive-last.json"),
			[]byte(pyx.Dumps(pyx.Dict{{K: "ts", V: sessionstart.SsDmnNow().Unix()}, {K: "status", V: status}}, true, false)), 0o666)
	}
	return 0
}

// RunDaemonStatus is the identity probe of the daemon port: DAEMON_RUNNING
// (exit 0), DAEMON_FOREIGN or DAEMON_NOT_RUNNING (exit 1).
func RunDaemonStatus([]string) int {
	status := dmProbeStatus([]string{"127.0.0.1", "::1"}, strconv.Itoa(sessionstart.Dmn2Port))
	_, _ = io.WriteString(platform.TextStdout(os.Stdout), status+"\n")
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
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(sessionstart.SsDmn2Magic)+8)))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if err != nil {
				continue
			}
			if strings.TrimSpace(string(body)) == sessionstart.SsDmn2Magic {
				return "DAEMON_RUNNING"
			}
		}
		status = "DAEMON_FOREIGN"
	}
	return status
}
