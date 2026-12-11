package settings

// rp_pyfree.go: what tokopt uses in place of the plugin's Python files once
// they are deleted (CUTOVER-PLAN.md steps 3-4, in git history:
// `git show dc0a5264:docs/archive/native/CUTOVER-PLAN.md`). While a file
// ships, every caller keeps the output that matches Python; once it is missing
// the binary's form takes over (decision 3 for the expand pointer).

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// RpPluginScript is str(Path(<root>/skills/token-optimizer/scripts/<name>).resolve()):
// present=true when the file exists. A missing file keeps its place
// (resolve(strict=False) keeps the missing tail): the resolved scripts
// directory joined with name, or the plain path when that directory is gone
// too. ok=false: no root, or a path whose resolve this port cannot reproduce.
func RpPluginScript(root, name string) (path string, present, ok bool) {
	if root == "" {
		return "", false, false
	}
	p := filepath.Join(root, quality.RpScriptsDirRel, name)
	if real, ok := platform.ResolveExisting(p); ok {
		return real, true, true
	}
	if !quality.RpGone(p) {
		return "", false, false
	}
	if dir, ok := platform.ResolveExisting(filepath.Dir(p)); ok {
		return filepath.Join(dir, name), false, true
	}
	if !filepath.IsAbs(p) {
		return "", false, false
	}
	return p, false, true
}

// RpBinPath is the binary a command hint names once measure.py is gone:
// <root>/tokopt/bin/tokopt.exe resolved, else the running executable.
func RpBinPath(root string) string {
	name := "tokopt.exe"
	if root != "" {
		if real, ok := platform.ResolveExisting(platform.PluginExe(root)); ok && platform.IsFileFollow(real) {
			return real
		}
	}
	if exe, err := os.Executable(); err == nil {
		if real, ok := platform.ResolveExisting(exe); ok {
			return real
		}
		return exe
	}
	return name
}

// RpMeasureCLI is _measure_cli() on Windows while measure.py ships
// (`python "<resolved measure.py>"`), and the tokopt binary once it is gone.
// ok=false: the measure.py path cannot be resolved the way Python does.
func RpMeasureCLI(root string) (string, bool) {
	p, present, ok := RpPluginScript(root, "measure.py")
	if !ok {
		return "", false
	}
	if present {
		return "python " + PtShellPath(p), true
	}
	return PtShellPath(RpBinPath(root)), true
}

// RpScriptSource is the text of a plugin data module: the file while it
// ships, else the copy generated into Go (rp_shipped_hooks.go). ok=false:
// the file exists but cannot be read as UTF-8.
func RpScriptSource(dir, name, embedded string) (string, bool) {
	p := filepath.Join(dir, name)
	b, err := os.ReadFile(p)
	if err != nil {
		if quality.RpGone(p) {
			return embedded, true
		}
		return "", false
	}
	if !quality.Utf8Valid(b) {
		return "", false
	}
	return string(b), true
}
