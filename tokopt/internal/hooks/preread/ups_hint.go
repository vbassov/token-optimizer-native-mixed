package preread

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// UpsNormalizeHintPath is normalize_hint_path(p) for an absolute, clean,
// ASCII path: symlinks and case resolved as far as the path exists.
func UpsNormalizeHintPath(p string) string {
	p = pyx.StripSpace(p)
	if p == "" {
		return ""
	}
	// Non-ASCII is fine: ptResolveExisting is CPython's GetFinalPathNameByHandle
	// on Windows, and a missing tail is joined back unchanged. Only text that is
	// not valid UTF-8 (a lone surrogate in Python) is left to Python.
	if strings.HasPrefix(p, "~") || !utf8.ValidString(p) || !posttool.IsAbsClean(p) || strings.HasPrefix(p, `\\`) {
		pyx.PtQFail("hint path that realpath may spell differently")
	}
	tail := ""
	cur := p
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, ok := platform.ResolveExisting(cur)
			if !ok {
				pyx.PtQFail("hint path this port cannot resolve")
			}
			if tail != "" {
				real = filepath.Join(real, tail)
			}
			return real
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}
