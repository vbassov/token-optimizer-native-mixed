//go:build windows

package sessionstart

// ss_misc2_vscode_windows.go: the due half of lifecycle._ensure_vscode_extension()
// (skills/token-optimizer/scripts/_measure/lifecycle.py), called from
// ssEHVSCode once the opt-out, the editor/CLI detection and the 24 h throttle
// have said "due": stamp vscode_ext_last_check, `<cli> --list-extensions`
// (15 s), and when the extension is not listed `<cli> --install-extension
// alexgreensh.token-optimizer-statusline` (120 s), printing the one-line
// notice when that succeeds. Both children go through the ledger.SsMisc2Exec seam.
//
// Popen passes no application name, so CreateProcess looks the bare CLI
// name up itself (".exe" appended): the usual `code.cmd` shim on PATH is not
// found and the check ends there, as it does in Python.

import (
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssMisc2VSCodeExtID is measure._VSCODE_EXTENSION_ID.
const ssMisc2VSCodeExtID = "alexgreensh.token-optimizer-statusline"

// ssMisc2VSCodeCLI is _detect_vscode_family_cli(): (label, cli name), "" when
// none. ssEHVSCode has already run the same detection, so it only repeats it
// for the label and the name.
func ssMisc2VSCodeCLI(c *settings.SsCtx) (string, string) {
	lower := func(k string) string {
		v, _ := c.Env.Getenv(k)
		return pyx.HookLower(v)
	}
	bundle := lower("__CFBundleIdentifier")
	ipc := lower("VSCODE_IPC_HOOK") + lower("VSCODE_GIT_ASKPASS_MAIN")
	label, preferred := "VS Code", []string(nil)
	switch {
	case strings.Contains(bundle, "cursor") || strings.Contains(ipc, "cursor"):
		label, preferred = "Cursor", []string{"cursor"}
	case strings.Contains(bundle, "windsurf") || strings.Contains(bundle, "exafunction") || strings.Contains(ipc, "windsurf"):
		label, preferred = "Windsurf", []string{"windsurf"}
	case strings.Contains(bundle, "vscodium") || strings.Contains(ipc, "codium"):
		label, preferred = "VSCodium", []string{"codium"}
	}
	for _, name := range append(preferred, "code", "code-insiders", "cursor", "windsurf", "codium") {
		if ssMiscWhich(c, name) {
			return label, name
		}
	}
	return "", ""
}

// ssMisc2PyLowerHas is `needle in hay.lower()` for an ASCII lower-case
// needle: U+0130 lowers to "i" + U+0307 in Python (Go: a bare "i").
func ssMisc2PyLowerHas(hay, needle string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(hay, "İ", "i̇")), needle)
}

// ssMisc2VSCodeDue runs the due check.
func ssMisc2VSCodeDue(c *settings.SsCtx) {
	label, cli := ssMisc2VSCodeCLI(c)
	if cli == "" {
		return
	}
	if !c.WriteConfigFlag("vscode_ext_last_check", analytics.SsMiscNowS()) {
		return // with no throttle every session would start the VS Code CLI
	}
	exe, found := keepwarm.SsMisc2CreateProcessPath(c, cli)
	if !found {
		return // FileNotFoundError (an OSError)
	}
	env := ledger.SsMiscBaseEnv(c)
	listed, err := ledger.SsMisc2Exec([]string{exe, "--list-extensions"}, env, 15*time.Second)
	if err != nil {
		return
	}
	out, _ := ledger.SsMisc2Text(c, listed.Stdout) // None: (stdout or "") is ""
	ledger.SsMisc2Text(c, listed.Stderr)
	if listed.Rc == 0 && ssMisc2PyLowerHas(out, ssMisc2VSCodeExtID) {
		return // already installed
	}
	r, err := ledger.SsMisc2Exec([]string{exe, "--install-extension", ssMisc2VSCodeExtID}, env, 120*time.Second)
	if err != nil {
		return
	}
	ledger.SsMisc2Text(c, r.Stdout)
	ledger.SsMisc2Text(c, r.Stderr)
	if r.Rc == 0 {
		optOut := "measure.py setup-vscode-extension --uninstall"
		if dbcore.RpScriptGone(c.Plan.Root, "measure.py") {
			optOut = `set "vscode_ext_disabled": true in Token Optimizer's config.json`
		}
		c.Print("  [Token Optimizer] Installed the VS Code status-bar extension in " + label + ". " +
			"Reload the window to see it (Cmd/Ctrl+Shift+P -> Reload Window). " +
			"Opt out anytime: " + optOut)
	}
}
