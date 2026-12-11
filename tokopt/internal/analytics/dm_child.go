package analytics

import (
	"os"
)

func DmIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func DmIsLink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}
