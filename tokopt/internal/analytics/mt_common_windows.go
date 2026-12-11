//go:build windows

package analytics

import (
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// MtCopy2 is shutil.copy2(src, dst): the bytes, then the times and the
// read-only bit.
func MtCopy2(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		return &fs.PathError{Op: "copy", Path: src, Err: syscall.ERROR_ACCESS_DENIED}
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	atime := st.ModTime()
	if d, ok := st.Sys().(*syscall.Win32FileAttributeData); ok {
		atime = time.Unix(0, d.LastAccessTime.Nanoseconds())
	}
	if err := os.Chtimes(dst, atime, st.ModTime()); err != nil {
		return err
	}
	return os.Chmod(dst, st.Mode().Perm())
}
