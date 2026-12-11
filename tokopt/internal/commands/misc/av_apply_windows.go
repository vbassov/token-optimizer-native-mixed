//go:build windows

package cmdmisc

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"golang.org/x/sys/windows"
)

type AvApplyRun struct {
	X     *analytics.AvCtx
	Wrote bool // the first write happened: no hand-off from here on
}

// avOSErrorText is str(OSError) as far as this port renders it.
func avOSErrorText(err error) string {
	var errno windows.Errno
	if pe, ok := err.(*os.PathError); ok {
		if en, ok := pe.Err.(windows.Errno); ok {
			errno = en
			return "[WinError " + pyx.Itoa64(int64(errno)) + "] " + strings.TrimSuffix(en.Error(), ".") + ": " + pyx.ReprStr(pe.Path)
		}
	}
	if le, ok := err.(*os.LinkError); ok {
		if en, ok := le.Err.(windows.Errno); ok {
			return "[WinError " + pyx.Itoa64(int64(en)) + "] " + strings.TrimSuffix(en.Error(), ".") + ": " + pyx.ReprStr(le.Old) + " -> " + pyx.ReprStr(le.New)
		}
	}
	return err.Error()
}

// manageSkill is dashboard._manage_skill(action, name) with its printed lines.
func (r *AvApplyRun) ManageSkill(action, name string) bool {
	c := r.X.C
	release, ok := DmSkillLock(c)
	if !ok {
		c.Print("  Another skill change is in progress; try again.")
		return false
	}
	defer release()
	r.Wrote = true
	if name == "" || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		c.Print("  [!] Invalid skill name: " + name)
		return false
	}
	if strings.ContainsRune(name, ':') {
		pyx.PtQFail("skill name with a drive separator")
	}
	skills := filepath.Join(c.Env.ClaudeDir, "skills")
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	if action == "archive" {
		archiveName := "skills-archived-" + time.Now().Format("20060102")
		archive := filepath.Join(backups, archiveName)
		src, dst := filepath.Join(skills, name), filepath.Join(archive, name)
		if !DmLexists(src) {
			c.Print("  Skill '" + name + "' not found in " + skills)
			return false
		}
		if DmLexists(dst) {
			c.Print("  Skill '" + name + "' already archived. Remove it first.")
			return false
		}
		err := os.MkdirAll(archive, 0o777)
		if err == nil {
			if platform.DmIsLink(src) {
				var target string
				if target, err = os.Readlink(src); err == nil {
					if err = os.MkdirAll(dst, 0o777); err == nil {
						if err = os.WriteFile(filepath.Join(dst, analytics.DmSymlinkMarker), []byte(target), 0o666); err == nil {
							err = os.Remove(src)
						}
					}
				}
			} else {
				err = AvMove(src, dst)
			}
		}
		if err != nil {
			c.Print("  [!] Failed to archive '" + name + "': " + avOSErrorText(err))
			return false
		}
		DmRecordSkillArchive(c, name, dst)
		c.Print("  Archived: " + name + " -> " + archiveName + "/")
		return true
	}
	// restore
	if quality.PtQExists(backups) {
		dirs := analytics.DmSortedNames(backups)
		for i := len(dirs) - 1; i >= 0; i-- {
			ad := filepath.Join(backups, dirs[i])
			if !platform.DmIsDir(ad) || !analytics.DmArchivePrefix(dirs[i]) {
				continue
			}
			src := filepath.Join(ad, name)
			if !DmLexists(src) {
				continue
			}
			dst := filepath.Join(skills, name)
			if DmLexists(dst) {
				c.Print("  Skill '" + name + "' already exists in skills/. Remove it first.")
				return false
			}
			marker := filepath.Join(src, analytics.DmSymlinkMarker)
			if platform.DmIsDir(src) && quality.PtQExists(marker) && !quality.PtQExists(filepath.Join(src, "SKILL.md")) {
				data, err := os.ReadFile(marker)
				if err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
				if !utf8.Valid(data) {
					analytics.AvRaise("UnicodeDecodeError")
				}
				target := pyx.StripSpace(analytics.SsPyText(data))
				if target == "" {
					c.Print("  [!] Archived link target for '" + name + "' is empty; cannot restore.")
					return false
				}
				if err := os.Symlink(target, dst); err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
				if err := os.RemoveAll(src); err != nil {
					_ = os.Remove(dst)
					c.Print("  [!] Failed to clear archive for '" + name + "': " + avOSErrorText(err))
					return false
				}
			} else {
				// shutil.move falls back to copytree, which makes a missing skills/.
				_ = os.MkdirAll(skills, 0o777) // a failure surfaces in the rename
				if err := AvMove(src, dst); err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
			}
			DmRecordSkillRestore(c, name)
			c.Print("  Restored: " + name + " from " + dirs[i] + "/")
			if left, err := os.ReadDir(ad); err == nil && len(left) == 0 {
				_ = os.Remove(ad)
			}
			return true
		}
	}
	c.Print("  Skill '" + name + "' not found in any archive directory.")
	return false
}
