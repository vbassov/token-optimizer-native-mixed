//go:build windows

package main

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
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	ssDmnScriptName       = "dashboard-server.py"
	ssDmnLauncherName     = "dashboard-launcher.cmd" // WINDOWS_LAUNCHER_NAME
	ssDmnInstallFailed    = ".daemon-install-failed" // DAEMON_INSTALL_FAILED_BREADCRUMB
	ssDmnThrash           = ".daemon-thrash"         // DAEMON_THRASH_BREADCRUMB
	ssDmnDefaultVersion   = "0.0.0"                  // _read_plugin_version's default as measure.py binds it
	ssDmnEnsureThrottle   = 24 * 3600                // _daemon_ensure_throttle_seconds default
	ssDmnTaskQueryTimeout = 10 * time.Second         // _windows_task_action_info's timeout
)

// Seams: tests replace them.
var (
	// ssDmnSandboxed is _daemon_snapshot_sandboxed(): the snapshot override
	// or a redirected home (both frozen at measure import).
	ssDmnSandboxed = func(c *ssCtx) bool {
		return pyx.StripSpace(store.EnvOr(c.env, "TOKEN_OPTIMIZER_SNAPSHOT_DIR")) != "" || quality.HomeRedirected(c.env)
	}
	ssDmnServiceInstalled = quality.PtQServiceInstalled // _daemon_service_installed("Windows")
	ssDmnVerifyPort       = quality.PtQVerifyDaemonPort // _verify_daemon_port(timeout_seconds=1, retries=1, retry_sleep=0)
	ssDmnSpawn            = stSpawnDetached             // spawn_utils.spawn_detached
	ssDmnTaskXML          = ssDmnQueryTaskXML           // schtasks /Query /TN TokenOptimizerDashboard /XML ONE
	ssDmnNow              = time.Now                    // time.time()
)

// ssDmnRemoteLean is runtime._remote_lean_profile(). The run only starts where
// remote_host() is "" or "remote" (ssRun skips a cloud / Cowork VM), where
// is_claude_code_cloud() is False, so the answer is always False here.
func ssDmnRemoteLean(c *ssCtx) bool {
	switch strings.ToLower(pyx.StripSpace(store.EnvOr(c.env, "TOKEN_OPTIMIZER_REMOTE_LEAN"))) {
	case "0", "false", "no", "off":
		return false
	}
	if !platform.PtLocalHost() {
		pyx.PtQFail("remote host for the lean profile")
	}
	return false
}

// ssDmnNowS is time.time().
func ssDmnNowS() float64 { return float64(ssDmnNow().UnixNano()) / 1e9 }

// ssDmnThrottleS is _daemon_ensure_throttle_seconds().
func ssDmnThrottleS(c *ssCtx) float64 {
	return float64(quality.IntEnv(c.env, "TOKEN_OPTIMIZER_DAEMON_ENSURE_THROTTLE", ssDmnEnsureThrottle))
}

// ssDmnMeasurePy is str(MEASURE_PY_PATH) (Path(measure.__file__).resolve());
// once measure.py is gone, the same place (rpPluginScript).
func ssDmnMeasurePy(c *ssCtx) string {
	p, _, ok := rpPluginScript(c.plan.root, "measure.py")
	if !ok {
		pyx.PtQFail("measure.py path")
	}
	return p
}

// ssDmnMeasureCLI is _measure_cli() on Windows: `python "<measure.py>"`; the
// tokopt binary once measure.py is gone (rpMeasureCLI).
func ssDmnMeasureCLI(c *ssCtx) string {
	s, ok := rpMeasureCLI(c.plan.root)
	if !ok {
		pyx.PtQFail("measure.py path")
	}
	return s
}

// ssDmnVersion is TOKEN_OPTIMIZER_VERSION (_read_plugin_version("0.0.0")):
// <plugin root>/.claude-plugin/plugin.json "version", stripped, when the
// resolved measure.py sits at <root>/skills/token-optimizer/scripts/measure.py.
func ssDmnVersion(c *ssCtx) string {
	here := ssDmnMeasurePy(c)
	dir := here
	for _, want := range []string{"measure.py", "scripts", "token-optimizer", "skills"} {
		if filepath.Base(dir) != want {
			return ssDmnDefaultVersion
		}
		dir = filepath.Dir(dir)
	}
	f := platform.PtQReadJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), false)
	if f.State != platform.JsonFileOK {
		return ssDmnDefaultVersion // not a file / OSError / ValueError
	}
	obj, ok := f.V.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("plugin.json is not an object") // .get raises AttributeError at measure import
	}
	if v, has := pyx.JsonObjGet(obj, "version"); has {
		if s, isStr := v.(string); isStr && pyx.StripSpace(s) != "" {
			return pyx.StripSpace(s)
		}
	}
	return ssDmnDefaultVersion
}

// ---- the sticky install-failed marker ---------------------------------------------------

func ssDmnMarkerPath(c *ssCtx) string { return filepath.Join(c.snap, ssDmnInstallFailed) }

// ssDmnMarkerPresent is _daemon_install_failed_marker_present(): only a
// definitive "not found" reads as absent ('unknown' counts as present).
func ssDmnMarkerPresent(c *ssCtx) bool {
	_, err := os.Stat(ssDmnMarkerPath(c))
	return err == nil || !os.IsNotExist(err)
}

// ssDmnInstallFailedReason is _daemon_install_failed_reason(): the first
// line of the marker, ok=false for None.
func ssDmnInstallFailedReason(c *ssCtx) (string, bool) {
	data, err := os.ReadFile(ssDmnMarkerPath(c))
	if err != nil {
		return "", false
	}
	text := pyx.StripSpace(ssDmnUniversalNewlines(pyx.CmDecodeUTF8Replace(data))) // errors="replace"
	lines := pyx.SplitLines(text)
	if len(lines) == 0 {
		return "", false
	}
	return lines[0], true
}

// ssDmnClearMarker is _clear_daemon_install_failed_marker(): unlink (never a
// directory, never clearing a read-only attribute, like os.unlink), then a
// read-back; a marker that stayed earns the stderr warning.
func ssDmnClearMarker(c *ssCtx) {
	p := ssDmnMarkerPath(c)
	name, err := windows.UTF16PtrFromString(p)
	if err == nil {
		err = windows.DeleteFile(name)
	}
	if err != nil && os.IsNotExist(err) {
		return
	}
	if !ssDmnMarkerPresent(c) {
		return
	}
	c.Warn("[Token Optimizer] Warning: could not remove " + p + " -- daemon self-heal stays " +
		"DISABLED until this file is removed (delete it manually, then " +
		"re-run: " + ssDmnMeasureCLI(c) + " setup-daemon).\n")
}

// ssDmnResurrectionBlocked is _daemon_resurrection_blocked() is not None.
func ssDmnResurrectionBlocked(c *ssCtx) bool {
	if ssDmnSandboxed(c) {
		return true
	}
	if _, err := os.Stat(filepath.Join(c.snap, ssDmnThrash)); err == nil {
		return true // tombstoned
	}
	if pyx.PtQTruthy(c.readConfigFlag("daemon_disabled", false)) {
		return true
	}
	return ssDmnMarkerPresent(c)
}

// ssDmnThrottled is `time.time() - float(flag or 0) < throttle`, False where
// float() raises (the callers' except (TypeError, ValueError): pass).
func ssDmnThrottled(c *ssCtx, key string) bool {
	last, ok := quality.PtQFloatOrZero(c.readConfigFlag(key, int64(0)))
	return ok && ssDmnNowS()-last < ssDmnThrottleS(c)
}

// ---- the registered Scheduled Task -------------------------------------------------------

// ssDmnUniversalNewlines is text-mode reading's newline translation.
func ssDmnUniversalNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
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
	return ssDmnUniversalNewlines(ssDmnDecodeConsole(out.Bytes())), true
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
	raw, ok := ssDmnTaskXML()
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
		return name == ssDmnLauncherName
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
