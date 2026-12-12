//go:build windows

package quality

// pt_quality_daemon_windows.go: measure._daemon_midsession_pulse() (daemon.py
// 6082-6205), the dashboard-daemon liveness pulse quality_cache_gate runs
// first on a due quality tick, with
// runtime._daemon_snapshot_sandboxed / _compute_home_redirected /
// _real_account_home (runtime.py 118-225), _daemon_install_failed_marker_state
// (daemon.py 4028), lifecycle._write_config_flag (3471, under _config_lock),
// _verify_daemon_port (daemon.py 3594, retries=1, timeout 1 s, no sleep),
// _daemon_service_installed (5809: schtasks /Query) and the detached
// `tokopt daemon-revive` spawn (spawn_utils.spawn_detached).
//
// PlanDaemonPulse is read-only and settles every early return (sandbox,
// tombstone, opt-out, install-failed marker, the 60 s probe throttle).
// StartDaemonPulse does the rest: stamp the probe time, probe the port, check
// the scheduled task (both in the background), and its finish stamps the
// revive time and spawns the reviver.

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	PtQDaemonPort        = 24842
	PtQDaemonMagic       = "token-optimizer-dashboard-v1"
	PtQDaemonTaskName    = "TokenOptimizerDashboard"
	PtQCreateNoWindow    = 0x08000000
	PtQDetachedProcess   = 0x00000008
	PtQNewProcessGroup   = 0x00000200
	PtQBreakawayFromJob  = 0x01000000
	ptQConfigLockTimeout = 0.075
)

// PtQPulse is a due probe (nil from PlanDaemonPulse: the pulse returns
// early and touches nothing).
type PtQPulse struct {
	snap          string
	measurePy     string
	reviveSeconds int64
}

// HomeRedirected is runtime._compute_home_redirected().
func HomeRedirected(e *platform.Env) bool {
	if pyx.StripSpace(store.EnvOr(e, "TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER")) == "1" {
		return false
	}
	real, err := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	if err != nil || real == "" {
		return false
	}
	home, _ := platform.UserHome()
	if home == "" {
		pyx.Fail("Path.home() without USERPROFILE")
	}
	norm := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		return strings.ToLower(filepath.Clean(p))
	}
	if norm(home) == norm(real) {
		return false
	}
	if a, err1 := filepath.EvalSymlinks(home); err1 == nil {
		if b, err2 := filepath.EvalSymlinks(real); err2 == nil && strings.EqualFold(a, b) {
			return false
		}
	}
	sa, err1 := os.Stat(home)
	sb, err2 := os.Stat(real)
	if err1 == nil && err2 == nil && os.SameFile(sa, sb) {
		return false
	}
	return true
}

// PlanDaemonPulse: nil when _daemon_midsession_pulse returns before any
// write (noop-sandbox / -tombstoned / -disabled / -install-failed /
// pulse-throttled).
func PlanDaemonPulse(e *platform.Env, pluginRoot string) *PtQPulse {
	if pyx.StripSpace(store.EnvOr(e, "TOKEN_OPTIMIZER_SNAPSHOT_DIR")) != "" || HomeRedirected(e) {
		return nil // noop-sandbox (frozen at measure import)
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		pyx.Fail("snapshot dir this port cannot resolve")
	}
	if _, err := os.Stat(filepath.Join(snap, ".daemon-thrash")); err == nil {
		return nil // noop-tombstoned
	}
	if pyx.PtQTruthy(ReadConfigFlag(e, "daemon_disabled", false)) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(snap, ".daemon-install-failed")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return nil // "unknown" counts as present
	}
	probe := IntEnv(e, "TOKEN_OPTIMIZER_DAEMON_PULSE_PROBE", 60)
	if last, ok := PtQFloatOrZero(ReadConfigFlag(e, "last_daemon_midsession_probe", int64(0))); ok {
		if float64(e.Now.UnixNano())/1e9-last < float64(probe) {
			return nil // pulse-throttled
		}
	}
	measurePy, err := RpEvalPluginScript(pluginRoot, "measure.py") // its directory once it is gone
	if err != nil {
		pyx.Fail("measure.py path")
	}
	if a, err := filepath.Abs(measurePy); err == nil {
		measurePy = a
	}
	return &PtQPulse{snap: snap, measurePy: measurePy,
		reviveSeconds: IntEnv(e, "TOKEN_OPTIMIZER_DAEMON_PULSE_REVIVE", 300)}
}

// writeConfigFlag is _write_config_flag(key, value) (int values here).
func writeConfigFlag(e *platform.Env, key string, value int64, remaining func() float64) {
	cfgPath := ConfigPath(e)
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	l := platform.NewPtLeaseOS(filepath.Join(dir, ".config.lease"), ptQConfigLockTimeout, true)
	l.Deadline = platform.LeaseDeadline(remaining)
	if !l.Acquire() {
		return
	}
	defer l.Release()
	cfg := pyx.Dict{}
	f := platform.ReadJSONOrSkip(cfgPath, false)
	if f.State == platform.JsonFileOK {
		if o, ok := f.V.(pyx.Dict); ok {
			cfg = o
		}
	} else if f.State == platform.JsonFileBadUTF8 {
		return // UnicodeDecodeError is not caught there: the write is abandoned
	}
	cfg = JsonObjSet(cfg, key, value)
	body := strings.ReplaceAll(JsonDumpsIndent(cfg, true), "\n", "\r\n") + "\r\n"
	if f.State == platform.JsonFileOK && string(f.Raw) == body {
		return // the file already holds these bytes
	}
	_ = platform.WriteStringAtomic(cfgPath, body, 0o600)
}

// PtQVerifyDaemonPort is _verify_daemon_port(timeout_seconds=1, retries=1,
// retry_sleep=0).
func PtQVerifyDaemonPort() bool {
	addr := "127.0.0.1:" + strconv.Itoa(PtQDaemonPort)
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequest("GET", "http://"+addr+"/__to_ping", nil)
	if err != nil {
		return false
	}
	req.Host = addr
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false // urllib raises HTTPError (a URLError): the attempt fails
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return false
	}
	return pyx.StripSpace(strings.ToValidUTF8(string(body), "�")) == PtQDaemonMagic
}

// PtQServiceInstalled is _daemon_service_installed("Windows").
func PtQServiceInstalled() bool {
	cmd := exec.Command("schtasks", "/Query", "/TN", PtQDaemonTaskName)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: PtQCreateNoWindow}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		return false
	}
}

// ptQPulseProbe is what the pulse learns from outside: the port answered,
// else whether the scheduled task exists.
type ptQPulseProbe struct {
	alive, installed bool
}

// StartDaemonPulse is the probe-due part of the pulse, in two halves. Now:
// stamp the probe time, then start the probes (port, then the scheduled task
// when the port is dead: up to 2 s + 5 s) in the background; they read and
// write nothing of ours. finish waits for them and does the rest: the revive
// throttle, its stamp and the reviver spawn. The caller does its own work in
// between and calls finish before the hook answers, so every write still
// happens, and the hook takes the longer of the two instead of their sum.
// What moves is when the revive stamp and the spawn happen: after the
// caller's work instead of before it. Neither touches what that work writes
// (the stamp is its own key, written under the config lease).
func StartDaemonPulse(e *platform.Env, p *PtQPulse, remaining func() float64) (finish func()) {
	now := time.Now()
	writeConfigFlag(e, "last_daemon_midsession_probe", now.Unix(), remaining)
	probe := platform.Async(func() ptQPulseProbe {
		if PtQVerifyDaemonPort() {
			return ptQPulseProbe{alive: true}
		}
		return ptQPulseProbe{installed: PtQServiceInstalled()}
	})
	return func() { runDaemonPulseTail(e, p, remaining, now, probe()) }
}

// runDaemonPulseTail is the pulse after its probes.
func runDaemonPulseTail(e *platform.Env, p *PtQPulse, remaining func() float64, now time.Time, probe ptQPulseProbe) {
	if probe.alive {
		return
	}
	if probe.installed {
		if last, ok := PtQFloatOrZero(ReadConfigFlag(e, "last_daemon_midsession_revive", int64(0))); ok &&
			float64(now.UnixNano())/1e9-last < float64(p.reviveSeconds) {
			return // revive-throttled
		}
	}
	writeConfigFlag(e, "last_daemon_midsession_revive", now.Unix(), remaining)
	root := p.measurePy // <root>/skills/token-optimizer/scripts/measure.py
	for i := 0; i < 4; i++ {
		root = filepath.Dir(root)
	}
	argv := DmReviveArgv(root)
	if argv == nil {
		return
	}
	flags := uint32(PtQDetachedProcess | PtQNewProcessGroup | PtQBreakawayFromJob | PtQCreateNoWindow)
	spawn := func(fl uint32) error {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: fl}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	if err := spawn(flags); err != nil {
		if err2 := spawn(flags &^ PtQBreakawayFromJob); err2 != nil {
			logDir := filepath.Join(p.snap, "logs")
			if os.MkdirAll(logDir, 0o777) == nil {
				if f, err := os.OpenFile(filepath.Join(logDir, "spawn-failures.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666); err == nil {
					_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " daemon-revive spawn failed\r\n")
					_ = f.Close()
				}
			}
		}
	}
}
