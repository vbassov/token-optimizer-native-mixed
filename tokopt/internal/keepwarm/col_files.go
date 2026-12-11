package keepwarm

import (
	"os"
)

// ColStatMtime is os.stat().st_mtime: CPython's fill_time, sec + nsec * 1e-9.
func ColStatMtime(st os.FileInfo) float64 {
	t := st.ModTime()
	return float64(t.Unix()) + float64(t.Nanosecond())*1e-9
}
