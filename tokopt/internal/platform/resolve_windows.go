//go:build windows

package platform

// resolve_windows.go: resolving paths as the shell and Python see them (Git
// Bash drive paths, existing-file resolution through links).

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

var ptGitBashDriveRe = pyx.LazyRe(`^/([A-Za-z])(/|$)`)

// PtResolveBashPath is pipe_file_compress._resolve_bash_path on Windows
// (~ expanded, Git Bash /c/... drives, shell-root paths kept POSIX); ok=false
// for the shapes whose ntpath semantics are not reproduced (~user, UNC,
// drive-relative, a bare backslash root).
func PtResolveBashPath(target, cwd string) (string, bool, bool) {
	if strings.HasPrefix(target, "~") {
		// ntpath.expanduser of "~" before a separator; "~user" is not followed.
		rest := target[1:]
		if rest != "" && rest[0] != '/' && rest[0] != '\\' {
			return "", false, false
		}
		home, ok := ExpandUser(target)
		if !ok || home == rest {
			return "", false, false
		}
		target = home
	}
	if strings.HasPrefix(target, `\`) || strings.HasPrefix(target, "//") {
		return "", false, false
	}
	if m := ptGitBashDriveRe().FindStringSubmatch(target); m != nil {
		target = m[1] + ":/" + target[min(3, len(target)):]
	} else if strings.HasPrefix(target, "/") {
		return path.Clean(target), true, true
	} else if strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "//") && filepath.VolumeName(target) == "" {
		return path.Clean(cwd + "/" + target), true, true
	}
	if vol := filepath.VolumeName(target); vol != "" && (len(vol) != 2 || len(target) == 2 || (target[2] != '/' && target[2] != '\\')) {
		return "", false, false // UNC or drive-relative
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target), true, true
	}
	if cwd == "" {
		return "", false, true
	}
	if strings.HasPrefix(cwd, `\\`) || strings.HasPrefix(cwd, "//") || (filepath.VolumeName(cwd) != "" && !filepath.IsAbs(cwd)) {
		return "", false, false
	}
	return filepath.Clean(filepath.Join(cwd, target)), true, true
}

// PtCatBaseDir is parse_unranged_cat's starting directory: on Windows a
// Git Bash cwd is resolved first (`_resolve_bash_path(cwd, "") or cwd`).
func PtCatBaseDir(cwd string) (string, bool) {
	if cwd == "" {
		return "", true
	}
	p, found, ok := PtResolveBashPath(cwd, "")
	if !ok {
		return "", false
	}
	if found && p != "" {
		return p, true
	}
	return cwd, true
}

// PtCatPathUnusable: try_bash_reread_unchanged gives up on a POSIX-rooted
// path on Windows (a Git Bash shell root such as /tmp).
func PtCatPathUnusable(p string) bool { return strings.HasPrefix(p, "/") }

// ptResolveExisting is str(Path(p).resolve()) for an existing file or folder
// on Windows: ntpath.realpath normalises the path (a relative one against the
// cwd, "." and ".." collapsed), takes GetFinalPathNameByHandleW (normalized,
// DOS volume name) and drops the \\?\ prefix, so \\?\UNC\server becomes
// \\server (network and WSL shares). Device paths and missing files: ok=false.
func ResolveExisting(p string) (string, bool) {
	if p == "" || strings.HasPrefix(p, `\\.\`) || strings.HasPrefix(p, `\\?\`) {
		return "", false
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", false
	}
	h, err := windows.CreateFile(name, 0, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS == 0, CPython's flags.
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", false
		}
		if int(n) < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]uint16, n+1)
	}
	out := windows.UTF16ToString(buf)
	switch {
	case strings.HasPrefix(out, `\\?\UNC\`):
		return `\\` + out[len(`\\?\UNC\`):], true
	case strings.HasPrefix(out, `\\?\`):
		out = out[4:]
	}
	if len(out) < 3 || out[1] != ':' || out[2] != '\\' {
		return "", false
	}
	return out, true
}
