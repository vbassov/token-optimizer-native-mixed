package main

// The shell commands of hooks/hooks.json, run by Git Bash against throwaway
// plugin roots: they must exit 0 whatever is missing, hand toidx the right
// arguments, and never wait for the background bootstrap.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fdHookCommand struct {
	event, command, target string
}

func fdHookCommands(t *testing.T) []fdHookCommand {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "hooks", "hooks.json"))
	if err != nil {
		t.Skip("hooks.json not next to the sources")
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var out []fdHookCommand
	for event, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				_, after, ok := strings.Cut(h.Command, `"$X" hook --root "$D" `)
				target, _, ok2 := strings.Cut(after, "; elif ")
				if !ok || !ok2 {
					t.Fatalf("%s: unexpected command shape: %s", event, h.Command)
				}
				out = append(out, fdHookCommand{event, h.Command, target})
			}
		}
	}
	return out
}

func fdGitBash(t *testing.T) string {
	t.Helper()
	// Never a PATH lookup: System32\bash.exe is WSL.
	p := filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe")
	if _, err := os.Stat(p); err != nil {
		t.Skip("Git Bash is not installed")
	}
	return p
}

func fdBash(t *testing.T, bash, command, pluginRoot string) (code int, stdout string, took time.Duration) {
	t.Helper()
	cmd := exec.Command(bash, "-c", command)
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "CLAUDE_PLUGIN_ROOT="+pluginRoot)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	start := time.Now()
	err := cmd.Run()
	took = time.Since(start)
	if err != nil {
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		t.Logf("stderr: %s", errOut.String())
	}
	return cmd.ProcessState.ExitCode(), out.String(), took
}

// fdBareRoot is a plugin version with the fallback launcher and a bootstrap
// that only records that it ran, then stays alive.
func fdBareRoot(t *testing.T, root string) {
	t.Helper()
	launcher, err := os.ReadFile(filepath.Join("..", "..", "hooks", "toidx-launch.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "hooks", "toidx-launch.sh"), strings.ReplaceAll(string(launcher), "\r\n", "\n"))
	write(t, filepath.Join(root, "hooks", "toidx-bootstrap.ps1"),
		"param([string]$Root)\r\nSet-Content -LiteralPath (Join-Path $Root 'ran.txt') -Value $Root\r\nStart-Sleep -Seconds 30\r\n")
}

func fdWaitFile(p string) bool {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func TestFdHooksJSONPassesTargets(t *testing.T) {
	onlyWindows(t)
	bash := fdGitBash(t)
	root := filepath.ToSlash(t.TempDir())
	fdBareRoot(t, root)
	if err := os.MkdirAll(filepath.Join(root, "native", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stand-in that prints its arguments and fails.
	write(t, filepath.Join(root, "native", "bin", "toidx.exe"), "#!/bin/sh\necho \"$@\"\nexit 3\n")
	commands := fdHookCommands(t)
	if len(commands) != 16 {
		t.Fatalf("%d commands", len(commands))
	}
	for _, c := range commands {
		script, _, _ := strings.Cut(c.target, " ")
		if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(script))); err != nil {
			t.Errorf("%s: target %s is not in the plugin", c.event, script)
		}
		code, out, _ := fdBash(t, bash, c.command, root)
		if want := "hook --root " + root + " " + c.target + "\n"; code != 0 || out != want {
			t.Errorf("%s: code %d, output %q, want %q", c.event, code, out, want)
		}
	}
}

func TestFdHooksJSONWithoutBinary(t *testing.T) {
	onlyWindows(t)
	bash := fdGitBash(t)
	command := fdHookCommands(t)[0].command
	quiet := func(name, pluginRoot string) {
		t.Helper()
		code, out, took := fdBash(t, bash, command, pluginRoot)
		if code != 0 || out != "" || took > 20*time.Second {
			t.Errorf("%s: code %d, output %q, took %s", name, code, out, took)
		}
	}

	quiet("no plugin at all", filepath.Join(t.TempDir(), "gone", "9.9.9"))

	throttled := t.TempDir()
	fdBareRoot(t, throttled)
	if err := os.MkdirAll(filepath.Join(throttled, "native", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(throttled, "native", "bin", ".bootstrap-attempt"), strconv.FormatInt(time.Now().Unix(), 10)+"\n")
	quiet("attempt made a moment ago", throttled)
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(filepath.Join(throttled, "ran.txt")); err == nil {
		t.Error("throttled bootstrap ran")
	}

	// The first attempt starts the bootstrap and does not wait for it.
	fresh := t.TempDir()
	fdBareRoot(t, fresh)
	quiet("first attempt", fresh)
	if !fdWaitFile(filepath.Join(fresh, "ran.txt")) {
		t.Error("bootstrap did not start")
	}

	// The host still names a removed version: the newest sibling takes over.
	parent := t.TempDir()
	fdBareRoot(t, filepath.Join(parent, "2.0.0"))
	fdBareRoot(t, filepath.Join(parent, "10.0.0"))
	quiet("removed version", filepath.Join(parent, "1.0.0"))
	if !fdWaitFile(filepath.Join(parent, "10.0.0", "ran.txt")) {
		t.Error("newest sibling did not bootstrap")
	}
}
