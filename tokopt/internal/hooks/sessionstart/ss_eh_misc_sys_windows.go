//go:build windows

package sessionstart

import (
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// ssWinWhich is shutil.which(name) is not None for a bare name on Windows.
func ssWinWhich(c *settings.SsCtx, name string) bool {
	exts := keepwarm.SsWinPathExt(c)
	files := []string{}
	lname := strings.ToLower(name)
	hasExt := false
	for _, e := range exts {
		if strings.HasSuffix(lname, strings.ToLower(e)) {
			hasExt = true
		}
	}
	if hasExt {
		files = append(files, name)
	} else {
		for _, e := range exts {
			files = append(files, name+e)
		}
	}
	dirs := keepwarm.SsWinPathDirs(c)
	if keepwarm.SsWinNeedCwd(c) {
		dirs = append([]string{"."}, dirs...)
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, f := range files {
			if keepwarm.SsWinIsFile(filepath.Join(d, f)) {
				return true
			}
		}
	}
	return false
}
