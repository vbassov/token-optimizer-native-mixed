//go:build windows

package cmdmisc

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"golang.org/x/sys/windows"
)

// AvMove is shutil.move(src, dst) for a dst that does not exist: a rename, or
// across volumes a copy and then the removal of src.
func AvMove(src, dst string) error {
	err := os.Rename(src, dst)
	if errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		return avCopyThenDelete(src, dst)
	}
	return err
}

// avCopyThenDelete keeps src whole unless every file reached dst.
func avCopyThenDelete(src, dst string) error {
	if err := avCopyTree(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src) // removes links and junctions, never what they point to
}

// avCopyTree is copytree(symlinks=True, copy_function=copy2).
func avCopyTree(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if st, err = os.Stat(src); err != nil { // a junction is copied as its folder
		return err
	}
	if !st.IsDir() {
		return analytics.MtCopy2(src, dst)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o777); err != nil {
		return err
	}
	for _, e := range entries {
		if err := avCopyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}
