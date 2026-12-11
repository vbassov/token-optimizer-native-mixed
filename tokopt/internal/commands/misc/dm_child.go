package cmdmisc

import (
	"os"
)

func dmIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
