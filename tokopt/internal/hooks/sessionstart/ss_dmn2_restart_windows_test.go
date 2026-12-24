//go:build windows

package sessionstart

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// The restart ends only a daemon that is dead, older, another program's or
// hung: a newer one and a slow one of this plugin keep running.
func TestSsDmn2RestartLeavesLiveDaemon(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache", "token-optimizer")
	root := filepath.Join(cache, "6.2.0")
	snap := filepath.Join(dir, "snap")
	exe := platform.PluginExe(root)
	testkit.WriteFile(t, exe, "x")
	testkit.WriteFile(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version":"6.2.0"}`)
	testkit.WriteFile(t, filepath.Join(root, "skills", "token-optimizer", "scripts", "keep"), "")
	testkit.WriteFile(t, filepath.Join(snap, ssDmn2DashboardName), "<html></html>")
	older := platform.PluginExe(filepath.Join(cache, "6.1.0"))
	newer := platform.PluginExe(filepath.Join(cache, "6.3.0"))
	foreign := `C:\Python\pythonw.exe`

	oldSandbox, oldXML, oldRun, oldNet, oldNow := DmnSandboxed, ssDmnTaskXML, Dmn2Schtasks, ssDmn2Netstat, SsDmnNow
	oldSleep, oldHealth, oldKill, oldImage := ssDmn2Sleep, ssDmn2Health, ssDmn2KillIf, ssDmn2ImageOf
	t.Cleanup(func() {
		DmnSandboxed, ssDmnTaskXML, Dmn2Schtasks, ssDmn2Netstat, SsDmnNow = oldSandbox, oldXML, oldRun, oldNet, oldNow
		ssDmn2Sleep, ssDmn2Health, ssDmn2KillIf, ssDmn2ImageOf = oldSleep, oldHealth, oldKill, oldImage
		ssDmnTaskForget()
	})

	const pid = 4242
	var (
		calls  []string
		killed bool
		served string // what /api/health reports, "" = no answer
		image  string // the listener's image, "" = nothing listens
		clock  = time.Unix(1_800_000_000, 0)
	)
	DmnSandboxed = func(*settings.SsCtx) bool { return false }
	ssDmnTaskXML = func() (string, bool) { return "<Command>" + exe + "</Command>", true }
	SsDmnNow = func() time.Time { return clock }
	Dmn2Schtasks = func(args []string, _ time.Duration) ssDmn2Proc {
		calls = append(calls, args[0])
		if args[0] == "/Run" && image == "" {
			served = "6.2.0"
		}
		return ssDmn2Proc{}
	}
	ssDmn2Netstat = func() (string, bool) {
		if image == "" {
			return "", true
		}
		return "  TCP    127.0.0.1:24842    0.0.0.0:0    LISTENING    4242\n", true
	}
	ssDmn2Sleep = func(time.Duration) {}
	ssDmn2Health = func() (string, bool) {
		if served == "" {
			return "", false
		}
		return `{"server": "token-optimizer-daemon", "version": "` + served + `"}`, true
	}
	ssDmn2ImageOf = func(uint32) string { return image }
	ssDmn2KillIf = func(p uint32, ok func(string) bool) bool {
		if p != pid || !ok(image) {
			return false
		}
		killed, image = true, ""
		return true
	}
	env := map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR":                 snap,
		"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER": "1",
		"TOKEN_OPTIMIZER_DAEMON_VERIFY_TIMEOUT":        "0.01",
		"USERNAME":                                     "tester",
	}
	ctx := &settings.SsCtx{Plan: settings.HookPlan{Root: root}, Home: dir, Snap: snap, Env: &platform.Env{
		ClaudeDir: dir,
		Now:       time.Now(),
		Lookup:    func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}}
	fresh := func() {
		_ = os.RemoveAll(filepath.Join(snap, "config"))
	}
	run := func(name, srv, img, wantStatus string, wantCalls []string, wantKilled bool) {
		t.Helper()
		calls, killed, served, image = nil, false, srv, img
		ssDmnTaskForget()
		if got := ssDmn2Restart(ctx); got != wantStatus {
			t.Errorf("%s: status %q, want %q", name, got, wantStatus)
		}
		if !slices.Equal(calls, wantCalls) {
			t.Errorf("%s: schtasks calls = %v, want %v", name, calls, wantCalls)
		}
		if killed != wantKilled {
			t.Errorf("%s: killed = %v", name, killed)
		}
	}
	restart := []string{"/End", "/Run"}

	fresh()
	run("newer version answering", "6.3.0", newer, "noop-healthy", nil, false)
	run("same version answering", "6.2.0", exe, "restarted", nil, false)
	run("dead", "", "", "restarted", restart, false)
	run("older version answering", "6.1.0", older, "restarted", restart, true)
	run("older daemon silent", "", older, "restarted", restart, true)
	run("another program silent", "", foreign, "restarted", restart, false)

	for _, tc := range []struct{ name, img string }{{"this version", exe}, {"newer version", newer}} {
		fresh()
		run(tc.name+" silent, first sight", "", tc.img, "noop-slow", nil, false)
		clock = clock.Add((ssDmn2HungAfter - 1) * time.Second)
		run(tc.name+" still slow", "", tc.img, "noop-slow", nil, false)
		clock = clock.Add(time.Second)
		run(tc.name+" hung", "", tc.img, "restarted", restart, true)
	}

	// An answer in between starts the count again.
	fresh()
	run("silent", "", exe, "noop-slow", nil, false)
	clock = clock.Add(time.Hour)
	run("answers", "6.2.0", exe, "restarted", nil, false)
	run("silent again", "", exe, "noop-slow", nil, false)
}
