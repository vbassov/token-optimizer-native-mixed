package dbcore

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// RpScriptGone reports whether <root>/skills/token-optimizer/scripts/<name>
// is gone.
func RpScriptGone(root, name string) bool {
	return root != "" && quality.RpGone(filepath.Join(root, quality.RpScriptsDirRel, name))
}
