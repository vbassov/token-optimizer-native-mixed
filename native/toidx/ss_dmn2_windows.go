//go:build windows

package main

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
// ssDmn2LaunchTarget. Every process start, sleep and socket goes through a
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

	"golang.org/x/sys/windows"
)

const (
	ssDmn2LockName      = ".setup-daemon.lock"
	ssDmn2LockMaxAge    = 10 * 60 // MAX_LOCK_AGE
	ssDmn2TaskXMLName   = ".schtasks-daemon.xml"
	ssDmn2TokenName     = "daemon-token"
	ssDmn2HostName      = "dashboard-host"
	ssDmn2DashboardName = "dashboard.html"
	ssDmn2JobPathsTTL   = 30 * time.Second // _WINDOWS_TASK_PATHS_TTL_S
	ssDmn2URL           = "http://localhost:24842/token-optimizer"
)

// ssDmn2Proc is a finished subprocess.run of schtasks.
type ssDmn2Proc struct {
	rc      int
	stderr  string // text=True, errors="replace"
	missing bool   // FileNotFoundError: no schtasks.exe
	err     error  // any other OSError, or TimeoutExpired
}

// Seams: tests replace them.
var (
	ssDmn2Schtasks       = ssDmn2RunSchtasks      // subprocess.run(["schtasks", ...], capture_output=True, timeout=...)
	ssDmn2Netstat        = ssDmn2RunNetstat       // `netstat -ano` stdout; ok=false: raised or rc != 0
	ssDmn2Health         = ssDmn2GetHealth        // one urlopen(/api/health, timeout=1).read(2048)
	ssDmn2VerifyPortFull = ssDmn2VerifyDaemonPort // _verify_daemon_port() with its defaults
	ssDmn2Sleep          = time.Sleep             // time.sleep
	ssDmn2PidAlive       = ssDmn2WinPidRunning    // _win_pid_is_running
	ssDmn2NewToken       = ssDmn2TokenURLSafe     // secrets.token_urlsafe(32)
	ssDmn2PluginData     = ptPluginDataDir        // _RESOLVED_PLUGIN_DATA
	ssDmn2Getpid         = func() int { return os.Getpid() }
)

// ---- the launch target ---------------------------------------------------------------

// ssDmn2LaunchGoDaemon selects the Scheduled Task's target. false (today):
// Python's generated dashboard-server.py, exactly as daemon.py registers it.
// true: the Go daemon, `toidx serve` (dm_serve.go). The cut-over (package D2)
// flips only this selector (it is a var so a test can turn it on).
var ssDmn2LaunchGoDaemon = false

// ssDmn2LaunchTarget is _windows_task_exec_action(daemon_script, launcher):
// the Scheduled Task's <Exec> command and arguments, THE single place that
// decides what the task starts. arguments "" means the console .cmd fallback
// (the installer prints its note for it).
func ssDmn2LaunchTarget(c *ssCtx, script, launcher string) (command, arguments string) {
	if ssDmn2LaunchGoDaemon {
		return ssDmn2GoServeAction(c)
	}
	// The Python server: pythonw.exe beside the hook interpreter, else the .cmd.
	if ssDmnHasGUIPython(c.interp) {
		return filepath.Join(filepath.Dir(c.interp), "pythonw.exe"), `"` + script + `"`
	}
	return launcher, ""
}

// ssDmn2GoServeAction is the Go-daemon branch: `toidx serve` from this
// plugin's own binary with every value the generated script would bake in.
// No --version: serve reads plugin.json beside --measure-py, the same file
// TOKEN_OPTIMIZER_DAEMON_VERSION came from.
func ssDmn2GoServeAction(c *ssCtx) (command, arguments string) {
	mp := ssDmnMeasurePy(c)
	args := []string{"serve",
		"--snapshot-dir", `"` + c.snap + `"`,
		"--port", strconv.Itoa(ssDmn2Port),
		"--measure-py", `"` + mp + `"`,
		"--marketplace", `"` + ssDmn2Marketplace(mp, filepath.VolumeName(mp)) + `"`}
	if c.interp != "" {
		args = append(args, "--python", `"`+c.interp+`"`)
	}
	return filepath.Join(c.plan.root, "native", "bin", "toidx.exe"), strings.Join(args, " ")
}

// ssDmn2Script is _generate_daemon_script() for this install.
func ssDmn2Script(c *ssCtx) string {
	mp := ssDmnMeasurePy(c)
	return ssDmn2RenderScript(ssDmn2ScriptVals{
		version:     ssDmnVersion(c),
		dashboard:   filepath.Join(c.snap, ssDmn2DashboardName),
		measurePy:   mp,
		marketplace: ssDmn2Marketplace(mp, filepath.VolumeName(mp)),
		tokenPath:   filepath.Join(c.snap, ssDmn2TokenName),
		hostPath:    filepath.Join(c.snap, ssDmn2HostName),
		thrashPath:  filepath.Join(c.snap, ssDmnThrash),
		logDir:      filepath.Join(c.snap, "logs"),
	})
}

func ssDmn2DashboardExists(c *ssCtx) bool {
	_, err := os.Stat(filepath.Join(c.snap, ssDmn2DashboardName))
	return err == nil
}

// ---- processes and sockets -----------------------------------------------------------

// ssDmn2Decode is text=True, errors="replace" (UTF-8 stand-in for the locale
// codec; the texts only reach stderr or an ASCII keyword test).
func ssDmn2Decode(b []byte) string {
	return ssDmnUniversalNewlines(strings.ToValidUTF8(string(b), "�"))
}

// ssDmn2Run runs name args with CREATE_NO_WINDOW and captured output;
// timeout 0 = none.
func ssDmn2Run(name string, args []string, timeout time.Duration) (stdout []byte, p ssDmn2Proc) {
	if testing.Testing() {
		// A unit test that forgot a seam must never touch the real scheduler.
		panic("ss_dmn2: real " + name + " started from a unit test")
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		return nil, ssDmn2Proc{missing: errors.Is(err, exec.ErrNotFound), err: err}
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
			return nil, ssDmn2Proc{err: errors.New("timed out after " + timeout.String())}
		}
	} else {
		werr = <-done
	}
	if werr != nil {
		var ee *exec.ExitError
		if !errors.As(werr, &ee) {
			return nil, ssDmn2Proc{err: werr}
		}
		p.rc = ee.ExitCode()
	}
	p.stderr = ssDmn2Decode(errb.Bytes())
	return out.Bytes(), p
}

func ssDmn2RunSchtasks(args []string, timeout time.Duration) ssDmn2Proc {
	_, p := ssDmn2Run("schtasks", args, timeout)
	return p
}

func ssDmn2RunNetstat() (string, bool) {
	out, p := ssDmn2Run("netstat", []string{"-ano"}, 10*time.Second)
	if p.err != nil || p.rc != 0 {
		return "", false
	}
	return ssDmn2Decode(out), true
}

func ssDmn2GetHealth() (string, bool) {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(ssDmn2Port) + "/api/health")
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
func ssDmn2VerifyDaemonPort(c *ssCtx) bool {
	total := int64(30)
	if raw, ok := c.env.env("TOKEN_OPTIMIZER_DASHBOARD_TIMEOUT"); ok {
		v, valid, sure := pyIntStr(raw)
		if !sure {
			ptQFail("unusual TOKEN_OPTIMIZER_DASHBOARD_TIMEOUT")
		}
		if valid {
			total = max(0, v)
		}
	}
	retries := max(total/2, 4)
	addr := "127.0.0.1:" + strconv.Itoa(ssDmn2Port)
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
		return pyStrip(strings.ToValidUTF8(string(body), "�")) == ssDmn2Magic
	}
	return false
}

// ssDmn2WinPidRunning is _win_pid_is_running (unknown counts as running).
func ssDmn2WinPidRunning(pid int64) bool {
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

// ssDmn2Unlink / ssDmn2Rmdir are os.unlink / os.rmdir (never the other kind).
func ssDmn2Unlink(p string) error {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	return windows.DeleteFile(name)
}

func ssDmn2Rmdir(p string) error {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	return windows.RemoveDirectory(name)
}

// ---- small state files ----------------------------------------------------------------

// ssDmn2ReadStateFile is _read_state_file(path).
func ssDmn2ReadStateFile(p string) string {
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	if !utf8.Valid(data) {
		ptQFail("daemon state file that is not UTF-8") // UnicodeDecodeError escapes the helper
	}
	return pyStrip(ssDmnUniversalNewlines(string(data)))
}

// ssDmn2EnsureToken is _get_or_create_daemon_token().
func ssDmn2EnsureToken(c *ssCtx) string {
	p := filepath.Join(c.snap, ssDmn2TokenName)
	if t := ssDmn2ReadStateFile(p); utf8.RuneCountInString(t) >= 16 {
		return t
	}
	if os.MkdirAll(c.snap, 0o777) != nil {
		return ""
	}
	tok, err := ssDmn2NewToken()
	if err != nil {
		return ""
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return ssDmn2ReadStateFile(p) // lost the race: theirs
		}
		return ""
	}
	_, werr := f.WriteString(tok + "\r\n")
	if cerr := f.Close(); werr != nil || cerr != nil {
		return ""
	}
	return tok
}

// ssDmn2EffectiveHost is _persist_dashboard_host(persist=False).
func ssDmn2EffectiveHost(c *ssCtx) string {
	raw, ok := c.env.env("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	if !ok {
		raw = c.env.envOr("TOKEN_OPTIMIZER_HOST")
	}
	if raw = pyStrip(raw); raw != "" {
		switch raw {
		case "127.0.0.1", "localhost", "0.0.0.0": // _DAEMON_HOST_ALLOWLIST
			return raw
		}
		c.Warn("[Token Optimizer] Ignoring invalid dashboard host " + ssDmn2PyRepr(raw) +
			". Allowed: 127.0.0.1, localhost, 0.0.0.0.\n")
	}
	if v := ssDmn2ReadStateFile(filepath.Join(c.snap, ssDmn2HostName)); v != "" {
		return v
	}
	return "127.0.0.1"
}

// ssDmn2WriteInstallFailedMarker is _write_daemon_install_failed_marker(reason).
func ssDmn2WriteInstallFailedMarker(c *ssCtx, reason string) {
	if ssDmnMarkerPresent(c) {
		return
	}
	p := ssDmnMarkerPath(c)
	err := os.MkdirAll(c.snap, 0o777)
	if err == nil {
		_ = os.Chmod(c.snap, 0o700)
		stamp := ssDmnNow().UTC().Format("2006-01-02T15:04:05Z")
		err = os.WriteFile(p, []byte(stamp+" "+reason+"\r\n"), 0o666)
	}
	if err != nil {
		c.Warn("[Token Optimizer] Warning: could not persist the daemon install-failed marker (" + p + "): " +
			err.Error() + ". Failed installs will keep retrying on the normal throttle instead of stopping permanently.\n")
	}
}

// ---- the install lock -----------------------------------------------------------------

// ssDmn2Lock is _daemon_install_lock(soft_fail=True): acquired=false when
// another live owner holds it; err is an OSError the `with` would raise.
func ssDmn2Lock(c *ssCtx) (release func(), acquired bool, err error) {
	lockDir := filepath.Join(c.snap, ssDmn2LockName)
	pidFile := filepath.Join(lockDir, "pid")
	if err := os.MkdirAll(c.snap, 0o777); err != nil {
		return nil, false, err
	}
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
	return func() {
		if _, err := os.Stat(pidFile); err == nil {
			_ = ssDmn2Unlink(pidFile)
		}
		_ = ssDmn2Rmdir(lockDir)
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
		if v, valid, sure := pyIntStr(string(data)); valid && sure {
			owner = v
		}
	}
	age := ssDmnNowS() - float64(st.ModTime().UnixNano())/1e9
	if owner > 0 && ssDmn2PidAlive(owner) && age <= ssDmn2LockMaxAge {
		return false
	}
	if _, err := os.Stat(pidFile); err == nil {
		if ssDmn2Unlink(pidFile) != nil {
			return false
		}
	}
	return ssDmn2Rmdir(lockDir) == nil
}

// ---- who owns the account's task -------------------------------------------------------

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
	x, ok := ssDmnTaskXML()
	ssDmn2JobCache.set, ssDmn2JobCache.at, ssDmn2JobCache.xml, ssDmn2JobCache.ok = true, time.Now(), x, ok
	return x, ok
}

var (
	ssDmn2TagRes = map[string]*regexp.Regexp{
		"Command":          regexp.MustCompile(`(?is)<Command>(.*?)</Command>`),
		"Arguments":        regexp.MustCompile(`(?is)<Arguments>(.*?)</Arguments>`),
		"WorkingDirectory": regexp.MustCompile(`(?is)<WorkingDirectory>(.*?)</WorkingDirectory>`),
	}
	ssDmn2SepRe    = regexp.MustCompile(`[\\/]`)
	ssDmn2ArgTokRe = regexp.MustCompile(`"[^"]*"|[^\t\n\x0b\f\r \x1c-\x1f]+`)
	ssDmn2AbsRe    = regexp.MustCompile(`^([A-Za-z]:[\\/]|[\\/])`)
)

// ssDmn2TaskJobPaths is _windows_task_job_paths() (cached).
func ssDmn2TaskJobPaths() []string {
	raw, ok := ssDmn2CachedTaskXML()
	if !ok {
		return nil
	}
	var out []string
	for _, tag := range []string{"Command", "Arguments", "WorkingDirectory"} {
		m := ssDmn2TagRes[tag].FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		value := pyStrip(m[1])
		switch tag {
		case "Command":
			segs := ssDmn2SepRe.Split(strings.Trim(value, `"`), -1)
			if strings.HasPrefix(strings.ToLower(segs[len(segs)-1]), "python") {
				continue
			}
			out = append(out, strings.Trim(value, `"`))
		case "Arguments":
			for _, tok := range ssDmn2ArgTokRe.FindAllString(value, -1) {
				out = append(out, strings.Trim(tok, `"`))
			}
		default:
			out = append(out, strings.Trim(value, `"`))
		}
	}
	var abs []string
	for _, p := range out {
		if ssDmn2AbsRe.MatchString(p) {
			abs = append(abs, p)
		}
	}
	return abs
}

// ssDmn2ResolveLoose is Path(p).resolve() (non-strict): the longest existing
// prefix with its links resolved, the rest appended.
func ssDmn2ResolveLoose(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	cur, rest := a, ""
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return r
			}
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return a
		}
		if rest == "" {
			rest = filepath.Base(cur)
		} else {
			rest = filepath.Join(filepath.Base(cur), rest)
		}
		cur = parent
	}
}

// ssDmn2RelTo is PureWindowsPath(child).relative_to(parent) succeeding
// (case-insensitive part comparison).
func ssDmn2RelTo(child, parent string) bool {
	child, parent = strings.ToLower(filepath.Clean(child)), strings.ToLower(filepath.Clean(parent))
	if child == parent {
		return true
	}
	return strings.HasPrefix(child, strings.TrimRight(parent, `\`)+`\`)
}

// ssDmn2IsUnder is runtime._is_under(child, parent).
func ssDmn2IsUnder(child, parent string) bool {
	if ssDmn2RelTo(ssDmn2ResolveLoose(child), ssDmn2ResolveLoose(parent)) {
		return true
	}
	a, err1 := filepath.Abs(child)
	b, err2 := filepath.Abs(parent)
	return err1 == nil && err2 == nil && ssDmn2RelTo(a, b)
}

// ssDmn2JobPointsElsewhere is _scheduler_job_points_elsewhere() ("" = none).
func ssDmn2JobPointsElsewhere(c *ssCtx) string {
	roots := []string{c.home, c.home, c.snap} // CLAUDE_DIR, RUNTIME_DIR, SNAPSHOT_DIR
	pd, ok := ssDmn2PluginData()
	if !ok {
		ptQFail("plugin data dir for the scheduler job check")
	}
	if pd != "" {
		roots = append(roots, pd)
	}
	root := ssDmnMeasurePy(c) // Path(measure.__file__).resolve().parents[3]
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
			return "task:" + ptQDaemonTaskName + " -> " + p
		}
	}
	return ""
}

// ssDmn2SchedulerRefused is runtime._scheduler_install_refused().
func ssDmn2SchedulerRefused(c *ssCtx) bool {
	if ssDmnSandboxed(c) {
		return true
	}
	if pyStrip(c.env.envOr("TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER")) == "1" {
		return false
	}
	return ssDmn2JobPointsElsewhere(c) != ""
}

// ---- install ---------------------------------------------------------------------------

// ssDmn2UserID is _compose_windows_user_id() ("" = None).
func ssDmn2UserID(c *ssCtx) string {
	user := pyStrip(c.env.envOr("USERNAME"))
	if user == "" {
		parts := strings.Split(c.env.envOr("USERPROFILE"), `\`)
		user = pyStrip(parts[len(parts)-1])
	}
	if user == "" {
		return ""
	}
	domain, computer := pyStrip(c.env.envOr("USERDOMAIN")), pyStrip(c.env.envOr("COMPUTERNAME"))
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
	needle := ":" + strconv.Itoa(ssDmn2Port)
	for _, line := range pySplitlines(out) {
		if strings.Contains(line, needle) && strings.Contains(strings.ToUpper(line), "LISTENING") {
			pid := "?"
			if parts := strings.Fields(line); len(parts) > 0 {
				pid = parts[len(parts)-1]
			}
			return "pid=" + pid + " (netstat: " + pyStrip(line) + ")"
		}
	}
	return ""
}

// ssDmn2Install is _install_task_scheduler_daemon(soft_fail=True,
// effective_host=host): ok, or exc for what the installer would raise.
func ssDmn2Install(c *ssCtx, host string) (ok bool, exc error) {
	if ssDmn2SchedulerRefused(c) {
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
	if !ssDmn2DashboardExists(c) {
		// _ensure_dashboard_file: generate_standalone_dashboard() in-process.
		// The callers check this before their first write; this is the backstop.
		ptQFail("daemon_install_dashboard_missing")
	}
	if !ssDmn2LaunchGoDaemon && c.interp != "" && ssDmnIsStoreAlias(c.interp) {
		return fail("ms-store-python-alias",
			"[Error] Microsoft Store Python detected (App Execution Alias).",
			"  Task Scheduler cannot launch Store aliases as background services,",
			"  so the daemon would never start. Install a real Python build instead:",
			"    winget install Python.Python.3.12",
			"  or download from python.org (make sure 'Add to PATH' is checked).",
			"  Then re-run: python -m measure setup-daemon")
	}
	user := ssDmn2UserID(c)
	if user == "" {
		return fail("",
			"[Error] Could not determine Windows username from %USERNAME%.",
			"  Set the USERNAME environment variable and retry.")
	}
	if owner := ssDmn2PortOwner(); owner != "" {
		return fail("",
			"[Error] Port "+strconv.Itoa(ssDmn2Port)+" is already bound: "+owner,
			"  Release the port (or run --uninstall if it is our own stale",
			"  pythonw), then re-run setup. Reclaim: taskkill /PID <pid> /F")
	}
	ssDmn2EnsureToken(c)

	release, acquired, err := ssDmn2Lock(c)
	if err != nil {
		return false, err
	}
	if !acquired {
		return false, nil // another installer holds the lock
	}
	defer release()
	logDir := filepath.Join(c.snap, "logs")
	if err := os.MkdirAll(c.snap, 0o777); err != nil {
		return false, err
	}
	if err := os.MkdirAll(logDir, 0o777); err != nil {
		return false, err
	}
	script := filepath.Join(c.snap, ssDmnScriptName)
	launcher := filepath.Join(c.snap, ssDmnLauncherName)
	if !ssDmn2LaunchGoDaemon { // the Go daemon needs neither file
		if err := os.WriteFile(script, []byte(ssDmn2TextMode(ssDmn2Script(c))), 0o666); err != nil {
			return false, err
		}
		if err := os.WriteFile(launcher, []byte(ssDmnLauncherCmd(script, logDir)), 0o666); err != nil {
			return false, err
		}
	}
	command, arguments := ssDmn2LaunchTarget(c, script, launcher)
	if arguments == "" {
		c.Print("[Token Optimizer] Note: pythonw.exe not found next to this interpreter; " +
			"falling back to the .cmd launcher, which shows a console window when the task runs.")
	}
	xmlPath := filepath.Join(c.snap, ssDmn2TaskXMLName)
	if err := os.WriteFile(xmlPath, ssDmn2UTF16LEBOM(ssDmn2SchtasksXML(user, command, arguments)), 0o666); err != nil {
		return false, err
	}
	missing := func() (bool, error) {
		return fail("schtasks-missing",
			"[Error] schtasks.exe not found on this system.",
			"  The dashboard daemon needs the Windows Task Scheduler CLI.")
	}
	if p := ssDmn2Schtasks([]string{"/End", "/TN", ptQDaemonTaskName}, 0); p.missing {
		return missing()
	} else if p.err != nil {
		return false, p.err
	}
	create := ssDmn2Schtasks([]string{"/Create", "/XML", xmlPath, "/TN", ptQDaemonTaskName, "/F"}, 0)
	if create.missing {
		return missing()
	} else if create.err != nil {
		return false, create.err
	}
	if create.rc != 0 {
		reason := ""
		if strings.Contains(strings.ToLower(create.stderr), "denied") {
			reason = "schtasks-create-access-denied"
		}
		return fail(reason,
			"[Error] schtasks /Create failed: "+pyStrip(create.stderr),
			"  Common causes: locked-down enterprise policy blocking task",
			"  creation, or schtasks.exe missing. Try manually with:",
			`    schtasks /Create /XML "`+xmlPath+`" /TN `+ptQDaemonTaskName+` /F`)
	}
	if p := ssDmn2Schtasks([]string{"/Run", "/TN", ptQDaemonTaskName}, 0); p.err != nil {
		return false, p.err // not inside the FileNotFoundError guard: it raises
	}
	ssDmn2Sleep(time.Second)
	if ssDmn2VerifyPortFull(c) {
		c.Print("[Token Optimizer] Dashboard server installed and running.\n")
		c.Print("  Bookmark this URL:")
		c.Print("    " + ssDmn2URL + "\n")
		if host == "0.0.0.0" { // _print_daemon_network_note
			c.Print("  Network mode: dashboard reachable on your LAN (bound 0.0.0.0).")
			c.Print("  Token auth still required for any change.\n")
		}
		c.Print("  It updates automatically after every Claude Code session.")
		c.Print("  Starts at logon, so the URL always works.\n")
		c.Print("  To remove: python -m measure setup-daemon --uninstall")
	} else {
		c.Print("[Token Optimizer] Task registered but port not yet reachable.")
		c.Print("  Give it 30s, then open: " + ssDmn2URL)
		c.Print("  Do NOT run --uninstall while it is still coming up.")
		c.Print("  If still unreachable, check daemon logs: " + logDir + `\stderr.log`)
		c.Print("  and task status: schtasks /Query /TN " + ptQDaemonTaskName + " /V /FO LIST")
	}
	return true, nil
}

// ---- the move to the Go daemon ----------------------------------------------------------

// ssDmn2MoveTask re-registers an installed task that does not start this
// plugin version's toidx.exe: the Python daemon left by an older release, or an
// older version's binary. It only moves forward, so sessions of two versions
// cannot flip the task back and forth. Called only in Go-daemon mode.
func ssDmn2MoveTask(c *ssCtx) {
	if ssDmnResurrectionBlocked(c) {
		return
	}
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return // not installed, or disabled by the user
	}
	want, _ := ssDmn2LaunchTarget(c, "", "")
	current := ssDmnCleanCommand(command)
	if samePath(current, want) || !isFileFollow(want) {
		return
	}
	version := ssDmnVersion(c)
	if isFileFollow(current) {
		// <root>\native\bin\toidx.exe, where <root> is named after the version.
		have, ok := ssParseSemver(filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(current)))))
		mine, okMine := ssParseSemver(version)
		if ok && okMine && ssSemverGreater(have, mine) {
			return
		}
	}
	const stamp = "last_daemon_move_attempt"
	if ssDmn2SchedulerRefused(c) || !ssDmn2DashboardExists(c) || ssDmnThrottled(c, stamp) {
		return
	}
	c.writeConfigFlag(stamp, ssDmnNow().Unix())
	// The installer refuses a bound port, so the running daemon stops first.
	ssDmn2Schtasks([]string{"/End", "/TN", ptQDaemonTaskName}, 5*time.Second)
	ssDmn2Sleep(2 * time.Second)
	said := c.out.String()
	ok, err := ssDmn2Install(c, ssDmn2EffectiveHost(c))
	// The installer's "installed" text must not reach the SessionStart output.
	c.out.Reset()
	c.out.WriteString(said)
	if !ok || err != nil {
		ssDmn2Schtasks([]string{"/Run", "/TN", ptQDaemonTaskName}, 5*time.Second)
		return
	}
	c.writeConfigFlag(stamp, int64(0)) // the throttle holds back failures only
	c.Warn("  [Token Optimizer] Dashboard daemon moved to v" + version + "\n")
}

// ---- heal / restart / ensure ------------------------------------------------------------

// ssDmn2HealTaskAction is _heal_windows_task_action(stop_first, throttle).
func ssDmn2HealTaskAction(c *ssCtx, stopFirst, throttle bool) bool {
	if ssDmnResurrectionBlocked(c) { // includes the sandbox flag
		return false
	}
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return false
	}
	flasher, dead := ssDmnIsConsoleFlasher(command), ssDmnIsDeadPath(command)
	if !flasher && !dead {
		return false
	}
	if flasher && !dead && !ssDmnHasGUIPython(c.interp) {
		return false
	}
	if ssDmn2SchedulerRefused(c) {
		return false
	}
	if throttle {
		if ssDmnThrottled(c, "last_daemon_flash_heal_attempt") {
			return false
		}
		c.writeConfigFlag("last_daemon_flash_heal_attempt", ssDmnNow().Unix())
	}
	if stopFirst {
		if p := ssDmn2Schtasks([]string{"/End", "/TN", ptQDaemonTaskName}, 5*time.Second); p.err == nil {
			ssDmn2Sleep(2 * time.Second) // let the daemon release DAEMON_PORT
		}
	}
	ok, _ := ssDmn2Install(c, ssDmn2EffectiveHost(c))
	if !ok && stopFirst {
		// Restore the stopped daemon only when firing the task cannot flash.
		if cur, has, _ := ssDmnTaskAction(); has && !ssDmnIsConsoleFlasher(cur) && !ssDmnIsDeadPath(cur) {
			ssDmn2Schtasks([]string{"/Run", "/TN", ptQDaemonTaskName}, 5*time.Second)
		}
	}
	return ok
}

// ssDmn2FloatEnv is _float_env(key, 2.0).
var ssDmn2FloatRe = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

func ssDmn2FloatEnv(c *ssCtx, key string, def float64, defRepr string) float64 {
	raw := pyStrip(c.env.envOr(key))
	if raw == "" {
		return def
	}
	if ssDmn2FloatRe.MatchString(raw) {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f < 1e9 {
			return f
		}
	}
	low := strings.ToLower(raw)
	if strings.Contains(raw, "_") || strings.Contains(low, "inf") || strings.Contains(low, "nan") || ssDmn2FloatRe.MatchString(raw) {
		ptQFail("unusual float in " + key)
	}
	c.Warn("[Token Optimizer] Warning: invalid " + key + "=" + ssDmn2PyRepr(raw) + ", using default " + defRepr + "\n")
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
			ptQFail("float daemon version")
		}
		if strings.TrimLeft(strings.TrimPrefix(s, "-"), "0") == "" {
			return "", false
		}
		return s, true
	case []any:
		if len(x) == 0 {
			return "", false
		}
	case pyObj:
		if len(x) == 0 {
			return "", false
		}
	}
	ptQFail("daemon version of an unusual type")
	return "", false
}

// ssDmn2ServedVersion is _daemon_served_version(): ok=false for None.
func ssDmn2ServedVersion(c *ssCtx) (string, bool) {
	total := ssDmn2FloatEnv(c, "TOKEN_OPTIMIZER_DAEMON_VERIFY_TIMEOUT", 2.0, "2.0")
	deadline := time.Now().Add(time.Duration(total * float64(time.Second)))
	for time.Now().Before(deadline) {
		if body, ok := ssDmn2Health(); ok {
			v, err := pyJSONLoads(body)
			if errors.Is(err, errPyJSONUnsure) {
				ptQFail("daemon /api/health JSON")
			}
			if obj, is := v.(pyObj); err == nil && is { // a non-dict: AttributeError -> retry
				server, _ := pyObjGet(obj, "server")
				if s, isStr := server.(string); !isStr || s != "token-optimizer-daemon" {
					return "", false // a foreign listener
				}
				ver, _ := pyObjGet(obj, "version")
				return ssDmn2PyStr(ver)
			}
		}
		ssDmn2Sleep(200 * time.Millisecond)
	}
	return "", false
}

// ssDmn2Restart is _restart_dashboard_daemon("Windows").
func ssDmn2Restart(c *ssCtx) string {
	if ssDmnSandboxed(c) {
		return "noop-sandbox"
	}
	version := ssDmnVersion(c)
	if served, ok := ssDmn2ServedVersion(c); ok && served == version {
		return "restarted" // a sibling session already fixed it
	}
	if ssDmn2SchedulerRefused(c) {
		return "noop-sandbox"
	}
	// _reclaim_posix_daemon_port(): `lsof` is not a Windows program, so the
	// FileNotFoundError return is the whole reap here.
	if p := ssDmn2Schtasks([]string{"/End", "/TN", ptQDaemonTaskName}, 5*time.Second); p.err != nil {
		return "restart-failed"
	}
	ssDmn2Sleep(2 * time.Second)
	ssDmn2HealTaskAction(c, false, false)
	run := ssDmn2Schtasks([]string{"/Run", "/TN", ptQDaemonTaskName}, 5*time.Second)
	if run.err != nil {
		return "restart-failed"
	}
	served, ok := ssDmn2ServedVersion(c)
	if ok && served != version {
		return "restart-stale"
	}
	if run.rc != 0 && !ok && !ssDmnVerifyPort() {
		return "restart-failed"
	}
	return "restarted"
}

// ssDmn2ApplyRestartOutcome is _apply_daemon_restart_outcome(status)'s message.
func ssDmn2ApplyRestartOutcome(c *ssCtx, status string) string {
	version := ssDmnVersion(c)
	switch status {
	case "restarted":
		return "Auto-updated daemon to v" + version
	case "restart-stale":
		if ptQTruthy(c.readConfigFlag("daemon_disabled", false)) {
			return "daemon serving a stale version after auto-update; run: measure.py setup-daemon"
		}
		escalated := ssDmn2EnsureDashboardDaemon(c, true)
		if escalated == "installed" || escalated == "restarted" {
			return "Auto-updated daemon to v" + version + " (via reinstall)"
		}
		return "daemon still serving a stale version after auto-update (" + escalated + "); run: measure.py setup-daemon"
	}
	return "daemon restart failed after auto-update"
}

// ssDmn2EnsureAttempt is the costly tail of _ensure_dashboard_daemon: the
// attempt stamp (not when forced), then restart or install.
func ssDmn2EnsureAttempt(c *ssCtx, installed, force bool) string {
	if !force {
		c.writeConfigFlag("last_daemon_ensure_attempt", ssDmnNow().Unix())
	}
	if installed {
		status := ssDmn2Restart(c)
		if status == "restarted" {
			ssDmnClearMarker(c)
		}
		return status
	}
	if !ssDmn2DashboardExists(c) {
		ptQFail("daemon_install_dashboard_missing") // _ensure_dashboard_file generates it
	}
	ssDmn2EnsureToken(c)
	ok, exc := ssDmn2Install(c, "127.0.0.1")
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
		if ssDmnServiceInstalled() { // a concurrent installer won the lock
			ssDmnClearMarker(c)
			return "installed"
		}
		return "install-failed"
	}
	ssDmnClearMarker(c)
	return "installed"
}

// ssDmn2EnsureDashboardDaemon is _ensure_dashboard_daemon(force) in full (the
// restart-stale escalation calls it with force=True).
func ssDmn2EnsureDashboardDaemon(c *ssCtx, force bool) string {
	if ssDmnSandboxed(c) {
		return "noop-sandbox"
	}
	if ssDmnRemoteLean(c) {
		return "noop-remote"
	}
	if ptQTruthy(c.readConfigFlag("daemon_disabled", false)) {
		return "noop-disabled"
	}
	if ssDmnMarkerPresent(c) {
		if ssDmnVerifyPort() {
			ssDmnClearMarker(c)
			return "noop-healthy"
		}
		return "noop-install-failed"
	}
	installed := ssDmnServiceInstalled()
	alive := ssDmnVerifyPort()
	if installed && alive {
		return "noop-healthy"
	}
	if ssDmn2SchedulerRefused(c) {
		return "noop-sandbox"
	}
	if !force && ssDmnThrottled(c, "last_daemon_ensure_attempt") {
		return "noop-throttled"
	}
	return ssDmn2EnsureAttempt(c, installed, force)
}

// ssDmn2EnsureNotice is run_ensure_health's handling of the result.
func ssDmn2EnsureNotice(c *ssCtx, status string) {
	switch status {
	case "installed":
		c.Print(pyDumps(pyObj{{"systemMessage",
			"  [Token Optimizer] Dashboard daemon installed. URL: " + ssDmn2URL +
				" (path required). Opt out: measure.py setup-daemon --uninstall"}}, true, false))
	case "restarted":
		c.Warn("  [Token Optimizer] Restarted the dashboard daemon.\n")
	case "restart-stale":
		c.Warn("  [Token Optimizer] dashboard daemon restarted but still serving a stale version; run: measure.py setup-daemon\n")
	}
}

// ssDmn2EnsureDue continues ssEHDaemonEnsure where a repair is due (the
// marker, health and throttle gates already passed).
func ssDmn2EnsureDue(c *ssCtx, installed bool) {
	if ssDmn2SchedulerRefused(c) {
		return // noop-sandbox
	}
	if !ssDmn2DashboardExists(c) {
		ptQFail("daemon_ensure_dashboard_missing") // before the attempt stamp
	}
	ssDmn2CachedTaskXML() // a task query this port cannot read hands off before any write
	ssDmn2EnsureNotice(c, ssDmn2EnsureAttempt(c, installed, false))
}

// ssDmn2ConsoleFlashHeal is the rest of _heal_windows_console_flash once the
// task's action needs re-registering: the shim heal, the check stamp, then
// _heal_windows_task_action(stop_first=True, throttle=True).
func ssDmn2ConsoleFlashHeal(c *ssCtx) {
	if !ssDmn2SchedulerRefused(c) && !ssDmn2DashboardExists(c) {
		ptQFail("console_flash_dashboard_missing") // before any write
	}
	healed := false
	logDir := filepath.Join(c.snap, "logs")
	for _, base := range []string{c.snap, filepath.Join(c.home, "_backups", "token-optimizer")} {
		if ssDmnHealOneShim(filepath.Join(base, ssDmnLauncherName), filepath.Join(base, ssDmnScriptName), logDir) {
			healed = true
		}
	}
	c.writeConfigFlag("last_windows_task_action_check", ssDmnNow().Unix())
	if ssDmn2HealTaskAction(c, true, true) {
		healed = true
	}
	if healed {
		c.Warn("  [Token Optimizer] Healed Windows daemon launcher, console flashing removed\n")
	}
}

// ssDmn2AtomicWrite is the refresh's mkstemp(prefix=".dashsrv-",
// suffix=".tmp") + text-mode write + os.replace.
func ssDmn2AtomicWrite(p, text string) error {
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".dashsrv-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	_, werr := f.WriteString(text)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return werr
	}
	if err := os.Rename(name, p); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// ssDmn2Refresh is the daemon-script auto-update once a stale script was
// found: lock, token, regenerate + write every candidate path, then restart
// (unless the resurrection gate is closed) and log the outcome.
func ssDmn2Refresh(c *ssCtx, paths []string) {
	blocked := ssDmnResurrectionBlocked(c)
	if !blocked {
		if !ssDmn2DashboardExists(c) {
			// the restart's heal / stale escalation may need a fresh install,
			// which generates the dashboard in-process
			ptQFail("daemon_update_dashboard_missing")
		}
		ssDmn2CachedTaskXML() // a task query this port cannot read hands off before any write
	}
	release, acquired, err := ssDmn2Lock(c)
	if err != nil {
		c.Warn("  [Token Optimizer] daemon auto-update check failed: " + err.Error() + "\n")
		return
	}
	if !acquired {
		return // another session is refreshing
	}
	defer release()
	ssDmn2EnsureToken(c)
	script := ssDmn2TextMode(ssDmn2Script(c))
	type failure struct {
		path string
		err  error
	}
	var failures []failure
	wrote := false
	for _, p := range paths {
		if err := ssDmn2AtomicWrite(p, script); err != nil {
			failures = append(failures, failure{p, err})
		} else {
			wrote = true
		}
	}
	if len(failures) > 0 {
		head := "[Token Optimizer] Note: daemon auto-update skipped unwritable path(s):\n"
		if !wrote {
			head = "[Token Optimizer] Warning: daemon auto-update could not write any dashboard-server.py path:\n"
		}
		c.Warn(head)
		for _, f := range failures {
			c.Warn("  " + f.path + ": " + f.err.Error() + "\n")
		}
		if !wrote {
			panic(ssEHReturn{}) // `return` out of run_ensure_health (the lock is released first)
		}
	}
	if !blocked {
		c.Warn("  [Token Optimizer] " + ssDmn2ApplyRestartOutcome(c, ssDmn2Restart(c)) + "\n")
	}
}
