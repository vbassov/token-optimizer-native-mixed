package quality

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// RpScriptsDirRel is the plugin's Python scripts directory below the root.
var RpScriptsDirRel = filepath.Join("skills", "token-optimizer", "scripts")

// RpGone reports whether p does not exist at all (a dangling link or an
// unreadable entry does not count).
func RpGone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// RpEvalPluginScript is filepath.EvalSymlinks of the plugin script; once the
// file is gone, of its directory, joined with name.
func RpEvalPluginScript(root, name string) (string, error) {
	p := filepath.Join(root, RpScriptsDirRel, name)
	real, err := filepath.EvalSymlinks(p)
	if err != nil && RpGone(p) {
		if dir, derr := filepath.EvalSymlinks(filepath.Dir(p)); derr == nil {
			return filepath.Join(dir, name), nil
		}
	}
	return real, err
}
