package platform

// ss_misc2_oserr.go: type(exc).__name__ of the OSError Python raises for a
// Windows file-system error (PC/errmap.h winerror -> errno, then the errno ->
// OSError subclass table), for the markers that record an exception name.

import (
	"errors"
	"syscall"
)

// SsMisc2PyErrName is the Python exception class name for err.
func SsMisc2PyErrName(err error) string {
	var en syscall.Errno
	if !errors.As(err, &en) {
		return "OSError"
	}
	switch w := uint32(en); {
	case w == 2 || w == 3 || w == 15 || w == 18 || w == 53 || w == 67 || w == 161 || w == 206:
		return "FileNotFoundError" // ENOENT
	case w == 5 || w == 16 || w == 65 || w == 82 || w == 83 || w == 108 || w == 132 || w == 158 || w == 167 ||
		(w >= 19 && w <= 36):
		return "PermissionError" // EACCES (32 sharing violation, 33 lock violation)
	case w == 80 || w == 183:
		return "FileExistsError" // EEXIST
	case w == 267:
		return "NotADirectoryError" // ENOTDIR
	}
	return "OSError"
}
