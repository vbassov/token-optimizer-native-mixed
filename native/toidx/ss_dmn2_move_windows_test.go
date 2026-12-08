//go:build windows

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// In Go-daemon mode an installed Python task is re-registered to tokopt.exe,
// without writing the Python script and without adding hook output; once the
// task points at the binary, nothing runs.
func TestSsDmn2MoveTask(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "5.0.0")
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
	exe := filepath.Join(root, "native", "bin", "tokopt.exe")
	write(exe, "x")
	write(filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version":"5.0.0"}`)
	write(filepath.Join(root, "skills", "token-optimizer", "scripts", "keep"), "")
	write(filepath.Join(snap, ssDmn2DashboardName), "<html></html>")

	oldMode, oldSandbox, oldXML := ssDmn2LaunchGoDaemon, ssDmnSandboxed, ssDmnTaskXML
	oldRun, oldNet, oldVerify := ssDmn2Schtasks, ssDmn2Netstat, ssDmn2VerifyPortFull
	oldSleep, oldToken := ssDmn2Sleep, ssDmn2NewToken
	t.Cleanup(func() {
		ssDmn2LaunchGoDaemon, ssDmnSandboxed, ssDmnTaskXML = oldMode, oldSandbox, oldXML
		ssDmn2Schtasks, ssDmn2Netstat, ssDmn2VerifyPortFull = oldRun, oldNet, oldVerify
		ssDmn2Sleep, ssDmn2NewToken = oldSleep, oldToken
	})

	command := filepath.Join(dir, "pythonw.exe")
	var calls []string
	ssDmn2LaunchGoDaemon = true
	ssDmnSandboxed = func(*ssCtx) bool { return false }
	ssDmnTaskXML = func() (string, bool) { return "<Command>" + command + "</Command>", true }
	ssDmn2Schtasks = func(args []string, _ time.Duration) ssDmn2Proc {
		calls = append(calls, args[0])
		return ssDmn2Proc{}
	}
	ssDmn2Netstat = func() (string, bool) { return "", false }
	ssDmn2VerifyPortFull = func(*ssCtx) bool { return true }
	ssDmn2Sleep = func(time.Duration) {}
	ssDmn2NewToken = func() (string, error) { return "tok-0123456789abcdef", nil }

	env := map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR":                 snap,
		"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER": "1",
		"USERNAME": "tester",
	}
	c := &ssCtx{plan: hookPlan{root: root}, home: dir, snap: snap, env: &ptQEnv{
		claudeDir: dir,
		now:       time.Now(),
		lookup:    func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}}

	ssEHDaemonUpdate(c)
	if want := []string{"/End", "/End", "/Create", "/Run"}; !slices.Equal(calls, want) {
		t.Fatalf("schtasks calls = %v, want %v", calls, want)
	}
	if _, err := os.Stat(filepath.Join(snap, ssDmnScriptName)); !os.IsNotExist(err) {
		t.Errorf("the Python daemon script was written: %v", err)
	}
	if c.out.Len() != 0 {
		t.Errorf("hook output = %q, want none", c.out.String())
	}

	command, calls = exe, nil
	ssEHDaemonUpdate(c)
	if len(calls) != 0 {
		t.Errorf("a current task was touched: %v", calls)
	}
}
