package quality

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptQResolveMissing is Path(abs).resolve() for a path whose leaf does not
// exist (ntpath.realpath, strict=False): the longest existing ancestor,
// resolved, followed by the components that are missing; a root that does not
// resolve either comes back as it is. ok=false is the OSError realpath raises
// for an error outside its allowed list (hook_path.go). A missing component
// that is a dangling symlink resolves differently in Python (the link is
// followed textually), so it is refused.
func ptQResolveMissing(abs string) (string, bool) {
	var tail []string
	cur := abs
	for {
		if _, err := os.Lstat(cur); err == nil {
			pyx.PtQFail("dangling symlink in a transcript path")
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), true
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{r}, tail...)...), true
		}
		if !platform.HookResolveSoftErr(err) {
			return "", false
		}
	}
}
