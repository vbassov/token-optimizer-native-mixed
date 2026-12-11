//go:build windows

package keepwarm

import (
	"golang.org/x/sys/windows"
)

// MtMRFinalPath is nt._getfinalpathname(p): CreateFileW (no access, no
// sharing, backup semantics) then GetFinalPathNameByHandleW (normalized,
// DOS volume name). err is what either call failed with.
func MtMRFinalPath(p string) (string, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, 0, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}
