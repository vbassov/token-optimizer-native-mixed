package prompt

// ups_cold_path.go: continuity._confine_transcript_path for the cold guard,
// with Path.resolve()'s non-strict behaviour: a transcript that does not exist
// yet (the first prompt of a session, before the host wrote the file) resolves
// to its parent's real path plus the missing tail instead of failing.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// upsResolveNonStrict is Path.resolve(strict=False) for an absolute path
// (hook_path.go); ok=false is the OSError it raises.
func upsResolveNonStrict(abs string) (string, bool) {
	r, err := platform.HookResolveNonStrict(abs)
	return r, err == nil
}

// UpsConfineTranscript is _confine_transcript_path(path): the resolved path,
// or ok=false for None (a symlink, or a path outside <claude dir>/projects).
func UpsConfineTranscript(e *platform.Env, p string) (string, bool) {
	p, expanded := platform.ExpandUser(p)
	if !expanded {
		return "", false // expanduser() raises: None
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false // OSError in resolve(): None
	}
	if li, err := os.Lstat(abs); err == nil && li.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	resolved, ok := upsResolveNonStrict(abs)
	if !ok {
		return "", false // OSError in resolve(): None
	}
	root, ok := upsResolveNonStrict(filepath.Join(e.ClaudeDir, "projects"))
	if !ok {
		pyx.PtQFail("projects directory that does not resolve") // an OSError Python does not catch
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolved, true
}
