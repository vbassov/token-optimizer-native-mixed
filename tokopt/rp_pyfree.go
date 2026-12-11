package main

// rp_pyfree.go: what tokopt uses in place of the plugin's Python files once
// they are deleted (CUTOVER-PLAN.md steps 3-4, in git history:
// `git show dc0a5264:docs/archive/native/CUTOVER-PLAN.md`). While a file
// ships, every caller keeps the output that matches Python; once it is missing
// the binary's form takes over (decision 3 for the expand pointer).

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// rpScriptsDirRel is the plugin's Python scripts directory below the root.
var rpScriptsDirRel = filepath.Join("skills", "token-optimizer", "scripts")

// rpGone reports whether p does not exist at all (a dangling link or an
// unreadable entry does not count).
func rpGone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// rpScriptGone reports whether <root>/skills/token-optimizer/scripts/<name>
// is gone.
func rpScriptGone(root, name string) bool {
	return root != "" && rpGone(filepath.Join(root, rpScriptsDirRel, name))
}

// rpPluginScript is str(Path(<root>/skills/token-optimizer/scripts/<name>).resolve()):
// present=true when the file exists. A missing file keeps its place
// (resolve(strict=False) keeps the missing tail): the resolved scripts
// directory joined with name, or the plain path when that directory is gone
// too. ok=false: no root, or a path whose resolve this port cannot reproduce.
func rpPluginScript(root, name string) (path string, present, ok bool) {
	if root == "" {
		return "", false, false
	}
	p := filepath.Join(root, rpScriptsDirRel, name)
	if real, ok := platform.ResolveExisting(p); ok {
		return real, true, true
	}
	if !rpGone(p) {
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

// rpEvalPluginScript is filepath.EvalSymlinks of the plugin script; once the
// file is gone, of its directory, joined with name.
func rpEvalPluginScript(root, name string) (string, error) {
	p := filepath.Join(root, rpScriptsDirRel, name)
	real, err := filepath.EvalSymlinks(p)
	if err != nil && rpGone(p) {
		if dir, derr := filepath.EvalSymlinks(filepath.Dir(p)); derr == nil {
			return filepath.Join(dir, name), nil
		}
	}
	return real, err
}

// rpBinPath is the binary a command hint names once measure.py is gone:
// <root>/tokopt/bin/tokopt.exe resolved, else the running executable.
func rpBinPath(root string) string {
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

// rpMeasureCLI is _measure_cli() on Windows while measure.py ships
// (`python "<resolved measure.py>"`), and the tokopt binary once it is gone.
// ok=false: the measure.py path cannot be resolved the way Python does.
func rpMeasureCLI(root string) (string, bool) {
	p, present, ok := rpPluginScript(root, "measure.py")
	if !ok {
		return "", false
	}
	if present {
		return "python " + ptShellPath(p), true
	}
	return ptShellPath(rpBinPath(root)), true
}

// rpHookScriptPath is run.py's resolved script path for a hook command
// (`tokopt hook --root <root> <scriptRel> ...`). While the script ships it
// must be a file below the root, as run.py requires. Once it is gone, a
// script that tokopt serves natively keeps its place: its resolved directory
// joined with its name. ok=false: nothing to dispatch.
func rpHookScriptPath(root, scriptRel string, scriptArgs []string) (string, bool) {
	candidate := filepath.Join(root, scriptRel)
	if platform.IsFileFollow(candidate) {
		p, err := platform.ResolveStrict(candidate)
		if err != nil || !platform.IsRelativeTo(p, root) {
			return "", false
		}
		return p, true
	}
	if !rpGone(candidate) || !rpServedNatively(scriptRel, scriptArgs) {
		return "", false
	}
	dir, err := platform.ResolveStrict(filepath.Dir(candidate))
	if err != nil {
		return "", false
	}
	p := filepath.Join(dir, filepath.Base(candidate))
	if !platform.IsRelativeTo(p, root) {
		return "", false
	}
	return p, true
}

// rpServedNatively reports whether fdRunHook has a Go handler for the hook.
func rpServedNatively(scriptRel string, scriptArgs []string) bool {
	return postToolEligible(scriptRel, scriptArgs) || prrEligible(scriptRel, scriptArgs) ||
		upsEligible(scriptRel, scriptArgs) || nativeHookFor(scriptRel, scriptArgs) != nil
}

// rpScriptSource is the text of a plugin data module: the file while it
// ships, else the copy generated into Go (rp_shipped_hooks.go). ok=false:
// the file exists but cannot be read as UTF-8.
func rpScriptSource(dir, name, embedded string) (string, bool) {
	p := filepath.Join(dir, name)
	b, err := os.ReadFile(p)
	if err != nil {
		if rpGone(p) {
			return embedded, true
		}
		return "", false
	}
	if !utf8Valid(b) {
		return "", false
	}
	return string(b), true
}
