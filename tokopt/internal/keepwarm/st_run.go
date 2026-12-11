package keepwarm

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// StAtomicWrite is atomic_io.atomic_write(path, content, replace_symlink=True):
// a temp file in the same directory, then os.replace.
func StAtomicWrite(path, content string) bool {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return false
	}
	return platform.WriteStringAtomic(path, content, 0o600) == nil
}
