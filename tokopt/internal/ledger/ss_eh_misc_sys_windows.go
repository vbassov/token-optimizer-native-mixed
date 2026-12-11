//go:build windows

package ledger

import (
	"golang.org/x/sys/windows"
)

// ssWinFileKey is os.stat(p)'s (st_dev, st_ino, st_mtime_ns) on Windows,
// read eagerly through a handle (Go's FileInfo loads the file id lazily by
// path, which breaks once the file is renamed).
type ssWinFileKey struct {
	vol, hi, lo uint32
	mtime       int64
}

func ssWinStatKey(p string) (ssWinFileKey, bool) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return ssWinFileKey{}, false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return ssWinFileKey{}, false
	}
	defer windows.CloseHandle(h)
	var d windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &d) != nil {
		return ssWinFileKey{}, false
	}
	return ssWinFileKey{vol: d.VolumeSerialNumber, hi: d.FileIndexHigh, lo: d.FileIndexLow,
		mtime: d.LastWriteTime.Nanoseconds()}, true
}
