//go:build windows

package platform

import (
	"errors"
	"os"
	"syscall"
)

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
