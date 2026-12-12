//go:build windows

package sessionstart

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The prefetched task query answers both the action and "installed" with one
// scheduler run; a schtasks write of this process disarms it, so the next
// question queries afresh. Without a prefetch every question runs its own.
func TestSsDmnTaskPrefetch(t *testing.T) {
	oldXML, oldInst, oldRun := ssDmnTaskXML, SsDmnServiceInstalled, Dmn2Schtasks
	t.Cleanup(func() {
		ssDmnTaskXML, SsDmnServiceInstalled, Dmn2Schtasks = oldXML, oldInst, oldRun
		ssDmnTaskForget()
	})
	queries, plain := 0, 0
	ssDmnTaskXML = func() (string, bool) {
		queries++
		return "<Command>C:\\x\\tokopt.exe</Command>", true
	}
	SsDmnServiceInstalled = func() bool { plain++; return false }
	Dmn2Schtasks = func([]string, time.Duration) ssDmn2Proc { return ssDmn2Proc{} }

	ssDmnTaskForget()
	if cmd, has, _ := ssDmnTaskAction(); !has || cmd != `C:\x\tokopt.exe` || queries != 1 {
		t.Fatalf("unarmed: action %q %v after %d queries", cmd, has, queries)
	}
	if ssDmnInstalledNow() || plain != 1 {
		t.Fatalf("unarmed: installed must come from the plain query (%d)", plain)
	}

	queries, plain = 0, 0
	ssDmnTaskPrefetch()
	ssDmnTaskPrefetch() // once
	for range 3 {
		if _, has, _ := ssDmnTaskAction(); !has {
			t.Fatal("prefetched action lost")
		}
		if !ssDmnInstalledNow() {
			t.Fatal("prefetched query exited 0: installed")
		}
	}
	if queries != 1 || plain != 0 {
		t.Fatalf("armed: %d XML queries and %d plain ones, want 1 and 0", queries, plain)
	}

	ssDmn2Sch([]string{"/End"}, 0)
	ssDmnTaskAction()
	if queries != 2 {
		t.Fatalf("after a write: %d queries, want a fresh one", queries)
	}
	ssDmnInstalledNow()
	if plain != 1 {
		t.Fatalf("after a write: installed must query afresh (%d)", plain)
	}

	// A failed query reads as not installed, as the plain query would.
	ssDmnTaskXML = func() (string, bool) { return "", false }
	ssDmnTaskPrefetch()
	if ssDmnInstalledNow() {
		t.Fatal("a failed query reads as installed")
	}
}

// An installed Python task is re-registered to tokopt.exe, without writing a
// Python script and without adding hook output; once the task points at the
// binary, nothing runs. A task that starts this version's binary from its
// 6.0.x folder (platform.LegacyExeRel) is re-registered to the current one.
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
	exe := platform.PluginExe(root)
	write(exe, "x")
	write(filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version":"5.0.0"}`)
	write(filepath.Join(root, "skills", "token-optimizer", "scripts", "keep"), "")
	write(filepath.Join(snap, ssDmn2DashboardName), "<html></html>")

	oldSandbox, oldXML := DmnSandboxed, ssDmnTaskXML
	oldRun, oldNet, oldVerify := Dmn2Schtasks, ssDmn2Netstat, ssDmn2VerifyPortFull
	oldSleep, oldToken := ssDmn2Sleep, ssDmn2NewToken
	t.Cleanup(func() {
		DmnSandboxed, ssDmnTaskXML = oldSandbox, oldXML
		Dmn2Schtasks, ssDmn2Netstat, ssDmn2VerifyPortFull = oldRun, oldNet, oldVerify
		ssDmn2Sleep, ssDmn2NewToken = oldSleep, oldToken
	})

	command := filepath.Join(dir, "pythonw.exe")
	var calls []string
	var created string // the <Command> of the last /Create
	DmnSandboxed = func(*settings.SsCtx) bool { return false }
	ssDmnTaskXML = func() (string, bool) { return "<Command>" + command + "</Command>", true }
	Dmn2Schtasks = func(args []string, _ time.Duration) ssDmn2Proc {
		calls = append(calls, args[0])
		if args[0] == "/Create" {
			created = ssDmn2TestXMLCommand(t, args[2])
		}
		return ssDmn2Proc{}
	}
	ssDmn2Netstat = func() (string, bool) { return "", false }
	ssDmn2VerifyPortFull = func(*settings.SsCtx) bool { return true }
	ssDmn2Sleep = func(time.Duration) {}
	ssDmn2NewToken = func() (string, error) { return "tok-0123456789abcdef", nil }

	env := map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR":                 snap,
		"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER": "1",
		"USERNAME": "tester",
	}
	c := &settings.SsCtx{Plan: settings.HookPlan{Root: root}, Home: dir, Snap: snap, Env: &platform.Env{
		ClaudeDir: dir,
		Now:       time.Now(),
		Lookup:    func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}}

	ssEHDaemonUpdate(c)
	if want := []string{"/End", "/End", "/Create", "/Run"}; !slices.Equal(calls, want) {
		t.Fatalf("schtasks calls = %v, want %v", calls, want)
	}
	if !platform.SamePath(created, exe) {
		t.Errorf("task created for %q, want %q", created, exe)
	}
	if _, err := os.Stat(filepath.Join(snap, hookmisc.SsDmnScriptName)); !os.IsNotExist(err) {
		t.Errorf("the Python daemon script was written: %v", err)
	}
	if c.Out.Len() != 0 {
		t.Errorf("hook output = %q, want none", c.Out.String())
	}

	command, calls = exe, nil
	ssEHDaemonUpdate(c)
	if len(calls) != 0 {
		t.Errorf("a current task was touched: %v", calls)
	}

	// The same version's binary in the 6.0.x folder, still on disk.
	legacy := platform.LegacyPluginExe(root)
	write(legacy, "x")
	command, calls, created = legacy, nil, ""
	ssEHDaemonUpdate(c)
	if want := []string{"/End", "/End", "/Create", "/Run"}; !slices.Equal(calls, want) {
		t.Fatalf("former layout: schtasks calls = %v, want %v", calls, want)
	}
	if !platform.SamePath(created, exe) {
		t.Errorf("former layout: task created for %q, want %q", created, exe)
	}
}

// ssDmn2TestXMLCommand is the <Command> of the task XML file (UTF-16LE, BOM).
func ssDmn2TestXMLCommand(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b = b[min(2, len(b)):]
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	s := string(utf16.Decode(u))
	_, rest, _ := strings.Cut(s, "<Command>")
	cmd, _, _ := strings.Cut(rest, "</Command>")
	return strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&apos;", "'").Replace(cmd)
}
