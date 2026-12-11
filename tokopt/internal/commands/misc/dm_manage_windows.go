//go:build windows

package cmdmisc

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func DmManageContext() (*settingspkg.SsCtx, bool) {
	now := time.Now()
	e, ok := quality.PtQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	root := dbcore.ExFindPluginRoot()
	if root == "" {
		return nil, false
	}
	return &settingspkg.SsCtx{In: map[string]any{}, Now: now, Plan: settingspkg.HookPlan{Root: root}, Home: e.ClaudeDir, Snap: snap, Env: e, Stderr: os.Stderr}, true
}

// DmSkillName accepts a single path component. Trailing dots and spaces are
// refused too: Windows drops them, so ".. " would name the parent.
func DmSkillName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "/\\:\x00") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

func DmLexists(p string) bool { _, err := os.Lstat(p); return err == nil }

// DmSkillLock is _skill_mgmt_lock(). Every caller is a user's own action, so it
// waits up to 2 s and takes over a released lease (like settings.SsWriteSettingsUser):
// `skill restore` right after `skill archive` must not be refused. A critical
// section only: the OS lock .skill-mgmt.lease.lock comes first, the lease file
// stays for 6.0.x binaries (legacy lease: drop after 6.1).
func DmSkillLock(c *settingspkg.SsCtx) (release func(), ok bool) {
	dir := filepath.Join(c.Env.ClaudeDir, "_backups")
	_ = os.MkdirAll(dir, 0o777)
	l := platform.NewPtLeaseOS(filepath.Join(dir, ".skill-mgmt.lease"), 2.0, false)
	l.ReclaimReleased = true
	if !l.Acquire() {
		return nil, false
	}
	return l.Release, true
}

func DmRecordSkillArchive(c *settingspkg.SsCtx, name, dst string) {
	defer func() { _ = recover() }() // record_skill_action swallows everything
	skillMD := filepath.Join(dst, "SKILL.md")
	marker := filepath.Join(dst, analytics.DmSymlinkMarker)
	if !dmIsFile(skillMD) && dmIsFile(marker) {
		data, err := os.ReadFile(marker)
		if err != nil || !utf8.Valid(data) {
			return
		}
		skillMD = filepath.Join(pyx.StripSpace(string(data)), "SKILL.md")
	}
	before := settingspkg.SsStructTokensFromFrontmatter(skillMD)
	if before < 1 {
		return
	}
	trim := settingspkg.SsStructMakeTrim("skills", name, "global", before, 0, settingspkg.SsStructNowISO(settingspkg.SsMiscNow()), "audit_action", dst)
	trim = quality.JsonObjSet(trim, "origin", "skill_archive")
	path := filepath.Join(c.Snap, settingspkg.SsStructTrimsFile)
	id := settingspkg.SsStructObjVal(trim, "id")
	for _, r := range settingspkg.SsStructReadJSONL(path) {
		if settingspkg.SsStructGet(r, "kind") == "trim" && settingspkg.SsStructGet(r, "id") == id {
			return
		}
	}
	_ = settingspkg.SsStructAppend(path, trim)
}

func DmRecordSkillRestore(c *settingspkg.SsCtx, name string) {
	defer func() { _ = recover() }()
	path := filepath.Join(c.Snap, settingspkg.SsStructTrimsFile)
	ts := settingspkg.SsStructNowISO(settingspkg.SsMiscNow())
	for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(path)) {
		if settingspkg.SsStructObjVal(t.Row, "component") == "skills" && settingspkg.SsStructObjVal(t.Row, "item") == name && !pyx.PtQTruthy(t.ClosedAt) {
			_ = settingspkg.SsStructAppend(path, pyx.JsonObj{{K: "kind", V: "close"}, {K: "trim_id", V: t.Id}, {K: "ts", V: ts}, {K: "reason", V: "skill restored"}})
		}
	}
}

func dmMCPSettings(c *settingspkg.SsCtx) (pyx.JsonObj, bool) {
	settings, ok := settingspkg.SsSettingsReadForWrite(c)
	return settings, ok && len(settings) > 0
}

func DmDisableMCP(c *settingspkg.SsCtx, name string) bool {
	settings, ok := dmMCPSettings(c)
	if !ok {
		return false
	}
	active, disabled := analytics.DmServers(settings, "mcpServers"), analytics.DmServers(settings, analytics.DmDisabledMCPKey)
	config, has := pyx.JsonObjGet(active, name)
	if !has {
		return false
	}
	active = settingspkg.SsObjDel(active, name)
	disabled = quality.JsonObjSet(disabled, name, config)
	settings = quality.JsonObjSet(settings, analytics.DmDisabledMCPKey, disabled)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	return settingspkg.SsWriteSettingsUser(c, settings)
}

func DmEnableMCP(c *settingspkg.SsCtx, name string) bool {
	settings, ok := dmMCPSettings(c)
	if !ok {
		return false
	}
	active, disabled := analytics.DmServers(settings, "mcpServers"), analytics.DmServers(settings, analytics.DmDisabledMCPKey)
	config, has := pyx.JsonObjGet(disabled, name)
	if !has {
		return false
	}
	disabled = settingspkg.SsObjDel(disabled, name)
	active = quality.JsonObjSet(active, name, config)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	if len(disabled) > 0 {
		settings = quality.JsonObjSet(settings, analytics.DmDisabledMCPKey, disabled)
	} else {
		settings = settingspkg.SsObjDel(settings, analytics.DmDisabledMCPKey)
	}
	return settingspkg.SsMisc2WriteRemovingAs(c, settings, analytics.DmDisabledMCPKey, true)
}
