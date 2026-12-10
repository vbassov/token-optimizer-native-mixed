package main

// fd_front.go: the hook front door without Python (package B of
// native/PYTHON-REMOVAL-INVENTORY.md).
//
// hooks/hooks.json starts `tokopt.exe hook --root <plugin root> <script> [args]`
// directly. This file is that command's entry:
//
//   - A hook never fails: whatever happens below, the exit code is 0 (Claude
//     Code treats other codes as errors).
//   - What a handler cannot judge it leaves alone: no output, no writes, and
//     one reason line in the handler's hand-off log.
//   - A binary that no longer matches the plugin's Go sources never runs. It
//     starts hooks/tokopt-bootstrap.ps1 (at most once per ten minutes) and
//     exits 0; the bootstrap downloads the binary the committed
//     native/tokopt.lock.json names, verifies its SHA-256 and installs it.

import (
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const fdBootstrapThrottle = 10 * time.Minute

// fdLogFailure appends one line to native-hook/front-door-errors.log (best
// effort, capped to the last 64 KiB when it grows past 128 KiB).
func fdLogFailure(msg string) {
	dir, ok := hookStateDir()
	if !ok {
		return
	}
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	p := filepath.Join(dir, "front-door-errors.log")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " " + msg + "\n")
	_ = f.Close()
	if st, err := os.Stat(p); err == nil && st.Size() > 128*1024 {
		if data, err := os.ReadFile(p); err == nil {
			_ = os.WriteFile(p, data[len(data)-64*1024:], 0o600)
		}
	}
}

// fdKickBootstrap starts the bootstrap script detached and hidden. root is the
// plugin root; binDir holds the binary and the throttle marker.
func fdKickBootstrap(root, binDir string) {
	script := filepath.Join(root, "hooks", "tokopt-bootstrap.ps1")
	if !isFileFollow(script) {
		return
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		return
	}
	// The fixed system path, never a PATH lookup.
	ps := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if !isFileFollow(ps) {
		return
	}
	marker := filepath.Join(binDir, ".bootstrap-attempt")
	if st, err := os.Stat(marker); err == nil && time.Since(st.ModTime()) < fdBootstrapThrottle {
		return
	}
	// Epoch seconds: hooks/tokopt-launch.sh reads the content, not the mtime.
	now := []byte(strconv.FormatInt(time.Now().Unix(), 10) + "\n")
	if os.MkdirAll(binDir, 0o777) != nil || os.WriteFile(marker, now, 0o666) != nil {
		return
	}
	fdSpawn([]string{ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-WindowStyle", "Hidden", "-File", script, "-Root", root}, os.Environ(), root)
}

// fdSpawn starts the bootstrap (a variable for the tests).
var fdSpawn = stSpawnDetached

// fdRunHook is `tokopt hook --root DIR script [args]`. It returns the process
// exit code (always 0). script is the dispatch key hooks.json passes.
func fdRunHook(args []string) (code int) {
	defer fdStartProfile()()
	defer func() {
		if r := recover(); r != nil {
			fdLogFailure("panic in hook front door")
			code = 0
		}
	}()
	if !hookPlatformSupported() || len(args) < 3 || args[0] != "--root" {
		return 0 // nothing to dispatch
	}
	ssHookProcess = true
	hookStartedAt = time.Now() // the runner budgets count from here (hookBudgetAfterStart)
	root, scriptRel, scriptArgs := args[1], args[2], args[3:]
	// The command line names the live plugin root (hooks.json looked for a
	// sibling version when the host's CLAUDE_PLUGIN_ROOT is gone, or has no
	// binary yet).
	if cur := pyStrip(os.Getenv("CLAUDE_PLUGIN_ROOT")); cur != "" && !samePath(cur, root) {
		_ = os.Setenv("CLAUDE_PLUGIN_ROOT", root)
	}
	if !binaryMatchesSources() {
		hookTrace("stale")
		if exe, err := os.Executable(); err == nil && root != "" {
			fdKickBootstrap(root, filepath.Dir(exe))
		}
		return 0
	}
	plan := planHook(root, scriptRel, scriptArgs)
	hookTrace([]string{"exit", "fast"}[plan.kind])
	if plan.kind == planExit {
		return 0
	}
	switch {
	case postToolEligible(scriptRel, scriptArgs):
		runPostTool(plan) // posttool.go
	case prrEligible(scriptRel, scriptArgs):
		runPreRead(plan) // prr_hook.go: PreToolUse:Read
	case upsEligible(scriptRel, scriptArgs):
		runUserPrompt(plan) // ups_run.go: UserPromptSubmit
	default:
		if run := nativeHookFor(scriptRel, scriptArgs); run != nil {
			run(plan, scriptArgs) // rg_handoff.go: guard, codemap, stop, session start, ...
		}
	}
	return 0
}
