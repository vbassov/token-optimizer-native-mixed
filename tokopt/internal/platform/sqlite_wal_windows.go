//go:build windows

package platform

import (
	"strings"

	"golang.org/x/sys/windows"
)

// sqlVolumeRemote: the volume (filepath.VolumeName of an absolute path) is a
// network share: a UNC path, or a drive letter mapped to one.
func sqlVolumeRemote(vol string) bool {
	switch {
	case vol == "":
		return false
	case strings.HasPrefix(vol, `\\?\UNC\`):
		return true
	case strings.HasPrefix(vol, `\\?\`) || strings.HasPrefix(vol, `\\.\`):
		// a device path to a local volume (\\?\C:): ask the drive below
	case strings.HasPrefix(vol, `\\`):
		return true
	}
	root, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_REMOTE
}
