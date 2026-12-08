package main

// fd_front.go: the hook front door without Python (package B of
// native/PYTHON-REMOVAL-INVENTORY.md).
//
// hooks/hooks.json starts `tokopt.exe hook --root <plugin root> <script> [args]`
// directly. This file is that command's entry:
//
//   - A hook never fails: whatever happens below, the exit code is 0 (run.py
//     ignored its child's status too; Claude Code treats other codes as errors).
//   - No interpreter record is needed. A hand-off to a Python original gets
//     the interpreter from fdPython(); with none, the hand-off does not run.
//   - A binary that no longer matches the plugin's Go sources never runs. It
//     starts hooks/tokopt-bootstrap.ps1 (at most once per ten minutes) and
//     exits 0; the bootstrap downloads the binary the committed
//     native/tokopt.lock.json names, verifies its SHA-256 and installs it.
//   - TOKEN_OPTIMIZER_NATIVE_HOOK=0 (or NATIVE_INDEX=0) is the way back to the
//     Python run.py, while that file exists.
//
// The legacy form `tokopt hook <path to run.py> <script> [args]` is still
// accepted: native/tests/hook_equivalence*.py run both doors side by side.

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
	rec, ok := hookRecordPath()
	if !ok {
		return
	}
	dir := filepath.Dir(rec)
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

// fdRunHook is `toidx hook ...`: args are `--root DIR script [args]` or the
// legacy `run.py script [args]`. It returns the process exit code (always 0).
func fdRunHook(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fdLogFailure("panic in hook front door")
			code = 0
		}
	}()
	if !hookPlatformSupported() {
		return 0
	}
	runPy, root, rest := "", "", args
	switch {
	case len(args) >= 2 && args[0] == "--root":
		root, rest = args[1], args[2:]
		runPy = filepath.Join(root, "hooks", "run.py") // only its directory is used
		// The command line names the live plugin root (hooks.json looked for a
		// sibling version when the host's CLAUDE_PLUGIN_ROOT is gone, or has
		// no binary yet). run.py gave the child the live root in that case.
		if cur := pyStrip(os.Getenv("CLAUDE_PLUGIN_ROOT")); cur != "" && !samePath(cur, root) {
			_ = os.Setenv("CLAUDE_PLUGIN_ROOT", root)
		}
	case len(args) >= 1:
		runPy, rest = args[0], args[1:]
		root = filepath.Dir(filepath.Dir(runPy))
	}
	if len(rest) == 0 {
		return 0 // run.py: nothing to dispatch
	}
	if !binaryMatchesSources() {
		hookTrace("stale")
		if exe, err := os.Executable(); err == nil && root != "" {
			fdKickBootstrap(root, filepath.Dir(exe))
		}
		return 0
	}
	interp := "" // "" is fine: a hand-off then simply cannot run
	if !rpScriptGone(root, "measure.py") {
		interp, _ = fdPython() // without Python's files there is nothing to look up
	}
	if os.Getenv("TOKEN_OPTIMIZER_NATIVE_HOOK") == "0" || os.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") == "0" {
		hookTrace("python")
		if interp != "" {
			_, _ = spawnWait(interp, append([]string{runPy}, rest...), os.Environ(), 0)
		}
		return 0
	}
	plan := planHook(runPy, rest[0], rest[1:])
	hookTrace([]string{"exit", "fast"}[plan.kind])
	if plan.kind == planExit {
		return 0
	}
	scriptRel, scriptArgs := rest[0], rest[1:]
	switch {
	case postToolEligible(scriptRel, scriptArgs):
		runPostTool(interp, plan) // posttool.go
	case prrEligible(scriptRel, scriptArgs):
		runPreRead(interp, plan) // prr_hook.go: PreToolUse:Read
	case upsEligible(scriptRel, scriptArgs):
		runUserPrompt(interp, plan) // ups_run.go: UserPromptSubmit
	default:
		if run := nativeHookFor(scriptRel, scriptArgs); run != nil {
			run(interp, plan, scriptArgs) // rg_handoff.go: guard, codemap, stop, session start, ...
		} else if interp != "" {
			_, _ = spawnWait(interp, plan.args, plan.env, 120)
		}
	}
	return 0
}
