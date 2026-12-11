package main

// fd_front.go: the hook front door without Python (package B of
// PYTHON-REMOVAL-INVENTORY.md, `git show dc0a5264:docs/archive/native/<file>`).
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
//     tokopt/tokopt.lock.json names, verifies its SHA-256 and installs it.

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/report"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/preread"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/prompt"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const fdBootstrapThrottle = 10 * time.Minute

// fdLogFailure appends one line to native-hook/front-door-errors.log (best
// effort, rotated at 128 KiB: pt_logrotate.go).
func fdLogFailure(msg string) {
	dir, ok := platform.HookStateDir()
	if !ok {
		return
	}
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	_ = platform.PtAppendLog(filepath.Join(dir, "front-door-errors.log"),
		[]byte(time.Now().Format("2006-01-02T15:04:05")+" "+msg+"\n"), 0o600, 128*1024)
}

// fdKickBootstrap starts the bootstrap script detached and hidden. root is the
// plugin root; binDir holds the binary and the throttle marker.
func fdKickBootstrap(root, binDir string) {
	script := filepath.Join(root, "hooks", "tokopt-bootstrap.ps1")
	if !platform.IsFileFollow(script) {
		return
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		return
	}
	// The fixed system path, never a PATH lookup.
	ps := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if !platform.IsFileFollow(ps) {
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
var fdSpawn = analytics.StSpawnDetached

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
	if !platform.HookPlatformSupported() || len(args) < 3 || args[0] != "--root" {
		return 0 // nothing to dispatch
	}
	settings.SsHookProcess = true
	posttool.HookStartedAt = time.Now() // the runner budgets count from here (posttool.HookBudgetAfterStart)
	// hooks.json names its targets by verb; the handlers key on the script path (hk_targets.go).
	root, scriptRel, scriptArgs := args[1], platform.HookTargetKey(args[2]), args[3:]
	// The command line names the live plugin root (hooks.json looked for a
	// sibling version when the host's CLAUDE_PLUGIN_ROOT is gone, or has no
	// binary yet).
	if cur := pyx.StripSpace(os.Getenv("CLAUDE_PLUGIN_ROOT")); cur != "" && !platform.SamePath(cur, root) {
		_ = os.Setenv("CLAUDE_PLUGIN_ROOT", root)
	}
	if !binaryMatchesSources() {
		codemap.HookTrace("stale")
		if exe, err := os.Executable(); err == nil && root != "" {
			fdKickBootstrap(root, filepath.Dir(exe))
		}
		return 0
	}
	plan := planHook(root, scriptRel, scriptArgs)
	codemap.HookTrace([]string{"exit", "fast"}[plan.Kind])
	if plan.Kind == planExit {
		return 0
	}
	platform.PtPluginRoot = plan.Root // the one plugin root of this hook process
	switch {
	case posttool.PostToolEligible(scriptRel, scriptArgs):
		posttool.RunPostTool(plan) // posttool.go
	case preread.PrrEligible(scriptRel, scriptArgs):
		preread.RunPreRead(plan) // prr_hook.go: PreToolUse:Read
	case prompt.UpsEligible(scriptRel, scriptArgs):
		prompt.RunUserPrompt(plan) // ups_run.go: UserPromptSubmit
	default:
		if run := report.NativeHookFor(scriptRel, scriptArgs); run != nil {
			run(plan, scriptArgs) // rg_handoff.go: guard, codemap, stop, session start, ...
		}
	}
	return 0
}
