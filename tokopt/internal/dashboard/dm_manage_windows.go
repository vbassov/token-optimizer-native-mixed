//go:build windows

package dashboard

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func RunAPIManage(args []string) (code int) {
	if len(args) < 2 {
		return keepwarm.DmExitHandoff
	}
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(pyx.PtQUnsure); !is {
				panic(r)
			}
			code = keepwarm.DmExitHandoff
		}
	}()
	res, ok := dmAPIManage(args[0], args[1])
	if !ok {
		return keepwarm.DmExitHandoff
	}
	_, _ = io.WriteString(os.Stdout, pyx.JsonDumps(res, true, false))
	return 0
}

func dmAPIManage(endpoint, name string) (pyx.JsonObj, bool) {
	reply := func(ok bool, msg string, manage any) pyx.JsonObj {
		return pyx.JsonObj{{K: "ok", V: ok}, {K: "message", V: msg}, {K: "manage", V: manage}}
	}
	if strings.ContainsRune(name, 0) || slices.Contains(strings.Split(strings.ReplaceAll(name, `\`, "/"), "/"), "..") {
		return reply(false, "Rejected unsafe name: "+name, nil), true
	}
	var op func(*settingspkg.SsCtx, string) bool
	var done, failed string
	switch endpoint {
	case "skill/archive":
		op, done, failed = dmArchiveSkill, "Archived skill: ", "Failed to archive: "
	case "skill/restore":
		op, done, failed = dmRestoreSkill, "Restored skill: ", "Failed to restore: "
	case "mcp/disable":
		op, done, failed = cmdmisc.DmDisableMCP, "Disabled MCP server: ", "Failed to disable: "
	case "mcp/enable":
		op, done, failed = cmdmisc.DmEnableMCP, "Enabled MCP server: ", "Failed to enable: "
	default:
		return reply(false, "Unknown endpoint: "+endpoint, nil), true
	}
	c, ok := cmdmisc.DmManageContext()
	if !ok {
		return nil, false
	}
	// Dry read: a hand-off must happen before the mutation, not after it.
	settingspkg.SsStructCatch(func() { analytics.DmManageData(c) })
	if !op(c, name) {
		return reply(false, failed+name, nil), true
	}
	return reply(true, done+name, dmManageDataAfter()), true
}

// dmManageDataAfter reads the Manage data again with a fresh context. The
// change is already made, so any failure just leaves "manage" null.
func dmManageDataAfter() (manage any) {
	defer func() {
		if r := recover(); r != nil {
			manage = nil
		}
	}()
	c, ok := cmdmisc.DmManageContext()
	if !ok {
		return nil
	}
	return analytics.DmManageData(c)
}

// dmMove is shutil.move: across volumes src is removed only once every file
// reached dst (cmdmisc.AvMove).
func dmMove(src, dst string) bool { return cmdmisc.AvMove(src, dst) == nil }

func dmArchiveSkill(c *settingspkg.SsCtx, name string) bool {
	release, ok := cmdmisc.DmSkillLock(c)
	if !ok {
		return false
	}
	defer release()
	if !cmdmisc.DmSkillName(name) {
		return false
	}
	src := filepath.Join(c.Env.ClaudeDir, "skills", name)
	if !cmdmisc.DmLexists(src) {
		return false
	}
	archive := filepath.Join(c.Env.ClaudeDir, "_backups", "skills-archived-"+settingspkg.SsMiscNow().Format("20060102"))
	dst := filepath.Join(archive, name)
	if cmdmisc.DmLexists(dst) || os.MkdirAll(archive, 0o777) != nil {
		return false
	}
	if st, err := os.Lstat(src); err == nil && st.Mode()&os.ModeSymlink != 0 {
		// Record the link target and remove only the link, never the source.
		target, err := os.Readlink(src)
		if err != nil || os.MkdirAll(dst, 0o777) != nil ||
			os.WriteFile(filepath.Join(dst, analytics.DmSymlinkMarker), []byte(target), 0o666) != nil ||
			os.Remove(src) != nil {
			return false
		}
	} else if !dmMove(src, dst) {
		return false
	}
	cmdmisc.DmRecordSkillArchive(c, name, dst)
	return true
}

func dmRestoreSkill(c *settingspkg.SsCtx, name string) bool {
	release, ok := cmdmisc.DmSkillLock(c)
	if !ok {
		return false
	}
	defer release()
	if !cmdmisc.DmSkillName(name) {
		return false
	}
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	dirs := analytics.DmSortedNames(backups)
	for i := len(dirs) - 1; i >= 0; i-- {
		ad := filepath.Join(backups, dirs[i])
		if !platform.DmIsDir(ad) || !analytics.DmArchivePrefix(dirs[i]) {
			continue
		}
		src := filepath.Join(ad, name)
		if !cmdmisc.DmLexists(src) {
			continue
		}
		skills := filepath.Join(c.Env.ClaudeDir, "skills")
		dst := filepath.Join(skills, name)
		if cmdmisc.DmLexists(dst) || os.MkdirAll(skills, 0o777) != nil {
			return false
		}
		marker := filepath.Join(src, analytics.DmSymlinkMarker)
		if platform.DmIsDir(src) && settingspkg.SsStructExists(marker) && !settingspkg.SsStructExists(filepath.Join(src, "SKILL.md")) {
			data, err := os.ReadFile(marker)
			if err != nil || !utf8.Valid(data) {
				return false
			}
			target := pyx.StripSpace(string(data))
			if target == "" || os.Symlink(target, dst) != nil {
				return false
			}
			if os.RemoveAll(src) != nil {
				_ = os.Remove(dst) // so a retry is not blocked
				return false
			}
		} else if !dmMove(src, dst) {
			return false
		}
		cmdmisc.DmRecordSkillRestore(c, name)
		if left, err := os.ReadDir(ad); err == nil && len(left) == 0 {
			_ = os.Remove(ad)
		}
		return true
	}
	return false
}
