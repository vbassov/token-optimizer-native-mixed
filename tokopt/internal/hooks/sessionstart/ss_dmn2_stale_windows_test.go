//go:build windows

package sessionstart

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// A daemon of an older version of this plugin that still serves after the
// task moved is stopped and the task runs again; a daemon of this or a newer
// version, and a listener that is not this plugin's older binary, are left
// alone. Only the matching PID is ever terminated.
func TestSsDmn2ReplaceStale(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache", "token-optimizer")
	root := filepath.Join(cache, "6.2.0")
	snap := filepath.Join(dir, "snap")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	exe := platform.PluginExe(root)
	write(exe, "x")
	write(filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version":"6.2.0"}`)
	write(filepath.Join(root, "skills", "token-optimizer", "scripts", "keep"), "")
	write(filepath.Join(snap, ssDmn2DashboardName), "<html></html>")
	stale := platform.PluginExe(filepath.Join(cache, "6.1.0"))
	legacy := platform.LegacyPluginExe(filepath.Join(cache, "6.0.2"))
	newer := platform.PluginExe(filepath.Join(cache, "6.3.0"))
	foreign := platform.PluginExe(filepath.Join(dir, "other-marketplace", "6.1.0"))

	oldSandbox, oldXML, oldRun, oldNet := DmnSandboxed, ssDmnTaskXML, Dmn2Schtasks, ssDmn2Netstat
	oldSleep, oldHealth, oldKill, oldImage := ssDmn2Sleep, ssDmn2Health, ssDmn2KillIf, ssDmn2ImageOf
	t.Cleanup(func() {
		DmnSandboxed, ssDmnTaskXML, Dmn2Schtasks, ssDmn2Netstat = oldSandbox, oldXML, oldRun, oldNet
		ssDmn2Sleep, ssDmn2Health, ssDmn2KillIf, ssDmn2ImageOf = oldSleep, oldHealth, oldKill, oldImage
		ssDmnTaskForget()
	})

	const pid = 4242
	var (
		calls   []string
		killed  []uint32
		served  string // what /api/health reports
		image   string // the listener's image
		bound   bool   // the listener holds the port
		taskCmd = exe
	)
	DmnSandboxed = func(*settings.SsCtx) bool { return false }
	ssDmnTaskXML = func() (string, bool) { return "<Command>" + taskCmd + "</Command>", true }
	Dmn2Schtasks = func(args []string, _ time.Duration) ssDmn2Proc {
		calls = append(calls, args[0])
		if args[0] == "/Run" && !bound {
			served = "6.2.0" // the task starts this version
		}
		return ssDmn2Proc{}
	}
	ssDmn2Netstat = func() (string, bool) {
		if !bound {
			return "  TCP    0.0.0.0:135    0.0.0.0:0    LISTENING    900\n", true
		}
		return "  TCP    0.0.0.0:135    0.0.0.0:0    LISTENING    900\n" +
			"  TCP    127.0.0.1:24842    0.0.0.0:0    LISTENING    4242\n", true
	}
	ssDmn2Sleep = func(time.Duration) {}
	ssDmn2Health = func() (string, bool) {
		if served == "" {
			return "", false
		}
		return `{"server": "token-optimizer-daemon", "version": "` + served + `"}`, true
	}
	ssDmn2ImageOf = func(p uint32) string {
		if p == pid && bound {
			return image
		}
		return ""
	}
	ssDmn2KillIf = func(p uint32, ok func(string) bool) bool {
		if p != pid || !bound || !ok(image) {
			return false
		}
		killed = append(killed, p)
		bound = false
		return true
	}
	env := map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR":                 snap,
		"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER": "1",
		"USERNAME": "tester",
	}
	newCtx := func() *settings.SsCtx {
		return &settings.SsCtx{Plan: settings.HookPlan{Root: root}, Home: dir, Snap: snap, Env: &platform.Env{
			ClaudeDir: dir,
			Now:       time.Now(),
			Lookup:    func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		}}
	}
	run := func(name, srv, img string, wantCalls []string, wantKilled bool) {
		t.Helper()
		calls, killed, served, image, bound, taskCmd = nil, nil, srv, img, true, exe
		ssDmnTaskForget()
		c := newCtx()
		ssDmn2ReplaceStale(c)
		if !slices.Equal(calls, wantCalls) {
			t.Errorf("%s: schtasks calls = %v, want %v", name, calls, wantCalls)
		}
		if wantKilled != (len(killed) == 1 && killed[0] == pid) || len(killed) > 1 {
			t.Errorf("%s: killed %v, want killed=%v", name, killed, wantKilled)
		}
		if wantKilled && !strings.Contains(c.Err.String(), "v"+srv+" replaced by v6.2.0") {
			t.Errorf("%s: notice %q", name, c.Err.String())
		}
	}

	run("older own daemon", "6.1.0", stale, []string{"/End", "/Run"}, true)
	run("older own daemon, 6.0.x layout", "6.0.2", legacy, []string{"/End", "/Run"}, true)
	run("same version", "6.2.0", exe, nil, false)
	run("newer daemon", "6.3.0", newer, nil, false)
	run("another install's daemon", "6.1.0", foreign, nil, false)
	run("a non-tokopt listener", "5.13.76", `C:\Python\pythonw.exe`, nil, false)

	// The task still points elsewhere: ssDmn2MoveTask's case, nothing here.
	calls, killed, served, image, bound, taskCmd = nil, nil, "6.1.0", stale, true, stale
	ssDmnTaskForget()
	ssDmn2ReplaceStale(newCtx())
	if len(calls) != 0 || len(killed) != 0 {
		t.Errorf("task not moved: calls %v, killed %v", calls, killed)
	}
}

// ssDmn2StaleOwnImage accepts only this plugin's older binaries.
func TestSsDmn2StaleOwnImage(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "token-optimizer")
	root := filepath.Join(cache, "6.2.0")
	c := &settings.SsCtx{Plan: settings.HookPlan{Root: root}, Snap: t.TempDir()}
	for _, tc := range []struct {
		image string
		want  bool
	}{
		{platform.PluginExe(filepath.Join(cache, "6.1.0")), true},
		{platform.LegacyPluginExe(filepath.Join(cache, "5.13.76")), true},
		{strings.ToUpper(platform.PluginExe(filepath.Join(cache, "6.1.0"))), true},
		{platform.PluginExe(root), false},                                    // this version
		{platform.PluginExe(filepath.Join(cache, "6.2.1")), false},           // newer
		{platform.PluginExe(filepath.Join(cache, "dev")), false},             // no version
		{filepath.Join(cache, "6.1.0", "tokopt", "tokopt.exe"), false},       // not in bin
		{filepath.Join(cache, "6.1.0", "tokopt", "bin", "other.exe"), false}, // not tokopt
		{platform.PluginExe(filepath.Join(t.TempDir(), "6.1.0")), false},     // another folder
		{"", false},
	} {
		if got := ssDmn2StaleOwnImage(c, tc.image, "6.2.0"); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.image, got, tc.want)
		}
	}
}
