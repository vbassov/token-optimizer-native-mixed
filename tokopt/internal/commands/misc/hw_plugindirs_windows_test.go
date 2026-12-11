package cmdmisc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHwAmongDirs(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, p := range []string{a, b} {
		if err := os.Mkdir(p, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	active := mcDirsAt([]string{dir + `\b\..\A`, filepath.Join(dir, "missing")})
	if !mcAmongDirs(a, active) || mcAmongDirs(b, active) {
		t.Errorf("a %v, b %v", mcAmongDirs(a, active), mcAmongDirs(b, active))
	}
}
