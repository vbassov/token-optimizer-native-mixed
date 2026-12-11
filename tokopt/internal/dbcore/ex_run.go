package dbcore

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// ExFindPluginRoot is the plugin tree the binary lives in
// (<root>/tokopt/bin/tokopt.exe, or another build below <root>/tokopt).
func ExFindPluginRoot() string {
	isRoot := func(dir string) bool {
		return ExExists(filepath.Join(dir, "skills", "token-optimizer", "pricing", "prices.json"))
	}
	if exe, err := os.Executable(); err == nil {
		if real, ok := platform.ResolveExisting(exe); ok {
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
