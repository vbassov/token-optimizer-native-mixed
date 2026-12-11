//go:build windows

package keepwarm

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsMisc2Result is a finished subprocess.run: the raw pipe bytes and the
// return code.
type SsMisc2Result struct {
	Stdout, Stderr []byte
	Rc             int
}

// ErrSsMisc2Timeout is subprocess.TimeoutExpired (the child was killed).
var ErrSsMisc2Timeout = errors.New("subprocess timed out")

// SsMisc2WhichPath is shutil.which(name) on Windows for a bare name: the
// first PATHEXT candidate in ".", then PATH (the same search as ssWinWhich),
// joined like os.path.join.
func SsMisc2WhichPath(c *settings.SsCtx, name string) (string, bool) {
	exts := SsWinPathExt(c)
	lname := strings.ToLower(name)
	var files []string
	for _, e := range exts {
		if strings.HasSuffix(lname, strings.ToLower(e)) {
			files = []string{name}
			break
		}
	}
	if files == nil {
		for _, e := range exts {
			files = append(files, name+e)
		}
	}
	dirs := SsWinPathDirs(c)
	if SsWinNeedCwd(c) {
		dirs = append([]string{"."}, dirs...)
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, f := range files {
			p := ssMisc2NtJoin(d, f)
			if SsWinIsFile(p) {
				return p, true
			}
		}
	}
	return "", false
}

// ssMisc2NtJoin is ntpath.join(dir, name) for a relative name.
func ssMisc2NtJoin(dir, name string) string {
	if strings.HasSuffix(dir, `\`) || strings.HasSuffix(dir, "/") || (len(dir) == 2 && dir[1] == ':') {
		return dir + name
	}
	return dir + `\` + name
}

// SsMisc2CreateProcessPath is how CreateProcess finds argv[0] when Popen
// passes no application name: a path as given (when it is a file), a bare
// name through ssMiscSearchExe. ok=false is FileNotFoundError.
func SsMisc2CreateProcessPath(c *settings.SsCtx, prog string) (string, bool) {
	if strings.ContainsAny(prog, `\/:`) {
		if SsWinIsFile(prog) {
			return prog, true
		}
		if filepath.Ext(prog) == "" && SsWinIsFile(prog+".exe") {
			return prog + ".exe", true
		}
		return "", false
	}
	return ssMiscSearchExe(c, prog)
}
