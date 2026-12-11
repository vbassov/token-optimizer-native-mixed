//go:build windows

package hookmisc

import (
	"golang.org/x/sys/windows"
)

// SsDmn2Unlink / SsDmn2Rmdir are os.unlink / os.rmdir (never the other kind).
func SsDmn2Unlink(p string) error {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	return windows.DeleteFile(name)
}

func SsDmn2Rmdir(p string) error {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	return windows.RemoveDirectory(name)
}
