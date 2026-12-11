package platform

// hook_path.go: Path.resolve(strict=False) on Windows (ntpath.realpath's
// _getfinalpathname_nonstrict) for the hooks.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// HookResolveSoftErr reports an error that realpath(strict=False) walks past
// (its allowed_winerror list): the component is treated as missing and the
// walk goes on with the parent. Any other error is raised as OSError.
func HookResolveSoftErr(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case 1, 2, 3, 5, 21, 32, 50, 53, 65, 67, 87, 123, 161, 1005, 1920, 1921:
		// INVALID_FUNCTION, FILE_NOT_FOUND, PATH_NOT_FOUND, ACCESS_DENIED,
		// NOT_READY, SHARING_VIOLATION, NOT_SUPPORTED, BAD_NETPATH,
		// NETWORK_ACCESS_DENIED, BAD_NET_NAME, INVALID_PARAMETER,
		// INVALID_NAME, BAD_PATHNAME, UNRECOGNIZED_VOLUME, CANT_ACCESS_FILE,
		// CANT_RESOLVE_FILENAME
		return true
	}
	return false
}

// ErrHookDanglingLink refuses a path with a link that does not resolve.
var ErrHookDanglingLink = errors.New("a link in the path does not resolve")

// hookDanglingLink reports a symlink or junction (a reparse point Go lists as
// irregular) whose target does not open.
func hookDanglingLink(p string) bool {
	li, err := os.Lstat(p)
	if err != nil || li.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
		return false
	}
	_, err = os.Stat(p)
	return err != nil
}

// HookResolveNonStrict is Path(abs).resolve() for an absolute path: symlinks
// are resolved for the longest prefix that resolves, the rest is appended as
// it is; a root that does not resolve either comes back unresolved. err is
// the OSError Python raises for an error outside the allowed list. A
// component that is a dangling link (symlink or junction) is followed
// textually by Python and could land anywhere, while Go would keep it as a
// plain name (EvalSymlinks does not follow a junction), so it is refused
// (ErrHookDanglingLink), as ptQResolveMissing does.
func HookResolveNonStrict(abs string) (string, error) {
	var tail []string
	cur := abs
	for {
		if hookDanglingLink(cur) {
			return "", ErrHookDanglingLink
		}
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r, nil
		}
		if !HookResolveSoftErr(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
