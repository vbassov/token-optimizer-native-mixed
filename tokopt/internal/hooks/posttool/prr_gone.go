package posttool

// prr_gone.go: the Read of a file that no longer exists (read_cache.py
// _handle_read_impl, the two os.stat failures):
//
//   - no ledger entry: exit_reason "first_read", the hook returns with nothing
//     written (the Read tool reports the missing file itself);
//   - a ledger entry: the repeated-tool-use check still comes first, then the
//     entry is deleted, exit_reason "file_unavailable", and an allow decision
//     "file_deleted" is logged with the entry's tokens_est.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// PrrResolveMissing is Path(raw).resolve() (non-strict) for a path whose tail does
// not exist: the normalized path's longest existing prefix is resolved, the
// missing rest is kept. Tails Windows would rewrite (a trailing dot or space,
// a reserved device name) hand off as "path".
func PrrResolveMissing(raw string) (string, bool) {
	if !filepath.IsAbs(raw) {
		return "", false
	}
	raw = filepath.Clean(raw)
	tail := ""
	cur := raw
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, ok := platform.ResolveExisting(cur)
			if !ok {
				return "", false
			}
			if tail != "" {
				real = filepath.Join(real, tail)
			}
			return real, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		name := filepath.Base(cur)
		if !prrPlainName(name) {
			return "", false
		}
		tail = filepath.Join(name, tail)
		cur = parent
	}
}

func prrPlainName(n string) bool {
	if n == "" || strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") ||
		strings.ContainsAny(n, `<>:"|?*`) || strings.ContainsFunc(n, func(r rune) bool { return r < 0x20 }) {
		return false
	}
	base := strings.ToUpper(n)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
		return false
	}
	return true
}
