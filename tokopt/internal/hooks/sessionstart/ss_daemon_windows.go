//go:build windows

package sessionstart

// ss_daemon_windows.go: the dashboard-daemon helpers the SessionStart
// ensure-health daemon blocks (ss_eh_daemon_windows.go) read, ported from
// skills/token-optimizer/scripts/_measure/:
//
//	runtime.py   _daemon_snapshot_sandboxed, _remote_lean_profile
//	daemon.py    _read_plugin_version (TOKEN_OPTIMIZER_VERSION),
//	             _daemon_install_failed_marker_state / _present / _reason,
//	             _clear_daemon_install_failed_marker, _daemon_resurrection_blocked,
//	             _windows_task_action_info,
//	             _windows_action_is_console_flasher, _windows_action_is_dead_path,
//	             _daemon_ensure_throttle_seconds
//	dashboard.py _measure_cli
//
// The seams below are the only places a block touches the OS scheduler, the
// daemon port or a child process; unit tests replace them.

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"golang.org/x/sys/windows"
)

const ssDmnInstallFailed = ".daemon-install-failed" // DAEMON_INSTALL_FAILED_BREADCRUMB

const DmnThrash = ".daemon-thrash" // DAEMON_THRASH_BREADCRUMB

const ssDmnDefaultVersion = "0.0.0" // _read_plugin_version's default as measure.py binds it

const ssDmnEnsureThrottle = 24 * 3600 // _daemon_ensure_throttle_seconds default

const ssDmnTaskQueryTimeout = 10 * time.Second // _windows_task_action_info's timeout

// Seams: tests replace them.
var (
	// DmnSandboxed is _daemon_snapshot_sandboxed(): the snapshot override
	// or a redirected home (both frozen at measure import).
	DmnSandboxed = func(c *settings.SsCtx) bool {
		return pyx.StripSpace(store.EnvOr(c.Env, "TOKEN_OPTIMIZER_SNAPSHOT_DIR")) != "" || quality.HomeRedirected(c.Env)
	}
	SsDmnServiceInstalled = quality.PtQServiceInstalled // _daemon_service_installed("Windows")
	SsDmnVerifyPort       = quality.PtQVerifyDaemonPort // _verify_daemon_port(timeout_seconds=1, retries=1, retry_sleep=0)
	ssDmnSpawn            = analytics.StSpawnDetached   // spawn_utils.spawn_detached
	ssDmnTaskXML          = ssDmnQueryTaskXML           // schtasks /Query /TN TokenOptimizerDashboard /XML ONE
	SsDmnNow              = time.Now                    // time.time()
)

// ssDmnNowS is time.time().
func ssDmnNowS() float64 { return float64(SsDmnNow().UnixNano()) / 1e9 }

// ssDmnThrottleS is _daemon_ensure_throttle_seconds().
func ssDmnThrottleS(c *settings.SsCtx) float64 {
	return float64(quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_DAEMON_ENSURE_THROTTLE", ssDmnEnsureThrottle))
}

// DmnMeasurePy is str(MEASURE_PY_PATH) (Path(measure.__file__).resolve());
// once measure.py is gone, the same place (settings.RpPluginScript).
func DmnMeasurePy(c *settings.SsCtx) string {
	p, _, ok := settings.RpPluginScript(c.Plan.Root, "measure.py")
	if !ok {
		pyx.Fail("measure.py path")
	}
	return p
}

// DmnVersion is TOKEN_OPTIMIZER_VERSION (_read_plugin_version("0.0.0")):
// <plugin root>/.claude-plugin/plugin.json "version", stripped, when the
// resolved measure.py sits at <root>/skills/token-optimizer/scripts/measure.py.
func DmnVersion(c *settings.SsCtx) string {
	here := DmnMeasurePy(c)
	dir := here
	for _, want := range []string{"measure.py", "scripts", "token-optimizer", "skills"} {
		if filepath.Base(dir) != want {
			return ssDmnDefaultVersion
		}
		dir = filepath.Dir(dir)
	}
	f := platform.ReadJSONOrSkip(filepath.Join(dir, ".claude-plugin", "plugin.json"), false)
	if f.State != platform.JsonFileOK {
		return ssDmnDefaultVersion // not a file / OSError / ValueError
	}
	obj, ok := f.V.(pyx.Dict)
	if !ok {
		pyx.Fail("plugin.json is not an object") // .get raises AttributeError at measure import
	}
	if v, has := pyx.DictGet(obj, "version"); has {
		if s, isStr := v.(string); isStr && pyx.StripSpace(s) != "" {
			return pyx.StripSpace(s)
		}
	}
	return ssDmnDefaultVersion
}

func ssDmnMarkerPath(c *settings.SsCtx) string { return filepath.Join(c.Snap, ssDmnInstallFailed) }

// DmnMarkerPresent is _daemon_install_failed_marker_present(): only a
// definitive "not found" reads as absent ('unknown' counts as present).
func DmnMarkerPresent(c *settings.SsCtx) bool {
	_, err := os.Stat(ssDmnMarkerPath(c))
	return err == nil || !os.IsNotExist(err)
}

// DmnInstallFailedReason is _daemon_install_failed_reason(): the first
// line of the marker, ok=false for None.
func DmnInstallFailedReason(c *settings.SsCtx) (string, bool) {
	data, err := os.ReadFile(ssDmnMarkerPath(c))
	if err != nil {
		return "", false
	}
	text := pyx.StripSpace(pyx.SsDmnUniversalNewlines(pyx.CmDecodeUTF8Replace(data))) // errors="replace"
	lines := pyx.SplitLines(text)
	if len(lines) == 0 {
		return "", false
	}
	return lines[0], true
}

// DmnClearMarker is _clear_daemon_install_failed_marker(): unlink (never a
// directory, never clearing a read-only attribute, like os.unlink), then a
// read-back; a marker that stayed earns the stderr warning.
func DmnClearMarker(c *settings.SsCtx) {
	p := ssDmnMarkerPath(c)
	name, err := windows.UTF16PtrFromString(p)
	if err == nil {
		err = windows.DeleteFile(name)
	}
	if err != nil && os.IsNotExist(err) {
		return
	}
	if !DmnMarkerPresent(c) {
		return
	}
	c.Warn("[Token Optimizer] Warning: could not remove " + p + " -- daemon self-heal stays " +
		"DISABLED until this file is removed (delete it manually, then " +
		"re-run: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon).\n")
}

// DmnResurrectionBlocked is _daemon_resurrection_blocked() is not None.
func DmnResurrectionBlocked(c *settings.SsCtx) bool {
	if DmnSandboxed(c) {
		return true
	}
	if _, err := os.Stat(filepath.Join(c.Snap, DmnThrash)); err == nil {
		return true // tombstoned
	}
	if pyx.PtQTruthy(c.ReadConfigFlag("daemon_disabled", false)) {
		return true
	}
	return DmnMarkerPresent(c)
}

// ssDmnThrottled is `time.time() - float(flag or 0) < throttle`, False where
// float() raises (the callers' except (TypeError, ValueError): pass).
func ssDmnThrottled(c *settings.SsCtx, key string) bool {
	last, ok := quality.PtQFloatOrZero(c.ReadConfigFlag(key, int64(0)))
	return ok && ssDmnNowS()-last < ssDmnThrottleS(c)
}

// ssDmnQueryTaskXML is the `schtasks /Query /TN TokenOptimizerDashboard /XML
// ONE` run of _windows_task_action_info (capture_output, text, timeout 10 s,
// CREATE_NO_WINDOW), decoded. ok=false: the query failed (OSError, timeout,
// non-zero exit).
func ssDmnQueryTaskXML() (string, bool) {
	cmd := exec.Command("schtasks", "/Query", "/TN", quality.PtQDaemonTaskName, "/XML", "ONE")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, io.Discard
	if err := cmd.Start(); err != nil {
		return "", false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return "", false
		}
	case <-time.After(ssDmnTaskQueryTimeout):
		_ = cmd.Process.Kill()
		<-done
		return "", false
	}
	return pyx.SsDmnUniversalNewlines(ssDmnDecodeConsole(out.Bytes())), true
}

// ssDmnInstalledTimeout is _daemon_service_installed's timeout (5 s).
const ssDmnInstalledTimeout = 5 * time.Second

// ssDmnTaskQuery is SessionStart's one `schtasks /Query /TN ... /XML ONE`,
// started early in the background (ssDmnTaskPrefetch). It also answers
// _daemon_service_installed: the plain /Query and the /XML ONE query exit
// alike (0 for a task this user can read; 1 for a missing task or one it may
// not read, checked on 160+ tasks), so "installed" is "the XML query exited
// 0 within the plain query's 5 s timeout".
type ssDmnTaskQuery struct {
	at     time.Time
	wait   func() ssDmnTaskAnswer
	once   sync.Once
	ans    ssDmnTaskAnswer
	failed bool // wait panicked
}

type ssDmnTaskAnswer struct {
	xml  string
	ok   bool
	fast bool // finished within ssDmnInstalledTimeout
}

// ssDmnTaskMemo holds the prefetched query. Only SessionStart arms it; every
// other caller queries the scheduler afresh, as before. A schtasks write of
// this process (ssDmn2Sch) disarms it, and so does age (ssDmn2JobPathsTTL).
var ssDmnTaskMemo struct {
	mu sync.Mutex
	q  *ssDmnTaskQuery
}

// ssDmnTaskPrefetch starts the task query in the background (once).
func ssDmnTaskPrefetch() {
	ssDmnTaskMemo.mu.Lock()
	defer ssDmnTaskMemo.mu.Unlock()
	if ssDmnTaskMemo.q != nil {
		return
	}
	query := ssDmnTaskXML
	ssDmnTaskMemo.q = &ssDmnTaskQuery{at: time.Now(), wait: platform.Async(func() ssDmnTaskAnswer {
		start := time.Now()
		xml, ok := query()
		return ssDmnTaskAnswer{xml: xml, ok: ok, fast: time.Since(start) < ssDmnInstalledTimeout}
	})}
}

// ssDmnTaskForget disarms the prefetched query: what it saw is stale.
func ssDmnTaskForget() {
	ssDmnTaskMemo.mu.Lock()
	ssDmnTaskMemo.q = nil
	ssDmnTaskMemo.mu.Unlock()
}

// ssDmnTaskPrefetched waits for the prefetched query; has=false when none is
// armed (or it is too old), and the caller queries afresh.
func ssDmnTaskPrefetched() (ans ssDmnTaskAnswer, has bool) {
	ssDmnTaskMemo.mu.Lock()
	q := ssDmnTaskMemo.q
	if q != nil && time.Since(q.at) >= ssDmn2JobPathsTTL {
		ssDmnTaskMemo.q, q = nil, nil
	}
	ssDmnTaskMemo.mu.Unlock()
	if q == nil {
		return ssDmnTaskAnswer{}, false
	}
	q.once.Do(func() {
		defer func() {
			if p := recover(); p != nil {
				// The query panicked: this caller fails as a synchronous run
				// would, and the next one queries afresh.
				q.failed = true
				ssDmnTaskForget()
				panic(p)
			}
		}()
		q.ans = q.wait()
	})
	if q.failed {
		return ssDmnTaskAnswer{}, false
	}
	return q.ans, true
}

// ssDmnTaskXMLNow is the task query: the prefetched one while it holds, else
// a fresh run.
func ssDmnTaskXMLNow() (string, bool) {
	if ans, has := ssDmnTaskPrefetched(); has {
		return ans.xml, ans.ok
	}
	return ssDmnTaskXML()
}

// ssDmnInstalledNow is SsDmnServiceInstalled(). Only a prefetched "installed"
// is reused: the prefetch starts right after daemon_revive_first spawned a
// daemon-revive child that may be installing the task at that moment, so a
// prefetched "not installed" is likely stale and the plain query runs afresh
// (a stale "no" would make daemon_ensure reinstall needlessly).
func ssDmnInstalledNow() bool {
	if ans, has := ssDmnTaskPrefetched(); has && ans.ok && ans.fast {
		return true
	}
	return SsDmnServiceInstalled()
}

// ssDmnDecodeConsole reads schtasks output: UTF-16 LE (with or without a BOM),
// UTF-8, or the console (OEM) code page. Python decodes with the ANSI code
// page, which garbles a non-ASCII user name and makes its own task look dead;
// reading the right one is deliberate.
func ssDmnDecodeConsole(out []byte) string {
	if len(out) >= 2 && (out[1] == 0 || out[0] == 0xff && out[1] == 0xfe) {
		units := make([]uint16, 0, len(out)/2)
		for i := 0; i+1 < len(out); i += 2 {
			units = append(units, uint16(out[i])|uint16(out[i+1])<<8)
		}
		if units[0] == 0xfeff {
			units = units[1:]
		}
		return strings.ReplaceAll(string(utf16.Decode(units)), "\x00", "")
	}
	raw := bytes.ReplaceAll(out, []byte{0}, nil)
	if utf8.Valid(raw) {
		return string(raw)
	}
	const oem = 1 // CP_OEMCP
	if n, err := windows.MultiByteToWideChar(oem, 0, &raw[0], int32(len(raw)), nil, 0); err == nil && n > 0 {
		wide := make([]uint16, n)
		if n, err = windows.MultiByteToWideChar(oem, 0, &raw[0], int32(len(raw)), &wide[0], n); err == nil {
			return string(utf16.Decode(wide[:n]))
		}
	}
	return strings.ToValidUTF8(string(raw), "�")
}

// Python's \s for a str pattern, restricted to ASCII.
const ssDmnPySpace = `[\t\n\x0b\f\r \x1c-\x1f]`

var (
	ssDmnCommandRe  = pyx.LazyRe(`(?is)<Command>(.*?)</Command>`)
	ssDmnSettingsRe = pyx.LazyRe(`(?is)<Settings>(.*?)</Settings>`)
	ssDmnEnabledRe  = pyx.LazyRe(`(?i)<Enabled>` + ssDmnPySpace + `*(true|false)` + ssDmnPySpace + `*</Enabled>`)
	ssDmnDriveRe    = pyx.LazyRe(`^[A-Za-z]:[\\/]`)
)

// ssDmnTaskAction is _windows_task_action_info()'s (command, enabled):
// has=false for (None, None); enabled is -1 (None), 0 (False) or 1 (True).
func ssDmnTaskAction() (command string, has bool, enabled int) {
	raw, ok := ssDmnTaskXMLNow()
	if !ok {
		return "", false, -1
	}
	m := ssDmnCommandRe().FindStringSubmatch(raw)
	if m == nil {
		return "", false, -1
	}
	command, enabled = pyx.StripSpace(m[1]), -1
	if s := ssDmnSettingsRe().FindStringSubmatch(raw); s != nil {
		if en := ssDmnEnabledRe().FindStringSubmatch(s[1]); en != nil {
			enabled = 0
			if strings.ToLower(en[1]) == "true" {
				enabled = 1
			}
		}
	}
	return command, true, enabled
}

// ssDmnXMLUnescape is xml.sax.saxutils.unescape(s, {"&quot;": '"', "&apos;": "'"}).
func ssDmnXMLUnescape(s string) string {
	for _, r := range [][2]string{{"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", `"`}, {"&apos;", "'"}, {"&amp;", "&"}} {
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	return s
}

// ssDmnCleanCommand is unescape(command).strip().strip('"').strip().
func ssDmnCleanCommand(command string) string {
	return pyx.StripSpace(strings.Trim(pyx.StripSpace(ssDmnXMLUnescape(command)), `"`))
}

// ssDmnIsConsoleFlasher is _windows_action_is_console_flasher(command).
func ssDmnIsConsoleFlasher(command string) bool {
	if command == "" {
		return false
	}
	name := strings.ReplaceAll(ssDmnCleanCommand(command), "/", `\`)
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.ToLower(strings.Trim(pyx.StripSpace(name), `"`))
	if strings.HasSuffix(name, ".cmd") || strings.HasSuffix(name, ".bat") {
		return name == hookmisc.SsDmnLauncherName
	}
	switch name {
	case "py.exe", "python.exe", "python3.exe": // _WINDOWS_CONSOLE_ACTION_EXES
		return true
	}
	return false
}

// ssDmnIsDeadPath is _windows_action_is_dead_path(command).
func ssDmnIsDeadPath(command string) bool {
	if command == "" {
		return false
	}
	cmd := ssDmnCleanCommand(command)
	if cmd == "" {
		return false
	}
	if !ssDmnDriveRe().MatchString(cmd) && !strings.HasPrefix(cmd, `\\`) {
		return false
	}
	_, err := os.Stat(cmd)
	return err != nil
}
