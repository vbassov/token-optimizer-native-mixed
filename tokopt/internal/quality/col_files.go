package quality

import (
	"os"
	"path/filepath"
	"strings"
)

// ColListDir is os.scandir order (no sorting); err is the OSError.
func ColListDir(dir string) ([]os.DirEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func ColIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ColSamePath is PureWindowsPath equality (case-insensitive).
func ColSamePath(a, b string) bool {
	return strings.ToLower(filepath.Clean(a)) == strings.ToLower(filepath.Clean(b))
}
