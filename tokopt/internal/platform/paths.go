package platform

// paths.go: where tokopt finds the user's folders, one rule each.
//
//   - UserHome: the profile folder (Path.home() on Windows): USERPROFILE,
//     else HOMEDRIVE+HOMEPATH; absolute or nothing.
//   - ExpandUser: a leading "~" or "~user" (ntpath.expanduser, the rule
//     pathlib and os.path follow on Windows).
//   - ClaudeConfigDir, ClaudeHome: CLAUDE_CONFIG_DIR and the Claude folder.
//   - ResolveExisting (pt_resolve_windows.go), ResolveLoose, ResolveStrict:
//     Path.resolve() of an existing path, of one whose tail may be missing,
//     and of one that must exist.
//
// CLAUDE_CONFIG_DIR used to have three readers with three rules for "~": the
// hook front door expanded it, the PostToolUse/collect/dashboard reader
// expanded it with USERPROFILE only, and the redaction reader refused it, so
// redaction withheld every write that needed it while the other hooks used the
// expanded folder. The one rule now: blank is unset; otherwise "~" is expanded
// like every other path (Python's runtime_env did the same, and a value set
// from a config file or a quoted shell string arrives unexpanded); the result
// must be an absolute, existing directory that is not itself a symlink, and is
// used resolved. A value that fails is not used: callers fall back to
// <home>\.claude, except redaction, which fails closed on it.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func isPathSep(c byte) bool { return c == '\\' || c == '/' }

// userHomeEnv is the profile folder ntpath.expanduser starts from, unchecked:
// USERPROFILE when set (even empty), else ntpath.join(HOMEDRIVE, HOMEPATH).
// ok=false when neither is set.
func userHomeEnv(getenv func(string) (string, bool)) (string, bool) {
	if h, ok := getenv("USERPROFILE"); ok {
		return h, true
	}
	hp, ok := getenv("HOMEPATH")
	if !ok {
		return "", false
	}
	drive, _ := getenv("HOMEDRIVE")
	switch {
	case drive == "" || filepath.VolumeName(hp) != "":
		return hp, true // ntpath.join keeps the second path's own drive
	case hp == "" || isPathSep(hp[0]) || isPathSep(drive[len(drive)-1]) || (len(drive) == 2 && drive[1] == ':'):
		return drive + hp, true
	}
	return drive + `\` + hp, true
}

// UserHome is the user's profile folder, cleaned; ok=false when it is unset
// or not absolute.
func UserHome() (string, bool) {
	h, ok := userHomeEnv(os.LookupEnv)
	if !ok || h == "" || !filepath.IsAbs(h) {
		return "", false
	}
	return filepath.Clean(h), true
}

// ExpandUser is Path(p).expanduser() on Windows: a leading "~" (up to the
// first separator) becomes the profile folder, "~user" the folder of that
// name beside it when the profile folder is named after USERNAME. The rest of
// p is kept as written. ok=false where the expansion cannot be made (no
// profile folder, an unguessable "~user"): ntpath then returns p unchanged and
// pathlib raises. A p without a leading "~" is returned as is.
func ExpandUser(p string) (string, bool) { return ExpandUserEnv(p, os.LookupEnv) }

// ExpandUserEnv is ExpandUser with the environment read through getenv.
func ExpandUserEnv(p string, getenv func(string) (string, bool)) (string, bool) {
	if !strings.HasPrefix(p, "~") {
		return p, true
	}
	i := 1
	for i < len(p) && !isPathSep(p[i]) {
		i++
	}
	home, ok := userHomeEnv(getenv)
	if !ok {
		return "", false
	}
	if i != 1 { // ~user
		target := p[1:i]
		if cur, set := getenv("USERNAME"); !set || target != cur {
			dir, base := ntSplit(home)
			if !set || cur != base || strings.ContainsRune(target, ':') {
				return "", false
			}
			if dir != "" && !isPathSep(dir[len(dir)-1]) && !(len(dir) == 2 && dir[1] == ':') {
				dir += `\`
			}
			home = dir + target
		}
	}
	if strings.HasPrefix(home, "~") {
		return "", false // pathlib: "Could not determine home directory"
	}
	return home + p[i:], true
}

// ntSplit is (ntpath.dirname(p), ntpath.basename(p)): the head keeps the drive
// and root, and loses trailing separators unless it is all separators.
func ntSplit(p string) (dir, base string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	k := len(rest)
	for k > 0 && !isPathSep(rest[k-1]) {
		k--
	}
	head := rest[:k]
	if trimmed := strings.TrimRight(head, `\/`); trimmed != "" {
		head = trimmed
	}
	return vol + head, rest[k:]
}

var (
	// ErrConfigDirUnexpandable: CLAUDE_CONFIG_DIR starts with "~" and no
	// profile folder can be found for it.
	ErrConfigDirUnexpandable = errors.New("CLAUDE_CONFIG_DIR could not be expanded")
	// ErrConfigDirRejected: CLAUDE_CONFIG_DIR is not an absolute, existing,
	// non-symlink directory.
	ErrConfigDirRejected = errors.New("CLAUDE_CONFIG_DIR is not an existing absolute directory")
)

// ClaudeConfigDir is the CLAUDE_CONFIG_DIR rule (see the top of this file):
// ("", nil) when unset or blank, the resolved directory when usable, and an
// error when it is set but not usable.
func ClaudeConfigDir() (string, error) {
	raw := pyx.StripSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if raw == "" {
		return "", nil
	}
	p, ok := ExpandUser(raw)
	if !ok {
		return "", ErrConfigDirUnexpandable
	}
	if !filepath.IsAbs(p) || !IsDirFollow(p) || IsSymlink(p) {
		return "", ErrConfigDirRejected
	}
	return ResolveLoose(p), nil
}

// ClaudeHome is runtime_env.claude_home(): the CLAUDE_CONFIG_DIR folder when
// it is usable, else <home>\.claude. ok=false only without a profile folder.
func ClaudeHome() (string, bool) {
	if dir, _ := ClaudeConfigDir(); dir != "" {
		return dir, true
	}
	h, ok := UserHome()
	if !ok {
		return "", false
	}
	return filepath.Join(h, ".claude"), true
}

// ResolveLoose is Path(p).resolve() (strict=False) on Windows: the deepest
// existing ancestor is resolved by ResolveExisting (links, junctions, 8.3
// short names, subst and mapped drives), the missing tail is kept as written.
// A path with no resolvable ancestor comes back absolute and cleaned.
func ResolveLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	dir, tail := abs, ""
	for {
		if real, ok := ResolveExisting(dir); ok {
			if tail == "" {
				return real
			}
			return filepath.Join(real, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		if tail == "" {
			tail = filepath.Base(dir)
		} else {
			tail = filepath.Join(filepath.Base(dir), tail)
		}
		dir = parent
	}
}

// ResolveStrict is Path(p).resolve(strict=True): ResolveExisting, with an
// error when p does not resolve.
func ResolveStrict(p string) (string, error) {
	if r, ok := ResolveExisting(p); ok {
		return r, nil
	}
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return "", &fs.PathError{Op: "resolve", Path: p, Err: fs.ErrInvalid}
}

// FaAsURI is Path(path).as_uri() for an absolute Windows path.
func FaAsURI(path string) string {
	posix := strings.ReplaceAll(path, `\`, "/")
	var prefix, rest string
	switch {
	case len(path) >= 2 && path[1] == ':':
		prefix, rest = "file:///"+path[:2], posix[2:]
	case strings.HasPrefix(posix, "//"):
		prefix, rest = "file:", posix
	default:
		prefix, rest = "file://", path
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0xF])
	}
	return b.String()
}

func PtNormcase(p string) string {
	return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
}
