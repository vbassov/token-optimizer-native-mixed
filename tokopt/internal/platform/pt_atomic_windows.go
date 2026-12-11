//go:build windows

package platform

// pt_atomic_windows.go: replaces and reads that do not block each other.
//
// Go's os.Open shares read and write but not delete, so a rename over the file
// fails while it is open; OpenFileShared/ReadFileShared add FILE_SHARE_DELETE.
// A replace meanwhile leaves the open handle on the old contents, as on POSIX.
//
// MoveFileEx (os.Rename) cannot replace a target that is open at all, even
// with FILE_SHARE_DELETE, so the replace is a POSIX-semantics rename
// (FileRenameInfoEx, Windows 10 1809+ on NTFS): it succeeds while every open
// handle on the target shares delete. Where the volume refuses it (FAT, some
// network shares) os.Rename runs instead.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ptRenameReplaceIfExists = 0x1 // FILE_RENAME_FLAG_REPLACE_IF_EXISTS
	ptRenamePosixSemantics  = 0x2 // FILE_RENAME_FLAG_POSIX_SEMANTICS
)

// ptRenameReplace renames src over dst (the entry itself, never a link
// target), as os.Rename does but with POSIX semantics.
func ptRenameReplace(src, dst string) error {
	err := ptRenamePosix(src, dst)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return os.Rename(src, dst)
	}
	return err
}

func ptRenamePosix(src, dst string) error {
	wrap := func(err error) error { return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err} }
	from, err := windows.UTF16PtrFromString(ptLongPath(src))
	if err != nil {
		return wrap(err)
	}
	h, err := windows.CreateFile(from, windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return wrap(err)
	}
	defer windows.CloseHandle(h)
	if err := ptRenameHandle(h, dst); err != nil {
		return wrap(err)
	}
	return nil
}

// ptRenameHandle renames the file open as h (with DELETE access) over dst,
// with POSIX semantics.
func ptRenameHandle(h windows.Handle, dst string) error {
	nt, err := ptNTPath(dst)
	if err != nil {
		return err
	}
	name := windows.StringToUTF16(nt) // with the trailing NUL
	// FILE_RENAME_INFO: Flags (4) + pad (4), RootDirectory (8),
	// FileNameLength (4), FileName; 8-byte aligned storage.
	const nameOff = 20
	size := nameOff + len(name)*2
	buf := make([]uint64, (size+7)/8)
	p := unsafe.Pointer(&buf[0])
	*(*uint32)(p) = ptRenameReplaceIfExists | ptRenamePosixSemantics
	*(*uint32)(unsafe.Add(p, 16)) = uint32((len(name) - 1) * 2)
	copy(unsafe.Slice((*uint16)(unsafe.Add(p, nameOff)), len(name)), name)
	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, (*byte)(p), uint32(size))
}

// ptNTPath is path as an NT object path (\??\C:\..., \??\UNC\server\...).
func ptNTPath(path string) (string, error) {
	if strings.HasPrefix(path, `\\?\`) {
		return `\??\` + path[4:], nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\??\UNC\` + abs[2:], nil
	}
	return `\??\` + abs, nil
}

// ptLongPathMin is the length from which the os package switches a path to
// its \\?\ form (MAX_PATH minus room for an 8.3 name, as CreateDirectory needs).
const ptLongPathMin = 248

// ptLongPath is what the os package does for its own CreateFile calls: a path
// that may pass MAX_PATH gets the \\?\ (or \\?\UNC\) prefix, so the raw calls
// here work wherever os.Open and os.Rename do, long-path aware process or not.
func ptLongPath(path string) string {
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) ||
		(len(path) < ptLongPathMin && filepath.IsAbs(path)) {
		return path
	}
	abs, err := filepath.Abs(path) // cleaned: \\?\ takes no "." or ".."
	if err != nil || len(abs) < ptLongPathMin {
		return path
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

// OpenFileShared is os.Open with FILE_SHARE_DELETE added.
func OpenFileShared(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(ptLongPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// ReadFileShared is os.ReadFile through OpenFileShared.
func ReadFileShared(path string) ([]byte, error) {
	f, err := OpenFileShared(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
