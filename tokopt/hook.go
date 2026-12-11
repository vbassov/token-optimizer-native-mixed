package main

// tokopt hook: the hook front door (Windows only; see tokopt/README.md,
// "Hooks").
//
// hooks/hooks.json runs `tokopt hook --root <plugin root> <script_rel> [args...]`
// directly (fd_front.go is the entry). planHook below decides what the hook
// should do:
//
//   - exit: exit 0 without running anything (plugin disabled, the Cowork copy
//     standing down, consent opted out, a bad target path, the prompt hook
//     switched off).
//   - fast: run the handler (posttool.go, prr_hook.go, ups_run.go,
//     rg_handoff.go). What it cannot judge it leaves alone and logs why.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type hookPlanKind int

const (
	planExit hookPlanKind = iota
	planFast
)

type hookPlan struct {
	kind hookPlanKind
	env  []string // fast: environment for processes the handler starts
	root string   // fast: the resolved plugin root the target lives in
}

// ---- per-user native-hook directory -------------------------------------------

// ---- small Python-semantics helpers ------------------------------------------

// run.py's own checks (host disable switch, Cowork stand-down, consent, the
// runtime override) are in fd_run.go.

// checkConsent is run.py's _check_consent, which the Python SessionStart and
// UserPromptSubmit runners import and call themselves (backfill write
// included). sure is always true now: every case fdConsent meets is decided.
func checkConsent() (allowed, sure bool) {
	return fdConsent(), true
}

// ---- run.py main() -------------------------------------------------------------

// planHook mirrors run.py main() up to the dispatch (fd_run.go has its
// checks). root is the plugin root the command line names.
func planHook(root, scriptRel string, scriptArgs []string) hookPlan {
	exit := hookPlan{kind: planExit}

	hooksDir, err := platform.ResolveStrict(filepath.Join(root, "hooks"))
	if err != nil {
		return exit // no hooks directory: nothing to dispatch
	}
	selfRoot := filepath.Dir(hooksDir)
	prRaw := pyx.StripSpace(os.Getenv("CLAUDE_PLUGIN_ROOT"))

	if fdPluginDisabledByHost(prRaw) || fdCoworkStandDown(prRaw) {
		return exit
	}
	if scriptRel == "hooks/userpromptsubmit_runner.py" && pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_HOOKS_USERPROMPTSUBMIT")) == "0" {
		return exit
	}
	if strings.ContainsRune(scriptRel, ':') {
		// A drive-relative path ("C:x.py"). hooks.json only ever names fixed
		// relative targets, so a colon never occurs; pathlib would at best
		// resolve it beside the root, and "do nothing" is the safe answer.
		return exit
	}
	if filepath.IsAbs(scriptRel) || strings.HasPrefix(scriptRel, "/") || strings.HasPrefix(scriptRel, "\\") {
		return exit
	}
	for _, part := range platform.PathParts(scriptRel) {
		if part == ".." {
			return exit
		}
	}

	stale := prRaw != "" && !platform.IsDirFollow(prRaw)
	rootPath := selfRoot
	if prRaw != "" && !stale {
		rootPath = prRaw
	}
	rootResolved, err := platform.ResolveStrict(rootPath)
	if err != nil {
		return exit
	}
	// The script must be a file below the root; once the Python script is
	// gone, one that tokopt serves keeps its place (rp_pyfree.go).
	scriptPath, ok := rpHookScriptPath(rootResolved, scriptRel, scriptArgs)
	if !ok {
		return exit
	}

	exempt := scriptRel == "hooks/userpromptsubmit_runner.py" || scriptRel == "hooks/sessionstart_runner.py"
	for i, a := range scriptArgs {
		if i >= 2 {
			break
		}
		if a == "ensure-health" || a == "consent" || a == "v5" {
			exempt = true
		}
	}
	if !exempt && !fdConsent() {
		return exit
	}

	env := os.Environ()
	st := platform.PathStem(scriptPath)
	if st == "stop_runner" || (len(scriptArgs) > 0 && scriptArgs[0] == "session-end-flush") {
		env = platform.SetEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_PID", strconv.Itoa(os.Getppid()))
		// run.py drops an inherited start stamp; it sets one only on POSIX.
		env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_START")
	}
	if stale {
		env = platform.SetEnv(env, "CLAUDE_PLUGIN_ROOT", rootResolved)
	}
	fdRuntimeWarn()
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_RUNTIME", "claude")
	return hookPlan{kind: planFast, env: env, root: rootResolved}
}

// binaryMatchesSources: a release copy installed by hooks/tokopt-bootstrap.ps1
// carries a "<exe>.digest" marker (the source digest the committed
// tokopt/tokopt.lock.json names); it may only run while the plugin's Go sources
// are the ones it was built from. A local build has no marker. The binary is
// installed at <plugin>/tokopt/bin/tokopt.exe and the sources are
// <plugin>/tokopt, its parent's parent.
func binaryMatchesSources() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	want, err := os.ReadFile(exe + ".digest")
	if err != nil {
		return os.IsNotExist(err)
	}
	got, ok := platform.CachedSourceDigest(filepath.Dir(filepath.Dir(exe)))
	platform.HookCacheSave()
	return ok && strings.TrimSpace(string(want)) == got
}

// hookTrace is a test hook (tokopt/rehearsal.ps1): it records
// which path was taken.
func hookTrace(kind string) {
	if trace := os.Getenv("TOKOPT_HOOK_TRACE"); trace != "" {
		_ = os.WriteFile(trace, []byte(kind+"\n"), 0o600)
	}
}

// runHook is `tokopt hook --root DIR script [args]` (fd_front.go). The exit
// code is always 0.
func runHook(args []string) int { return fdRunHook(args) }
