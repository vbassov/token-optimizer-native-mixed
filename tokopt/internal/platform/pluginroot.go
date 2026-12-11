package platform

// pluginroot.go: finding the plugin tree the running binary belongs to.

import (
	"os"
	"path/filepath"
)

func ExExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// ExFindPluginRoot is the plugin tree the binary lives in
// (<root>/tokopt/bin/tokopt.exe, or another build below <root>/tokopt).
func ExFindPluginRoot() string {
	isRoot := func(dir string) bool {
		return ExExists(filepath.Join(dir, "skills", "token-optimizer", "pricing", "prices.json"))
	}
	if exe, err := os.Executable(); err == nil {
		if real, ok := ResolveExisting(exe); ok {
			exe = real
		}
		for dir := filepath.Dir(exe); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if isRoot(dir) {
				return dir
			}
		}
	}
	if env := os.Getenv("CLAUDE_PLUGIN_ROOT"); env != "" && isRoot(env) {
		return env
	}
	return ""
}
