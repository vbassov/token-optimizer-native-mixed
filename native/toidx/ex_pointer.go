package main

// ex_pointer.go: the command every archive pointer tells the model to run to
// recover a stored tool result ("expand pointer"), and how a command that
// looks like one is recognised.
//
// Two engines can serve `expand`: the original `python measure.py expand` and
// `toidx expand`. A pointer names the engine that is serving the hooks:
//
//   - the running binary is <plugin>/native/bin/toidx.exe (the installed copy
//     every native hook runs from): `<that path> expand <key>`;
//   - anything else (a test binary, CI's native/toidx/dist/toidx.exe, a hook
//     that Python is running): `python measure.py expand <key>`, byte for byte
//     what refetch_fingerprint.expand_command prints.
//
// TOKEN_OPTIMIZER_EXPAND_POINTER=python|toidx forces one form (toidx only
// when <plugin>/native/bin/toidx.exe exists). Both forms are always
// recognised (exIsToidxExpand, the emit gate), so transcripts that hold either
// keep working. Cut-over (native/PYTHON-REMOVAL-INVENTORY.md, package G) makes
// the toidx form the only one by returning true from exPointerToidx.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// exToidxPath is <plugin root>/native/bin/toidx.exe as written for a pointer
// (resolved like Path.resolve), "" when there is no plugin root or no file.
func exToidxPath() string {
	if ptPluginRoot == "" {
		return ""
	}
	name := "toidx"
	if runtime.GOOS == "windows" {
		name = "toidx.exe"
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

// exPointerToidx reports whether pointers name `toidx expand`, and the
// toidx path to print. Once measure.py is gone the toidx form is the only
// one (decision 3 of native/CUTOVER-PLAN.md).
func exPointerToidx() (string, bool) {
	if rpScriptGone(ptPluginRoot, "measure.py") {
		p := exToidxPath()
		return p, p != ""
	}
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_EXPAND_POINTER"))) {
	case "python":
		return "", false
	case "toidx":
		p := exToidxPath()
		return p, p != ""
	}
	p := exToidxPath()
	if p == "" {
		return "", false
	}
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	if real, ok := ptResolveExisting(exe); ok {
		exe = real
	}
	if !samePath(exe, p) {
		return "", false
	}
	return p, true
}

// exPointerCommand is the pointer's command for key: ptExpandCommand's
// replacement. ok=false when no plugin root is known (the caller hands off).
func exPointerCommand(key string) (string, bool) {
	if p, yes := exPointerToidx(); yes {
		return ptShellPath(p) + " expand " + key, true
	}
	return ptExpandCommandPython(key)
}

// exIsToidxExpand is: does `command` run THIS installation's `toidx expand`?
// The twin of recovery_output.is_expand_command for the toidx form: an
// absolute path whose resolved form is <plugin>/native/bin/toidx.exe, then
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
	if name != "toidx.exe" && name != "toidx" {
		return false, true
	}
	if !ptExpandTailOK(tokens[2:]) {
		return false, true
	}
	if !ptASCII(tokens[0]) {
		return false, false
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
