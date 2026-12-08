package main

// ex_pointer.go: the command every archive pointer tells the model to run to
// recover a stored tool result ("expand pointer"), and how a command that
// looks like one is recognised.
//
// A pointer is `<plugin>/native/bin/tokopt.exe expand <key>` (the running
// binary where the plugin has none: tests, CI). exIsToidxExpand and the emit
// gate recognise it.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// exToidxPath is <plugin root>/native/bin/tokopt.exe as written for a pointer
// (resolved like Path.resolve), "" when there is no plugin root or no file.
func exToidxPath() string {
	if ptPluginRoot == "" {
		return ""
	}
	name := "tokopt"
	if runtime.GOOS == "windows" {
		name = "tokopt.exe"
	}
	real, ok := ptResolveExisting(filepath.Join(ptPluginRoot, "native", "bin", name))
	if !ok {
		return ""
	}
	if st, err := os.Stat(real); err != nil || st.IsDir() {
		return ""
	}
	return real
}

// exPointerCommand is the pointer's command for key. ok=false when no plugin
// root is known (the caller hands off).
func exPointerCommand(key string) (string, bool) {
	if ptPluginRoot == "" {
		return "", false
	}
	return ptShellPath(rpToidxPath(ptPluginRoot)) + " expand " + key, true
}

// exIsToidxExpand is: does `command` run THIS installation's `toidx expand`?
// The twin of recovery_output.is_expand_command for the toidx form: an
// absolute path whose resolved form is <plugin>/native/bin/tokopt.exe, then
// `expand`, then <key> and --flag value pairs, no shell operator. (false,
// false) = this port is not sure: hand off.
func exIsToidxExpand(command string) (isExpand, sure bool) {
	if !strings.Contains(command, "expand ") {
		return false, true
	}
	tokens, err := ptShlexPunct(command)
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
	want := exToidxPath()
	if want == "" {
		if ptPluginRoot == "" {
			return false, false
		}
		return false, true // no installed binary: nothing it could be
	}
	got, ok := ptResolveExisting(filepath.FromSlash(tokens[0]))
	if !ok {
		return false, true
	}
	return samePath(got, want), true
}
