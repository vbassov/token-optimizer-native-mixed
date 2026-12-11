package codemap

// cm_flags.go: codemap_index.py's flags, locations and path helpers, for the
// native code map (tokopt codemap ...).

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// cmError is CodemapError.
type cmError struct {
	msg   string
	cause error // __cause__: where the SQLite error code comes from
}

func (e *cmError) Error() string { return e.msg }
func (e *cmError) Unwrap() error { return e.cause }

func cmErrorf(msg string) error { return &cmError{msg: msg} }

// cmFlag is is_v5_flag_enabled(flag, env, default=def) behind a try/except
// Exception that answers False (codemap_enabled and friends).
func cmFlag(flag, env string, def bool) bool {
	v, ok := PtV5Flag(flag, env, def)
	if !ok {
		codesum.SmNoteUnmatched(flag, "flag_unsure")
		return false
	}
	return v
}

func cmEnabled() bool { return cmFlag("v5_codemap", "TOKEN_OPTIMIZER_CODEMAP", true) }

func cmRereadOutlineEnabled() bool {
	return cmEnabled() && cmFlag("v5_codemap_reread", "TOKEN_OPTIMIZER_CODEMAP_REREAD", true)
}

// cmExpandUser is Path.expanduser for a leading "~" (left as written when it
// cannot be expanded).
func cmExpandUser(p string) string {
	if h, ok := platform.ExpandUser(p); ok {
		return h
	}
	return p
}

func cmIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func cmExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// cmFindProjectRoot is find_project_root(start).
func cmFindProjectRoot(start string) (string, error) {
	p := platform.ResolveLoose(cmExpandUser(start))
	if cmIsFile(p) {
		p = filepath.Dir(p)
	}
	homeRaw, ok := platform.UserHome()
	if !ok {
		return "", errors.New("home unavailable")
	}
	home := platform.ResolveLoose(homeRaw)
	cur := p
	for i := 0; i < 40; i++ {
		if platform.SamePath(cur, home) || filepath.Dir(cur) == cur {
			break
		}
		for _, m := range chRootMarkers {
			if cmExists(filepath.Join(cur, m)) {
				return cur, nil
			}
		}
		cur = filepath.Dir(cur)
	}
	return p, nil
}

// cmIndexDir is index_dir(): <snapshot>/codemap.
func cmIndexDir() (string, error) {
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return "", errors.New("snapshot dir unavailable")
	}
	return filepath.Join(snap, "codemap"), nil
}

// cmRootHash is sha256(str(root))[:16].
func cmRootHash(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])[:16]
}

// cmIndexPath is index_path(root).
func cmIndexPath(root string) (string, error) {
	dir, err := cmIndexDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, cmRootHash(root)+"-bounded-v1.db"), nil
}

// cmRel is _rel(root, p): p resolved, relative to root, as_posix; ok=false when
// it is not below root.
func cmRel(root, p string) (string, bool) {
	r := platform.ResolveLoose(p)
	if !platform.IsRelativeTo(r, root) {
		return "", false
	}
	rel, err := filepath.Rel(root, r)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// cmFirstExisting is _first_existing(cands, root).
func cmFirstExisting(cands []string, root string) (string, bool) {
	for _, c := range cands {
		if cmIsFile(c) {
			if rel, ok := cmRel(root, c); ok {
				return rel, true
			}
		}
	}
	return "", false
}

// cmWithSuffix is PurePath.with_suffix(suffix) for a path with a non-empty name.
func cmWithSuffix(p, suffix string) string {
	name := filepath.Base(p)
	dir := filepath.Dir(p)
	old, _ := codesum.PrrSuffix(name)
	base := name
	if old != "" {
		base = name[:len(name)-len(old)]
	}
	return filepath.Join(dir, base+suffix)
}

// cmModuleCandidates is _module_to_file_candidates(dotted, base).
func cmModuleCandidates(dotted, base string) []string {
	var parts []string
	for _, p := range strings.Split(dotted, ".") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	b := filepath.Join(append([]string{base}, parts...)...)
	return []string{cmWithSuffix(b, ".py"), filepath.Join(b, "__init__.py")}
}

// cmIsUpperFirst is scope[-1][:1].isupper().
func cmIsUpperFirst(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r) || unicode.Is(unicode.Other_Uppercase, r)
	}
	return false
}

// cmParents is the ancestors of path (Path.parents), nearest first.
func cmParents(path string) []string {
	var out []string
	cur := path
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return out
		}
		out = append(out, parent)
		cur = parent
	}
}
