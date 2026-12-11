//go:build windows

package platform

// stat_windows.go: file identity and attributes from Win32 (generation, link
// count, directory and reparse-point bits) and the open guard of a file.

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// ptFileInfoByPath is GetFileInformationByHandle on p (no link following,
// like os.lstat on a regular file).
func ptFileInfoByPath(p string) (windows.ByHandleFileInformation, bool) {
	var info windows.ByHandleFileInformation
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return info, false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return info, false
	}
	defer windows.CloseHandle(h)
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, false
	}
	return info, true
}

// PtStatGeneration is "{st_dev}:{st_ino}:{st_size}:{st_mtime_ns}" of path p
// (st = its lstat) as CPython reports them on Windows (volume serial, file index).
func PtStatGeneration(p string, st fs.FileInfo) string {
	tail := strconv.FormatInt(st.Size(), 10) + ":" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if info, ok := ptFileInfoByPath(p); ok {
		ino := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
		return strconv.FormatUint(uint64(info.VolumeSerialNumber), 10) + ":" + strconv.FormatUint(ino, 10) + ":" + tail
	}
	return "0:0:" + tail
}

// PtNlink is lstat(p).st_nlink (1 when it cannot be read).
func PtNlink(p string, _ fs.FileInfo) uint64 {
	if info, ok := ptFileInfoByPath(p); ok {
		return uint64(info.NumberOfLinks)
	}
	return 1
}

const (
	PgAttrDirectory = 0x10  // FILE_ATTRIBUTE_DIRECTORY
	PgAttrReparse   = 0x400 // FILE_ATTRIBUTE_REPARSE_POINT
)

// PgAttrs is the entry's own Windows attributes (never the link target's).
func PgAttrs(p string) (uint32, error) {
	st, err := os.Lstat(p)
	if err != nil {
		return 0, err
	}
	d, ok := st.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return 0, errors.New("no Windows file attributes")
	}
	return d.FileAttributes, nil
}

// PgIsRealDir: p is a directory that is not a reparse point.
func PgIsRealDir(p string) bool {
	a, err := PgAttrs(p)
	return err == nil && a&PgAttrReparse == 0 && a&PgAttrDirectory != 0
}

// PtOpenGuard: no fcntl (Windows), session_store_guard connects without a guard.
func PtOpenGuard(string, time.Duration) (*os.File, error) { return nil, nil }
