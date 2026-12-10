//go:build !windows

package main

import "os"

// ptOpenAppend is os.OpenFile(O_WRONLY|O_CREATE|O_APPEND).
func ptOpenAppend(path string, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, perm)
}

// ptRotateLog renames path to path+".1" when it is a plain file of at least
// maxBytes; true when it did.
func ptRotateLog(path string, maxBytes int64) bool {
	if maxBytes <= 0 {
		return false
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() < maxBytes {
		return false
	}
	return os.Rename(path, path+".1") == nil
}
