//go:build windows

package cmdmisc

// pg_tree_windows.go: the delete and containment primitives of the purge,
// archive-cleanup and cleanup ports (pg_*_windows.go).
//
// Python deletes with shutil.rmtree and Path.unlink. On Windows a directory
// junction is not a symlink to Path.is_symlink(), and Go 1.23+ reports it from
// os.Lstat as ModeIrregular, not ModeSymlink. Every check here therefore reads
// the raw FILE_ATTRIBUTE_REPARSE_POINT bit: an entry carrying it (a symlink, a
// junction, any other reparse point) is removed as the entry itself or not at
// all, and is never listed, descended into or deleted through.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PgRmtreeLink is the text of the OSError rmtree raises for a linked root.
var PgRmtreeLink = errors.New("Cannot call rmtree on a symbolic link")

// PgIsReparse: p exists and is a symlink, a junction or another reparse point.
func PgIsReparse(p string) bool {
	a, err := platform.PgAttrs(p)
	return err == nil && a&platform.PgAttrReparse != 0
}

// pgIsLink is Path.is_symlink(): a true symlink only (a junction is not one).
func pgIsLink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// PgInside reports whether p, lexically root\rel, really is resolve(root)\rel:
// no link or junction anywhere from root down to p, and p itself not a
// reparse point. Anything it cannot establish (a missing path, UNC, ".."
// parts, an unresolvable root) is "not inside": the caller must not delete.
func PgInside(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, `..\`) || filepath.IsAbs(rel) {
		return false
	}
	if PgIsReparse(p) {
		return false
	}
	rr, ok := platform.ResolveExisting(filepath.Clean(root))
	if !ok {
		return false
	}
	rp, ok := platform.ResolveExisting(filepath.Clean(p))
	if !ok {
		return false
	}
	return strings.EqualFold(rp, filepath.Join(rr, rel))
}

// PgRemoveTree is shutil.rmtree(p) on Python 3.12+ Windows: a linked root is
// refused, a junction or symlink inside is removed as the link itself (its
// target is never touched), and the first error stops the walk.
func PgRemoveTree(p string) error {
	a, err := platform.PgAttrs(p)
	if err != nil {
		return err
	}
	if a&platform.PgAttrReparse != 0 {
		return PgRmtreeLink
	}
	if a&platform.PgAttrDirectory == 0 {
		return &fs.PathError{Op: "rmtree", Path: p, Err: syscall.Errno(267)} // ERROR_DIRECTORY
	}
	return pgRemoveEntry(p)
}

// pgRemoveEntry deletes one entry: a real directory with its contents, any
// other entry (file, symlink, junction, other reparse point) by itself.
// os.Remove never recurses: on a junction or directory symlink it ends in
// RemoveDirectory, which removes the link, and on a non-empty non-link
// reparse directory it fails, which stops the walk.
func pgRemoveEntry(p string) error {
	a, err := platform.PgAttrs(p)
	if err != nil {
		return err
	}
	if a&platform.PgAttrReparse != 0 || a&platform.PgAttrDirectory == 0 {
		return os.Remove(p)
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return err
	}
	// The listing went through p: if p was swapped for a link meanwhile, the
	// names are the link target's. Stop rather than delete through it.
	if !platform.PgIsRealDir(p) {
		return &fs.PathError{Op: "rmtree", Path: p, Err: errors.New("changed into a link while being deleted")}
	}
	for _, e := range entries {
		if err := pgRemoveEntry(filepath.Join(p, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(p)
}

// PgUnlink is Path.unlink() on Windows (os.unlink: a directory link is
// removed as the link, a real directory is refused). removed=false with
// err=nil: p did not exist.
func PgUnlink(p string) (removed bool, err error) {
	a, err := platform.PgAttrs(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if a&platform.PgAttrDirectory != 0 && a&platform.PgAttrReparse == 0 {
		return false, &fs.PathError{Op: "unlink", Path: p, Err: syscall.Errno(5)} // ERROR_ACCESS_DENIED
	}
	if err := os.Remove(p); err != nil {
		return false, err
	}
	return true, nil
}

// PgDirSize is _dir_size_bytes(p): the size of every file under p (a file
// link counts its target), 0 when any listing fails. Links and junctions to
// directories are not descended into, except p itself: rglob lists through a
// linked root, WalkDir does not. This only reads; deletion refuses that root.
func PgDirSize(p string) int64 {
	if PgIsReparse(p) {
		if target, ok := platform.ResolveExisting(p); ok {
			p = target
		}
	}
	var total int64
	err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == p || d.IsDir() {
			return nil
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
			return nil
		}
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			total += st.Size()
		}
		return nil
	})
	if err != nil {
		return 0
	}
	return total
}

// pgFmtSize is _fmt_size(n).
func pgFmtSize(n int64) string {
	switch {
	case n >= 1_048_576:
		return fmt.Sprintf("%.1f MB", float64(n)/1_048_576)
	case n >= 1_024:
		return fmt.Sprintf("%.1f KB", float64(n)/1_024)
	}
	return pyx.Itoa64(n) + " B"
}

// pgPyErr is str(e) of the OSError Python raises for err (approximate where
// Go has less: "[WinError N] message: 'path'").
func pgPyErr(err error) string {
	var pe *fs.PathError
	var errno syscall.Errno
	if errors.As(err, &pe) && errors.As(pe.Err, &errno) {
		return pgWinErr(errno) + ": " + pgReprPath(pe.Path)
	}
	if errors.As(err, &errno) {
		return pgWinErr(errno)
	}
	if errors.As(err, &pe) {
		return pe.Err.Error() + ": " + pgReprPath(pe.Path)
	}
	return err.Error()
}

// pgWinErr is str(OSError) for a Windows error code: "[WinError N] message".
func pgWinErr(errno syscall.Errno) string {
	return "[WinError " + pyx.Itoa64(int64(errno)) + "] " + strings.TrimSuffix(strings.TrimSpace(errno.Error()), ".")
}

// pgReprPath is repr(path) (a non-ASCII path is quoted plainly).
func pgReprPath(p string) string {
	if s, err := platform.SkipValue(func() string { return pyx.ReprStr(p) }); err == nil {
		return s
	}
	return "'" + strings.ReplaceAll(p, `\`, `\\`) + "'"
}
