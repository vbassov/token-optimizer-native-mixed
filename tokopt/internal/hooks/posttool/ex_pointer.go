package posttool

// ex_pointer.go: the command every archive pointer tells the model to run to
// recover a stored tool result ("expand pointer"), and how a command that
// looks like one is recognised.
//
// A pointer is `<plugin>/tokopt/bin/tokopt.exe expand <key>` (the running
// binary where the plugin has none: tests, CI). exIsBinExpand and the emit
// gate recognise it. A pointer written by 6.0.x names the binary's former
// folder (platform.LegacyExeRel) inside its own version folder, never this one, so it
// was never this install's binary.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// exBinPath is <plugin root>/tokopt/bin/tokopt.exe as written for a pointer
// (resolved like Path.resolve), "" when there is no plugin root or no file.
func exBinPath() string {
	if platform.PtPluginRoot == "" {
		return ""
	}
	real, ok := platform.ResolveExisting(platform.PluginExe(platform.PtPluginRoot))
	if !ok {
		return ""
	}
	if st, err := os.Stat(real); err != nil || st.IsDir() {
		return ""
	}
	return real
}

// ExPointerCommand is the pointer's command for key. ok=false when no plugin
// root is known (the caller hands off).
func ExPointerCommand(key string) (string, bool) {
	if platform.PtPluginRoot == "" {
		return "", false
	}
	return settings.PtShellPath(settings.RpBinPath(platform.PtPluginRoot)) + " expand " + key, true
}

// exIsBinExpand is: does `command` run THIS installation's `tokopt expand`?
// The twin of recovery_output.is_expand_command for the binary's form: an
// absolute path whose resolved form is <plugin>/tokopt/bin/tokopt.exe, then
// `expand`, then <key> and --flag value pairs, no shell operator. (false,
// false) = this port is not sure: hand off.
func exIsBinExpand(command string) (isExpand, sure bool) {
	if !strings.Contains(command, "expand ") {
		return false, true
	}
	tokens, err := pyx.PtShlexPunct(command)
	if err != nil {
		return false, true
	}
	if len(tokens) < 3 || tokens[1] != "expand" {
		return false, true
	}
	name := strings.ToLower(filepath.Base(strings.ReplaceAll(tokens[0], `\`, "/")))
	if name != "tokopt.exe" && name != "tokopt" {
		return false, true
	}
	if !ptExpandTailOK(tokens[2:]) {
		return false, true
	}
	if !filepath.IsAbs(tokens[0]) && !strings.HasPrefix(tokens[0], "/") {
		return false, true
	}
	want := exBinPath()
	if want == "" {
		if platform.PtPluginRoot == "" {
			return false, false
		}
		return false, true // no installed binary: nothing it could be
	}
	got, ok := platform.ResolveExisting(filepath.FromSlash(tokens[0]))
	if !ok {
		return false, true
	}
	return platform.SamePath(got, want), true
}
