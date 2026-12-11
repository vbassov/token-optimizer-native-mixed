//go:build windows

package analytics

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// McTranscripts is CLAUDE_DIR/projects/*/<match>; a listing error fails as
// Python's traceback does.
func McTranscripts(e *platform.Env, visit func(dir string)) {
	base := filepath.Join(e.ClaudeDir, "projects")
	if !quality.PtQExists(base) {
		return
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		ledger.McFail("the projects directory does not list: " + err.Error()) // iterdir() raises
	}
	for _, d := range dirs {
		dir := filepath.Join(base, d.Name())
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			visit(dir)
		}
	}
}
