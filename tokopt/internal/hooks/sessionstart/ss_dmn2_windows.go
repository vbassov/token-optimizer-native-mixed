//go:build windows

package sessionstart

// ss_dmn2_windows.go: the Windows dashboard-daemon REPAIR paths of the
// SessionStart ensure-health blocks (ss_eh_daemon_windows.go), ported from
// skills/token-optimizer/scripts/_measure/:
//
//	lifecycle.py run_ensure_health: the daemon-script auto-update refresh,
//	             the _ensure_dashboard_daemon notices
//	daemon.py    _daemon_install_lock, _get_or_create_daemon_token,
//	             _read_state_file, _persist_dashboard_host(persist=False),
//	             _write_daemon_install_failed_marker, _compose_windows_user_id,
//	             _probe_windows_port_owner, _windows_task_exec_action,
//	             _install_task_scheduler_daemon (soft_fail=True),
//	             _verify_daemon_port() (defaults), _daemon_served_version,
//	             _heal_windows_task_action, _heal_windows_console_flash's task
//	             half, _restart_dashboard_daemon("Windows"),
//	             _apply_daemon_restart_outcome, _ensure_dashboard_daemon
//	runtime.py   _scheduler_install_refused, _scheduler_job_points_elsewhere,
//	             _windows_task_job_paths(_cached), _this_install_roots, _is_under
//	lifecycle.py _pid_is_running / _win_pid_is_running
//
// Where the task's action points is decided in ONE place,
// ssDmn2GoServeAction. Every process start, sleep and socket goes through a
// package var below so unit tests never touch the OS. Anything that has to
// hand off (ptQFail) is decided before the flow's first write.

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"golang.org/x/sys/windows"
)

const (
	Dmn2LockName        = ".setup-daemon.lock"
	ssDmn2LockMaxAge    = 10 * 60 // MAX_LOCK_AGE
	ssDmn2TaskXMLName   = ".schtasks-daemon.xml"
	SsDmn2TokenName     = "daemon-token"
	SsDmn2HostName      = "dashboard-host"
	ssDmn2DashboardName = "dashboard.html"
	ssDmn2JobPathsTTL   = 30 * time.Second // _WINDOWS_TASK_PATHS_TTL_S
	SsDmn2URL           = "http://localhost:24842/token-optimizer"
)

// ssDmn2Proc is a finished subprocess.run of schtasks.
type ssDmn2Proc struct {
	Rc      int
	stderr  string // text=True, errors="replace"
	Missing bool   // FileNotFoundError: no schtasks.exe
	Err     error  // any other OSError, or TimeoutExpired
}

// Seams: tests replace them.
var (
	Dmn2Schtasks         = ssDmn2RunSchtasks      // subprocess.run(["schtasks", ...], capture_output=True, timeout=...)
	ssDmn2Netstat        = ssDmn2RunNetstat       // `netstat -ano` stdout; ok=false: raised or rc != 0
	ssDmn2Health         = ssDmn2GetHealth        // one urlopen(/api/health, timeout=1).read(2048)
	ssDmn2VerifyPortFull = ssDmn2VerifyDaemonPort // _verify_daemon_port() with its defaults
	ssDmn2Sleep          = time.Sleep             // time.sleep
	ssDmn2PidAlive       = Dmn2WinPidRunning      // _win_pid_is_running
	ssDmn2NewToken       = ssDmn2TokenURLSafe     // secrets.token_urlsafe(32)
	ssDmn2PluginData     = platform.PluginDataDir // _RESOLVED_PLUGIN_DATA
	ssDmn2Getpid         = func() int { return os.Getpid() }
)

// ssDmn2GoServeAction is the Scheduled Task's <Exec>: `tokopt serve` from this
// plugin's own binary. No --version: serve reads plugin.json under
// --plugin-root.
func ssDmn2GoServeAction(c *settings.SsCtx) (command, arguments string) {
	args := []string{"serve",
		"--snapshot-dir", `"` + c.Snap + `"`,
		"--port", strconv.Itoa(Dmn2Port),
		"--plugin-root", `"` + c.Plan.Root + `"`}
	return platform.PluginExe(c.Plan.Root), strings.Join(args, " ")
}

func ssDmn2DashboardExists(c *settings.SsCtx) bool {
	_, err := os.Stat(filepath.Join(c.Snap, ssDmn2DashboardName))
	return err == nil
}

// ssDmn2Decode is text=True, errors="replace" (UTF-8 stand-in for the locale
// codec; the texts only reach stderr or an ASCII keyword test).
func ssDmn2Decode(b []byte) string {
	return pyx.SsDmnUniversalNewlines(strings.ToValidUTF8(string(b), "�"))
}

// ssDmn2Run runs name args with CREATE_NO_WINDOW and captured output;
// timeout 0 = none.
func ssDmn2Run(name string, args []string, timeout time.Duration) (stdout []byte, p ssDmn2Proc) {
	if testing.Testing() {
		// A unit test that forgot a seam must never touch the real scheduler.
		panic("ss_dmn2: real " + name + " started from a unit test")
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		return nil, ssDmn2Proc{Missing: errors.Is(err, exec.ErrNotFound), Err: err}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	if timeout > 0 {
		select {
		case werr = <-done:
		case <-time.After(timeout):
			_ = cmd.Process.Kill()
			<-done
			return nil, ssDmn2Proc{Err: errors.New("timed out after " + timeout.String())}
		}
	} else {
		werr = <-done
	}
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			return nil, ssDmn2Proc{Err: werr}
		}
		p.Rc = ee.ExitCode()
	}
	p.stderr = ssDmn2Decode(errb.Bytes())
	return out.Bytes(), p
}

// ssDmn2Sch is Dmn2Schtasks for a write (/End, /Create, /Run): the task query
// prefetched before it no longer holds.
func ssDmn2Sch(args []string, timeout time.Duration) ssDmn2Proc {
	ssDmnTaskForget()
	return Dmn2Schtasks(args, timeout)
}

func ssDmn2RunSchtasks(args []string, timeout time.Duration) ssDmn2Proc {
	_, p := ssDmn2Run("schtasks", args, timeout)
	return p
}

func ssDmn2RunNetstat() (string, bool) {
	out, p := ssDmn2Run("netstat", []string{"-ano"}, 10*time.Second)
	if p.Err != nil || p.Rc != 0 {
		return "", false
	}
	return ssDmn2Decode(out), true
}

func ssDmn2GetHealth() (string, bool) {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(Dmn2Port) + "/api/health")
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false // HTTPError
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if err != nil {
		return "", false
	}
	return strings.ToValidUTF8(string(body), "�"), true
}

// ssDmn2VerifyDaemonPort is _verify_daemon_port() with every default:
// max(TOKEN_OPTIMIZER_DASHBOARD_TIMEOUT // 2, 4) attempts, no timeout, no sleep.
func ssDmn2VerifyDaemonPort(c *settings.SsCtx) bool {
	total := int64(30)
	if raw, ok := c.Env.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMEOUT"); ok {
		if v, valid, sure := pyx.IntStr(raw); valid && sure {
			total = max(0, v)
		}
	}
	retries := max(total/2, 4)
	addr := "127.0.0.1:" + strconv.Itoa(Dmn2Port)
	client := &http.Client{}
	for i := int64(0); i < retries; i++ {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			continue
		}
		_ = conn.Close()
		req, err := http.NewRequest("GET", "http://"+addr+"/__to_ping", nil)
		if err != nil {
			continue
		}
		req.Host = addr
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
		resp.Body.Close()
		if err != nil {
			continue
		}
		return pyx.StripSpace(strings.ToValidUTF8(string(body), "�")) == SsDmn2Magic
	}
	return false
}

// Dmn2WinPidRunning is _win_pid_is_running (unknown counts as running).
func Dmn2WinPidRunning(pid int64) bool {
	if pid > 0xFFFFFFFF {
		return true
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return true
	}
	return code == 259 // STILL_ACTIVE
}

func ssDmn2TokenURLSafe() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Dmn2ReadStateFile is _read_state_file(path).
func Dmn2ReadStateFile(p string) string {
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	if !utf8.Valid(data) {
		pyx.Fail("daemon state file that is not UTF-8") // UnicodeDecodeError escapes the helper
	}
	return pyx.StripSpace(pyx.SsDmnUniversalNewlines(string(data)))
}

// Dmn2EnsureToken is _get_or_create_daemon_token().
func Dmn2EnsureToken(c *settings.SsCtx) string {
	p := filepath.Join(c.Snap, SsDmn2TokenName)
	if t := Dmn2ReadStateFile(p); utf8.RuneCountInString(t) >= 16 {
		return t
	}
	if os.MkdirAll(c.Snap, 0o777) != nil {
		return ""
	}
	tok, err := ssDmn2NewToken()
	if err != nil {
		return ""
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return Dmn2ReadStateFile(p) // lost the race: theirs
		}
		return ""
	}
	_, werr := f.WriteString(tok + "\r\n")
	if cerr := f.Close(); werr != nil || cerr != nil {
		return ""
	}
	return tok
}

// Dmn2EffectiveHost is _persist_dashboard_host(persist=False).
func Dmn2EffectiveHost(c *settings.SsCtx) string {
	raw, ok := c.Env.Getenv("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	if !ok {
		raw = store.EnvOr(c.Env, "TOKEN_OPTIMIZER_HOST")
	}
	if raw = pyx.StripSpace(raw); raw != "" {
		switch raw {
		case "127.0.0.1", "localhost", "0.0.0.0": // _DAEMON_HOST_ALLOWLIST
			return raw
		}
		c.Warn("[Token Optimizer] Ignoring invalid dashboard host " + Dmn2PyRepr(raw) +
			". Allowed: 127.0.0.1, localhost, 0.0.0.0.\n")
	}
	if v := Dmn2ReadStateFile(filepath.Join(c.Snap, SsDmn2HostName)); v != "" {
		return v
	}
	return "127.0.0.1"
}

// ssDmn2WriteInstallFailedMarker is _write_daemon_install_failed_marker(reason).
func ssDmn2WriteInstallFailedMarker(c *settings.SsCtx, reason string) {
	if DmnMarkerPresent(c) {
		return
	}
	p := ssDmnMarkerPath(c)
	err := os.MkdirAll(c.Snap, 0o777)
	if err == nil {
		_ = os.Chmod(c.Snap, 0o700)
		stamp := SsDmnNow().UTC().Format("2006-01-02T15:04:05Z")
		err = os.WriteFile(p, []byte(stamp+" "+reason+"\r\n"), 0o666)
	}
	if err != nil {
		c.Warn("[Token Optimizer] Warning: could not persist the daemon install-failed marker (" + p + "): " +
			err.Error() + ". Failed installs will keep retrying on the normal throttle instead of stopping permanently.\n")
	}
}

// ssDmn2Lock is _daemon_install_lock(soft_fail=True): acquired=false when
// another live owner holds it; err is an OSError the `with` would raise.
//
// A critical section only: the OS lock .setup-daemon.lock.lock is taken first
// (no wait, like the directory) and freed last. An unusable lock file leaves
// the directory alone in charge, as in 6.0.
func ssDmn2Lock(c *settings.SsCtx) (release func(), acquired bool, err error) {
	lockDir := filepath.Join(c.Snap, Dmn2LockName)
	pidFile := filepath.Join(lockDir, "pid")
	if err := os.MkdirAll(c.Snap, 0o777); err != nil {
		return nil, false, err
	}
	osl, busy := platform.OSLockTake(lockDir+".lock", 0)
	if busy {
		return nil, false, nil
	}
	held := false
	defer func() {
		if !held {
			osl.Release()
		}
	}()
	// legacy lock directory: drop after 6.1 (6.0.x binaries know only it).
	if err := os.Mkdir(lockDir, 0o777); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, false, err
		}
		if !ssDmn2ReclaimStale(lockDir, pidFile) {
			return nil, false, nil
		}
		if err := os.Mkdir(lockDir, 0o777); err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil, false, nil
			}
			return nil, false, err
		}
	}
	_ = os.WriteFile(pidFile, []byte(strconv.Itoa(ssDmn2Getpid())), 0o666)
	held = true
	return func() {
		if _, err := os.Stat(pidFile); err == nil {
			_ = hookmisc.SsDmn2Unlink(pidFile)
		}
		_ = hookmisc.SsDmn2Rmdir(lockDir)
		osl.Release()
	}, true, nil
}

// ssDmn2ReclaimStale is _try_reclaim_stale(): a lock whose owner is gone or
// that is older than 10 minutes is removed.
func ssDmn2ReclaimStale(lockDir, pidFile string) bool {
	st, err := os.Stat(lockDir)
	if err != nil {
		return false
	}
	owner := int64(0)
	if data, err := os.ReadFile(pidFile); err == nil && utf8.Valid(data) {
		if v, valid, sure := pyx.IntStr(string(data)); valid && sure {
			owner = v
		}
	}
	age := ssDmnNowS() - float64(st.ModTime().UnixNano())/1e9
	if owner > 0 && ssDmn2PidAlive(owner) && age <= ssDmn2LockMaxAge {
		return false
	}
	if _, err := os.Stat(pidFile); err == nil {
		if hookmisc.SsDmn2Unlink(pidFile) != nil {
			return false
		}
	}
	return hookmisc.SsDmn2Rmdir(lockDir) == nil
}

var ssDmn2JobCache struct {
	set bool
	at  time.Time
	xml string
	ok  bool
}

// ssDmn2CachedTaskXML is the 30 s cache of _windows_task_job_paths_cached
// (kept on the raw query, which is the only input).
func ssDmn2CachedTaskXML() (string, bool) {
	if ssDmn2JobCache.set && time.Since(ssDmn2JobCache.at) < ssDmn2JobPathsTTL {
		return ssDmn2JobCache.xml, ssDmn2JobCache.ok
	}
	x, ok := ssDmnTaskXMLNow()
	ssDmn2JobCache.set, ssDmn2JobCache.at, ssDmn2JobCache.xml, ssDmn2JobCache.ok = true, time.Now(), x, ok
	return x, ok
}

var (
	ssDmn2TagRes = map[string]func() *regexp.Regexp{
		"Command":          pyx.LazyRe(`(?is)<Command>(.*?)</Command>`),
		"Arguments":        pyx.LazyRe(`(?is)<Arguments>(.*?)</Arguments>`),
		"WorkingDirectory": pyx.LazyRe(`(?is)<WorkingDirectory>(.*?)</WorkingDirectory>`),
	}
	ssDmn2SepRe    = pyx.LazyRe(`[\\/]`)
	ssDmn2ArgTokRe = pyx.LazyRe(`"[^"]*"|[^\t\n\x0b\f\r \x1c-\x1f]+`)
	ssDmn2AbsRe    = pyx.LazyRe(`^([A-Za-z]:[\\/]|[\\/])`)
)

// ssDmn2TaskJobPaths is _windows_task_job_paths() (cached).
func ssDmn2TaskJobPaths() []string {
	raw, ok := ssDmn2CachedTaskXML()
	if !ok {
		return nil
	}
	var out []string
	for _, tag := range []string{"Command", "Arguments", "WorkingDirectory"} {
		m := ssDmn2TagRes[tag]().FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		value := pyx.StripSpace(m[1])
		switch tag {
		case "Command":
			segs := ssDmn2SepRe().Split(strings.Trim(value, `"`), -1)
			if strings.HasPrefix(strings.ToLower(segs[len(segs)-1]), "python") {
				continue
			}
			out = append(out, strings.Trim(value, `"`))
		case "Arguments":
			for _, tok := range ssDmn2ArgTokRe().FindAllString(value, -1) {
				out = append(out, strings.Trim(tok, `"`))
			}
		default:
			out = append(out, strings.Trim(value, `"`))
		}
	}
	var abs []string
	for _, p := range out {
		if ssDmn2AbsRe().MatchString(p) {
			abs = append(abs, p)
		}
	}
	return abs
}

// Dmn2RelTo is PureWindowsPath(child).relative_to(parent) succeeding
// (case-insensitive part comparison).
func Dmn2RelTo(child, parent string) bool {
	child, parent = strings.ToLower(filepath.Clean(child)), strings.ToLower(filepath.Clean(parent))
	if child == parent {
		return true
	}
	return strings.HasPrefix(child, strings.TrimRight(parent, `\`)+`\`)
}

// ssDmn2IsUnder is runtime._is_under(child, parent).
func ssDmn2IsUnder(child, parent string) bool {
	if Dmn2RelTo(platform.ResolveLoose(child), platform.ResolveLoose(parent)) {
		return true
	}
	a, err1 := filepath.Abs(child)
	b, err2 := filepath.Abs(parent)
	return err1 == nil && err2 == nil && Dmn2RelTo(a, b)
}

// Dmn2JobPointsElsewhere is _scheduler_job_points_elsewhere() ("" = none).
func Dmn2JobPointsElsewhere(c *settings.SsCtx) string {
	roots := []string{c.Home, c.Home, c.Snap} // CLAUDE_DIR, RUNTIME_DIR, SNAPSHOT_DIR
	pd, ok := ssDmn2PluginData()
	if !ok {
		pyx.Fail("plugin data dir for the scheduler job check")
	}
	if pd != "" {
		roots = append(roots, pd)
	}
	root := DmnMeasurePy(c) // Path(measure.__file__).resolve().parents[3]
	for i := 0; i < 4; i++ {
		root = filepath.Dir(root)
	}
	roots = append(roots, root)
	var paths []string
	for _, p := range ssDmn2TaskJobPaths() {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	for _, p := range paths {
		for _, r := range roots {
			if ssDmn2IsUnder(p, r) {
				return ""
			}
		}
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return "task:" + quality.PtQDaemonTaskName + " -> " + p
		}
	}
	return ""
}

// Dmn2SchedulerRefused is runtime._scheduler_install_refused().
func Dmn2SchedulerRefused(c *settings.SsCtx) bool {
	if DmnSandboxed(c) {
		return true
	}
	if pyx.StripSpace(store.EnvOr(c.Env, "TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER")) == "1" {
		return false
	}
	return Dmn2JobPointsElsewhere(c) != ""
}

// ssDmn2UserID is _compose_windows_user_id() ("" = None).
func ssDmn2UserID(c *settings.SsCtx) string {
	user := pyx.StripSpace(store.EnvOr(c.Env, "USERNAME"))
	if user == "" {
		parts := strings.Split(store.EnvOr(c.Env, "USERPROFILE"), `\`)
		user = pyx.StripSpace(parts[len(parts)-1])
	}
	if user == "" {
		return ""
	}
	domain, computer := pyx.StripSpace(store.EnvOr(c.Env, "USERDOMAIN")), pyx.StripSpace(store.EnvOr(c.Env, "COMPUTERNAME"))
	if domain != "" && strings.ToUpper(domain) != strings.ToUpper(computer) {
		return domain + `\` + user
	}
	return user
}

// ssDmn2PortOwner is _probe_windows_port_owner(DAEMON_PORT) ("" = None).
func ssDmn2PortOwner() string {
	out, ok := ssDmn2Netstat()
	if !ok {
		return ""
	}
	needle := ":" + strconv.Itoa(Dmn2Port)
	for _, line := range pyx.SplitLines(out) {
		if strings.Contains(line, needle) && strings.Contains(strings.ToUpper(line), "LISTENING") {
			pid := "?"
			if parts := strings.Fields(line); len(parts) > 0 {
				pid = parts[len(parts)-1]
			}
			return "pid=" + pid + " (netstat: " + pyx.StripSpace(line) + ")"
		}
	}
	return ""
}

// Dmn2Install is _install_task_scheduler_daemon(soft_fail=True,
// effective_host=host): ok, or exc for what the installer would raise.
func Dmn2Install(c *settings.SsCtx, host string) (ok bool, exc error) {
	if Dmn2SchedulerRefused(c) {
		return false, nil
	}
	fail := func(reason string, lines ...string) (bool, error) {
		if reason != "" {
			ssDmn2WriteInstallFailedMarker(c, reason)
		}
		for _, l := range lines {
			c.Warn(l + "\n")
		}
		return false, nil
	}
	if !ssDmn2EnsureDashboardFile(c) {
		return fail("", "[Error] Dashboard file missing; cannot start daemon.")
	}
	user := ssDmn2UserID(c)
	if user == "" {
		return fail("",
			"[Error] Could not determine Windows username from %USERNAME%.",
			"  Set the USERNAME environment variable and retry.")
	}
	if owner := ssDmn2PortOwner(); owner != "" {
		return fail("",
			"[Error] Port "+strconv.Itoa(Dmn2Port)+" is already bound: "+owner,
			"  Release the port (or run --uninstall if it is our own stale",
			"  daemon), then re-run setup. Reclaim: taskkill /PID <pid> /F")
	}
	Dmn2EnsureToken(c)

	release, acquired, err := ssDmn2Lock(c)
	if err != nil {
		return false, err
	}
	if !acquired {
		return false, nil // another installer holds the lock
	}
	defer release()
	logDir := filepath.Join(c.Snap, "logs")
	if err := os.MkdirAll(c.Snap, 0o777); err != nil {
		return false, err
	}
	if err := os.MkdirAll(logDir, 0o777); err != nil {
		return false, err
	}
	command, arguments := ssDmn2GoServeAction(c)
	xmlPath := filepath.Join(c.Snap, ssDmn2TaskXMLName)
	if err := os.WriteFile(xmlPath, ssDmn2UTF16LEBOM(ssDmn2SchtasksXML(user, command, arguments)), 0o666); err != nil {
		return false, err
	}
	missing := func() (bool, error) {
		return fail("schtasks-missing",
			"[Error] schtasks.exe not found on this system.",
			"  The dashboard daemon needs the Windows Task Scheduler CLI.")
	}
	if p := ssDmn2Sch([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 0); p.Missing {
		return missing()
	} else if p.Err != nil {
		return false, p.Err
	}
	create := ssDmn2Sch([]string{"/Create", "/XML", xmlPath, "/TN", quality.PtQDaemonTaskName, "/F"}, 0)
	if create.Missing {
		return missing()
	} else if create.Err != nil {
		return false, create.Err
	}
	if create.Rc != 0 {
		reason := ""
		if strings.Contains(strings.ToLower(create.stderr), "denied") {
			reason = "schtasks-create-access-denied"
		}
		return fail(reason,
			"[Error] schtasks /Create failed: "+pyx.StripSpace(create.stderr),
			"  Common causes: locked-down enterprise policy blocking task",
			"  creation, or schtasks.exe missing. Try manually with:",
			`    schtasks /Create /XML "`+xmlPath+`" /TN `+quality.PtQDaemonTaskName+` /F`)
	}
	analytics.DbHealthTasksForget(c.Snap)
	if p := ssDmn2Sch([]string{"/Run", "/TN", quality.PtQDaemonTaskName}, 0); p.Err != nil {
		return false, p.Err // not inside the FileNotFoundError guard: it raises
	}
	ssDmn2Sleep(time.Second)
	if ssDmn2VerifyPortFull(c) {
		c.Print("[Token Optimizer] Dashboard server installed and running.\n")
		c.Print("  Bookmark this URL:")
		c.Print("    " + SsDmn2URL + "\n")
		if host == "0.0.0.0" { // _print_daemon_network_note
			c.Print("  Network mode: dashboard reachable on your LAN (bound 0.0.0.0).")
			c.Print("  Token auth still required for any change.\n")
		}
		c.Print("  It updates automatically after every Claude Code session.")
		c.Print("  Starts at logon, so the URL always works.\n")
		c.Print("  To remove: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon --uninstall")
	} else {
		c.Print("[Token Optimizer] Task registered but port not yet reachable.")
		c.Print("  Give it 30s, then open: " + SsDmn2URL)
		c.Print("  Do NOT run --uninstall while it is still coming up.")
		c.Print("  If still unreachable, check daemon logs: " + logDir + `\stderr.log`)
		c.Print("  and task status: schtasks /Query /TN " + quality.PtQDaemonTaskName + " /V /FO LIST")
	}
	return true, nil
}

// ssDmn2MoveTask re-registers an installed task that does not start this
// plugin version's tokopt.exe: the Python daemon left by an older release, an
// older version's binary, or this version's root in the 6.0.x layout
// (platform.LegacyExeRel). It only moves forward, so sessions of two versions cannot
// flip the task back and forth.
func ssDmn2MoveTask(c *settings.SsCtx) {
	if DmnResurrectionBlocked(c) {
		return
	}
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return // not installed, or disabled by the user
	}
	want, _ := ssDmn2GoServeAction(c)
	current := ssDmnCleanCommand(command)
	if platform.SamePath(current, want) || !platform.IsFileFollow(want) {
		return
	}
	version := DmnVersion(c)
	if platform.IsFileFollow(current) {
		// <root>\tokopt\bin\<binary>.exe (platform.LegacyExeRel up to 6.0.x: as deep),
		// where <root> is named after the version.
		have, ok := ssParseSemver(filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(current)))))
		mine, okMine := ssParseSemver(version)
		if ok && okMine && ssSemverGreater(have, mine) {
			return
		}
	}
	const stamp = "last_daemon_move_attempt"
	if Dmn2SchedulerRefused(c) || !ssDmn2DashboardExists(c) || ssDmnThrottled(c, stamp) {
		return
	}
	c.WriteConfigFlag(stamp, SsDmnNow().Unix())
	// The installer refuses a bound port, so the running daemon stops first;
	// an older daemon of this plugin the task did not start survives /End.
	ssDmn2Sch([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
	ssDmn2Sleep(2 * time.Second)
	ssDmn2EndStaleListener(c, version)
	said := c.Out.String()
	ok, err := Dmn2Install(c, Dmn2EffectiveHost(c))
	// The installer's "installed" text must not reach the SessionStart output.
	c.Out.Reset()
	c.Out.WriteString(said)
	if !ok || err != nil {
		ssDmn2Sch([]string{"/Run", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
		return
	}
	c.WriteConfigFlag(stamp, int64(0)) // the throttle holds back failures only
	c.Warn("  [Token Optimizer] Dashboard daemon moved to v" + version + "\n")
}

// ssDmn2HealTaskAction is _heal_windows_task_action(stop_first, throttle).
func ssDmn2HealTaskAction(c *settings.SsCtx, stopFirst, throttle bool) bool {
	if DmnResurrectionBlocked(c) { // includes the sandbox flag
		return false
	}
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return false
	}
	if !ssDmnIsConsoleFlasher(command) && !ssDmnIsDeadPath(command) {
		return false
	}
	if Dmn2SchedulerRefused(c) {
		return false
	}
	if throttle {
		if ssDmnThrottled(c, "last_daemon_flash_heal_attempt") {
			return false
		}
		c.WriteConfigFlag("last_daemon_flash_heal_attempt", SsDmnNow().Unix())
	}
	if stopFirst {
		if p := ssDmn2Sch([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 5*time.Second); p.Err == nil {
			ssDmn2Sleep(2 * time.Second) // let the daemon release DAEMON_PORT
		}
	}
	ok, _ := Dmn2Install(c, Dmn2EffectiveHost(c))
	if !ok && stopFirst {
		// Restore the stopped daemon only when firing the task cannot flash.
		if cur, has, _ := ssDmnTaskAction(); has && !ssDmnIsConsoleFlasher(cur) && !ssDmnIsDeadPath(cur) {
			ssDmn2Sch([]string{"/Run", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
		}
	}
	return ok
}

// ssDmn2FloatEnv is _float_env(key, 2.0).
var ssDmn2FloatRe = pyx.LazyRe(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

func ssDmn2FloatEnv(c *settings.SsCtx, key string, def float64, defRepr string) float64 {
	raw := pyx.StripSpace(store.EnvOr(c.Env, key))
	if raw == "" {
		return def
	}
	if ssDmn2FloatRe().MatchString(raw) {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f < 1e9 {
			return f
		}
	}
	// Anything else, "inf", "nan" and digit underscores included, is not a
	// usable timeout.
	c.Warn("[Token Optimizer] Warning: invalid " + key + "=" + Dmn2PyRepr(raw) + ", using default " + defRepr + "\n")
	return def
}

// ssDmn2PyStr is `str(ver) if ver else None` for a JSON value.
func ssDmn2PyStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case bool:
		if x {
			return "True", true
		}
		return "", false
	case string:
		return x, x != ""
	case json.Number:
		s := string(x)
		if strings.ContainsAny(s, ".eE") {
			pyx.Fail("float daemon version")
		}
		if strings.TrimLeft(strings.TrimPrefix(s, "-"), "0") == "" {
			return "", false
		}
		return s, true
	case []any:
		if len(x) == 0 {
			return "", false
		}
	case pyx.Dict:
		if len(x) == 0 {
			return "", false
		}
	}
	pyx.Fail("daemon version of an unusual type")
	return "", false
}

// ssDmn2ServedVersion is _daemon_served_version(): ok=false for None.
func ssDmn2ServedVersion(c *settings.SsCtx) (string, bool) {
	total := ssDmn2FloatEnv(c, "TOKEN_OPTIMIZER_DAEMON_VERIFY_TIMEOUT", 2.0, "2.0")
	deadline := time.Now().Add(time.Duration(total * float64(time.Second)))
	for time.Now().Before(deadline) {
		if body, ok := ssDmn2Health(); ok {
			v, err := pyx.Loads(body)
			if errors.Is(err, pyx.ErrPyJSONUnsure) {
				pyx.Fail("daemon /api/health JSON")
			}
			if obj, is := v.(pyx.Dict); err == nil && is { // a non-dict: AttributeError -> retry
				server, _ := pyx.DictGet(obj, "server")
				if s, isStr := server.(string); !isStr || s != "token-optimizer-daemon" {
					return "", false // a foreign listener
				}
				ver, _ := pyx.DictGet(obj, "version")
				return ssDmn2PyStr(ver)
			}
		}
		ssDmn2Sleep(200 * time.Millisecond)
	}
	return "", false
}

// ssDmn2Restart is _restart_dashboard_daemon("Windows"). A live daemon is not
// ended: one serving a newer version is healthy ("noop-healthy"), and one of
// this plugin that holds the port without answering is taken for slow
// ("noop-slow") until it has been silent for ssDmn2HungAfter. A dead daemon,
// an older one and another program's are restarted as before.
func ssDmn2Restart(c *settings.SsCtx) string {
	if DmnSandboxed(c) {
		return "noop-sandbox"
	}
	version := DmnVersion(c)
	served, ok := ssDmn2ServedVersion(c)
	var hung uint32
	if ok {
		ssDmn2ForgetSilent(c)
		if served == version {
			return "restarted" // a sibling session already fixed it
		}
		if ssDmn2Newer(served, version) {
			return "noop-healthy" // another session's update: not ours to undo
		}
	} else if pid, long := ssDmn2SilentListener(c, version); pid != 0 {
		if !long {
			return "noop-slow"
		}
		hung = pid
	}
	if Dmn2SchedulerRefused(c) {
		return "noop-sandbox"
	}
	// _reclaim_posix_daemon_port(): `lsof` is not a Windows program, so the
	// FileNotFoundError return is the whole reap here.
	if p := ssDmn2Sch([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 5*time.Second); p.Err != nil {
		return "restart-failed"
	}
	ssDmn2Sleep(2 * time.Second)
	// A daemon the task did not start survives /End and keeps the port.
	if hung != 0 {
		ssDmn2EndHungListener(c, hung)
		ssDmn2ForgetSilent(c)
	} else {
		ssDmn2EndStaleListener(c, version)
	}
	ssDmn2HealTaskAction(c, false, false)
	run := ssDmn2Sch([]string{"/Run", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
	if run.Err != nil {
		return "restart-failed"
	}
	served, ok = ssDmn2ServedVersion(c)
	if ok && served != version && !ssDmn2Newer(served, version) {
		return "restart-stale"
	}
	if run.Rc != 0 && !ok && !SsDmnVerifyPort() {
		return "restart-failed"
	}
	return "restarted"
}

// ssDmn2EnsureAttempt is the costly tail of _ensure_dashboard_daemon: the
// attempt stamp (not when forced), then restart or install.
func ssDmn2EnsureAttempt(c *settings.SsCtx, installed, force bool) string {
	if !force {
		c.WriteConfigFlag("last_daemon_ensure_attempt", SsDmnNow().Unix())
	}
	if installed {
		status := ssDmn2Restart(c)
		if status == "restarted" {
			DmnClearMarker(c)
		}
		return status
	}
	if !ssDmn2EnsureDashboardFile(c) {
		return "install-failed" // transient: the 24h throttle bounds the retry
	}
	Dmn2EnsureToken(c)
	ok, exc := Dmn2Install(c, "127.0.0.1")
	if exc != nil {
		msg := exc.Error()
		if i := strings.IndexAny(msg, "\r\n"); i >= 0 {
			msg = msg[:i]
		}
		if msg == "" {
			msg = "OSError"
		}
		c.Warn("[Token Optimizer] dashboard daemon self-install failed: " + msg + "\n")
		return "install-failed"
	}
	if !ok {
		if SsDmnServiceInstalled() { // a concurrent installer won the lock
			DmnClearMarker(c)
			return "installed"
		}
		return "install-failed"
	}
	DmnClearMarker(c)
	return "installed"
}

// Dmn2EnsureDashboardDaemon is _ensure_dashboard_daemon(force) in full
// (`daemon-revive` calls it with force=True).
func Dmn2EnsureDashboardDaemon(c *settings.SsCtx, force bool) string {
	if DmnSandboxed(c) {
		return "noop-sandbox"
	}
	if keepwarm.SsDmnRemoteLean(c) {
		return "noop-remote"
	}
	if pyx.PtQTruthy(c.ReadConfigFlag("daemon_disabled", false)) {
		return "noop-disabled"
	}
	if DmnMarkerPresent(c) {
		if SsDmnVerifyPort() {
			DmnClearMarker(c)
			return "noop-healthy"
		}
		return "noop-install-failed"
	}
	installed := SsDmnServiceInstalled()
	alive := SsDmnVerifyPort()
	if alive {
		ssDmn2ForgetSilent(c)
	}
	if installed && alive {
		return "noop-healthy"
	}
	if Dmn2SchedulerRefused(c) {
		return "noop-sandbox"
	}
	if !force && ssDmnThrottled(c, "last_daemon_ensure_attempt") {
		return "noop-throttled"
	}
	return ssDmn2EnsureAttempt(c, installed, force)
}

// ssDmn2EnsureNotice is run_ensure_health's handling of the result.
func ssDmn2EnsureNotice(c *settings.SsCtx, status string) {
	switch status {
	case "installed":
		c.Print(pyx.Dumps(pyx.Dict{{K: "systemMessage",
			V: "  [Token Optimizer] Dashboard daemon installed. URL: " + SsDmn2URL +
				" (path required). Opt out: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon --uninstall"}}, true, false))
	case "restarted":
		c.Warn("  [Token Optimizer] Restarted the dashboard daemon.\n")
	case "restart-stale":
		c.Warn("  [Token Optimizer] dashboard daemon restarted but still serving a stale version; run: " +
			ledger.SsDmnMeasureCLI(c) + " setup-daemon\n")
	}
}

// ssDmn2EnsureDue continues ssEHDaemonEnsure where a repair is due (the
// marker, health and throttle gates already passed).
func ssDmn2EnsureDue(c *settings.SsCtx, installed bool) {
	if Dmn2SchedulerRefused(c) {
		return // noop-sandbox
	}
	ssDmn2CachedTaskXML() // a task query this port cannot read hands off before any write
	ssDmn2EnsureNotice(c, ssDmn2EnsureAttempt(c, installed, false))
}

// ssDmn2ConsoleFlashHeal is the rest of _heal_windows_console_flash once the
// task's action needs re-registering: the check stamp, then
// _heal_windows_task_action(stop_first=True, throttle=True).
func ssDmn2ConsoleFlashHeal(c *settings.SsCtx) {
	c.WriteConfigFlag("last_windows_task_action_check", SsDmnNow().Unix())
	if ssDmn2HealTaskAction(c, true, true) {
		c.Warn("  [Token Optimizer] Healed Windows daemon launcher, console flashing removed\n")
	}
}
