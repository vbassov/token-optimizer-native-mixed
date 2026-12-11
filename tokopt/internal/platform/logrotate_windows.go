//go:build windows

package platform

// logrotate_windows.go: appending to a log that may be rotated concurrently.

import (
	"os"

	"golang.org/x/sys/windows"
)

// ptOpenAppend opens path for appending (created when missing), sharing
// delete: a rotation that renames the log meanwhile neither fails on this
// handle nor makes this open fail, and the line lands in the renamed file.
func ptOpenAppend(path string, perm os.FileMode) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(ptLongPath(path))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if perm&0o200 == 0 {
		attrs = windows.FILE_ATTRIBUTE_READONLY
	}
	h, err := windows.CreateFile(name, windows.FILE_APPEND_DATA|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_ALWAYS, attrs, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// PtRotateLog renames path to path+".1" when it is a plain file of at least
// maxBytes; true when it did. The file measured is the file renamed: both go
// through one handle, so a log another process rotated and restarted in
// between is never moved over the older .1.
func PtRotateLog(path string, maxBytes int64) bool {
	if maxBytes <= 0 {
		return false
	}
	name, err := windows.UTF16PtrFromString(ptLongPath(path))
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false // missing, or held open by a writer that does not share delete
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &fi) != nil ||
		fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return false
	}
	if int64(fi.FileSizeHigh)<<32|int64(fi.FileSizeLow) < maxBytes {
		return false
	}
	return ptRenameHandle(h, path+".1") == nil
}
