//go:build windows

package main

// dm_manage_windows.go: `tokopt api-manage <skill/archive|skill/restore|
// mcp/disable|mcp/enable> <name>`, the daemon's Manage-tab child (cli.py
// "api-manage"): dashboard._manage_skill / _manage_mcp,
// structural_ledger.record_skill_action and _collect_management_data. One JSON
// object {ok, message, manage} on stdout, exit 0; the daemon keys off "ok".
// Everything this port cannot read exactly is found BEFORE the first write
// (exit 75, Python does the whole operation).

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dmSymlinkMarker  = ".symlink-target" // SYMLINK_TARGET_MARKER
	dmDisabledMCPKey = "_disabledMcpServers"
)

func dmArchivePrefix(name string) bool { // SKILL_ARCHIVE_DIR_PREFIXES
	return strings.HasPrefix(name, "skills-archived") || strings.HasPrefix(name, "skills-deduped")
}

func dmManageContext() (*settingspkg.SsCtx, bool) {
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

func runAPIManage(args []string) (code int) {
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
		op, done, failed = dmDisableMCP, "Disabled MCP server: ", "Failed to disable: "
	case "mcp/enable":
		op, done, failed = dmEnableMCP, "Enabled MCP server: ", "Failed to enable: "
	default:
		return reply(false, "Unknown endpoint: "+endpoint, nil), true
	}
	c, ok := dmManageContext()
	if !ok {
		return nil, false
	}
	// Dry read: a hand-off must happen before the mutation, not after it.
	settingspkg.SsStructCatch(func() { dmManageData(c) })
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
	c, ok := dmManageContext()
	if !ok {
		return nil
	}
	return dmManageData(c)
}

// ---- skills -----------------------------------------------------------------

// dmSkillName accepts a single path component. Trailing dots and spaces are
// refused too: Windows drops them, so ".. " would name the parent.
func dmSkillName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "/\\:\x00") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

func dmLexists(p string) bool { _, err := os.Lstat(p); return err == nil }

// dmSkillLock is _skill_mgmt_lock(). Every caller is a user's own action, so it
// waits up to 2 s and takes over a released lease (like settings.SsWriteSettingsUser):
// `skill restore` right after `skill archive` must not be refused. A critical
// section only: the OS lock .skill-mgmt.lease.lock comes first, the lease file
// stays for 6.0.x binaries (legacy lease: drop after 6.1).
func dmSkillLock(c *settingspkg.SsCtx) (release func(), ok bool) {
	dir := filepath.Join(c.Env.ClaudeDir, "_backups")
	_ = os.MkdirAll(dir, 0o777)
	l := platform.NewPtLeaseOS(filepath.Join(dir, ".skill-mgmt.lease"), 2.0, false)
	l.ReclaimReleased = true
	if !l.Acquire() {
		return nil, false
	}
	return l.Release, true
}

// dmMove is shutil.move: across volumes src is removed only once every file
// reached dst (avMove).
func dmMove(src, dst string) bool { return avMove(src, dst) == nil }

func dmArchiveSkill(c *settingspkg.SsCtx, name string) bool {
	release, ok := dmSkillLock(c)
	if !ok {
		return false
	}
	defer release()
	if !dmSkillName(name) {
		return false
	}
	src := filepath.Join(c.Env.ClaudeDir, "skills", name)
	if !dmLexists(src) {
		return false
	}
	archive := filepath.Join(c.Env.ClaudeDir, "_backups", "skills-archived-"+settingspkg.SsMiscNow().Format("20060102"))
	dst := filepath.Join(archive, name)
	if dmLexists(dst) || os.MkdirAll(archive, 0o777) != nil {
		return false
	}
	if st, err := os.Lstat(src); err == nil && st.Mode()&os.ModeSymlink != 0 {
		// Record the link target and remove only the link, never the source.
		target, err := os.Readlink(src)
		if err != nil || os.MkdirAll(dst, 0o777) != nil ||
			os.WriteFile(filepath.Join(dst, dmSymlinkMarker), []byte(target), 0o666) != nil ||
			os.Remove(src) != nil {
			return false
		}
	} else if !dmMove(src, dst) {
		return false
	}
	dmRecordSkillArchive(c, name, dst)
	return true
}

func dmRestoreSkill(c *settingspkg.SsCtx, name string) bool {
	release, ok := dmSkillLock(c)
	if !ok {
		return false
	}
	defer release()
	if !dmSkillName(name) {
		return false
	}
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	dirs := dmSortedNames(backups)
	for i := len(dirs) - 1; i >= 0; i-- {
		ad := filepath.Join(backups, dirs[i])
		if !dmIsDir(ad) || !dmArchivePrefix(dirs[i]) {
			continue
		}
		src := filepath.Join(ad, name)
		if !dmLexists(src) {
			continue
		}
		skills := filepath.Join(c.Env.ClaudeDir, "skills")
		dst := filepath.Join(skills, name)
		if dmLexists(dst) || os.MkdirAll(skills, 0o777) != nil {
			return false
		}
		marker := filepath.Join(src, dmSymlinkMarker)
		if dmIsDir(src) && settingspkg.SsStructExists(marker) && !settingspkg.SsStructExists(filepath.Join(src, "SKILL.md")) {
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
		dmRecordSkillRestore(c, name)
		if left, err := os.ReadDir(ad); err == nil && len(left) == 0 {
			_ = os.Remove(ad)
		}
		return true
	}
	return false
}

// ---- the structural ledger --------------------------------------------------

func dmRecordSkillArchive(c *settingspkg.SsCtx, name, dst string) {
	defer func() { _ = recover() }() // record_skill_action swallows everything
	skillMD := filepath.Join(dst, "SKILL.md")
	marker := filepath.Join(dst, dmSymlinkMarker)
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

func dmRecordSkillRestore(c *settingspkg.SsCtx, name string) {
	defer func() { _ = recover() }()
	path := filepath.Join(c.Snap, settingspkg.SsStructTrimsFile)
	ts := settingspkg.SsStructNowISO(settingspkg.SsMiscNow())
	for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(path)) {
		if settingspkg.SsStructObjVal(t.Row, "component") == "skills" && settingspkg.SsStructObjVal(t.Row, "item") == name && !pyx.PtQTruthy(t.ClosedAt) {
			_ = settingspkg.SsStructAppend(path, pyx.JsonObj{{K: "kind", V: "close"}, {K: "trim_id", V: t.Id}, {K: "ts", V: ts}, {K: "reason", V: "skill restored"}})
		}
	}
}

// ---- MCP servers ------------------------------------------------------------

// dmServers is settings.get(key, {}) for a value the code then edits.
func dmServers(settings pyx.JsonObj, key string) pyx.JsonObj {
	v, has := pyx.JsonObjGet(settings, key)
	if !has {
		return pyx.JsonObj{}
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("MCP server map that is not an object")
	}
	return o
}

func dmMCPSettings(c *settingspkg.SsCtx) (pyx.JsonObj, bool) {
	settings, ok := settingspkg.SsSettingsReadForWrite(c)
	return settings, ok && len(settings) > 0
}

func dmDisableMCP(c *settingspkg.SsCtx, name string) bool {
	settings, ok := dmMCPSettings(c)
	if !ok {
		return false
	}
	active, disabled := dmServers(settings, "mcpServers"), dmServers(settings, dmDisabledMCPKey)
	config, has := pyx.JsonObjGet(active, name)
	if !has {
		return false
	}
	active = settingspkg.SsObjDel(active, name)
	disabled = quality.JsonObjSet(disabled, name, config)
	settings = quality.JsonObjSet(settings, dmDisabledMCPKey, disabled)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	return settingspkg.SsWriteSettingsUser(c, settings)
}

func dmEnableMCP(c *settingspkg.SsCtx, name string) bool {
	settings, ok := dmMCPSettings(c)
	if !ok {
		return false
	}
	active, disabled := dmServers(settings, "mcpServers"), dmServers(settings, dmDisabledMCPKey)
	config, has := pyx.JsonObjGet(disabled, name)
	if !has {
		return false
	}
	disabled = settingspkg.SsObjDel(disabled, name)
	active = quality.JsonObjSet(active, name, config)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	if len(disabled) > 0 {
		settings = quality.JsonObjSet(settings, dmDisabledMCPKey, disabled)
	} else {
		settings = settingspkg.SsObjDel(settings, dmDisabledMCPKey)
	}
	return settingspkg.SsMisc2WriteRemovingAs(c, settings, dmDisabledMCPKey, true)
}

// ---- _collect_management_data -----------------------------------------------

// dmSortedNames is sorted(dir.iterdir()) on Windows (case-insensitive).
func dmSortedNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.SliceStable(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	return names
}

// dmShlexQuote is shlex.quote.
func dmShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
		}
	}
	return s
}

func dmObj(o pyx.JsonObj, key string) pyx.JsonObj {
	v, _ := pyx.JsonObjGet(o, key)
	child, _ := v.(pyx.JsonObj)
	return child
}

func dmSortedKeys(o pyx.JsonObj) []string {
	keys := make([]string, 0, len(o))
	for _, kv := range o {
		keys = append(keys, kv.K)
	}
	sort.Strings(keys)
	return keys
}

// dmServerCfg is one server entry; a non-object is Python's AttributeError.
func dmServerCfg(servers pyx.JsonObj, name string) pyx.JsonObj {
	v, _ := pyx.JsonObjGet(servers, name)
	o, ok := v.(pyx.JsonObj)
	if !ok {
		settingspkg.SsStructRaiseNow("AttributeError: get")
	}
	return o
}

func dmGetOr(o pyx.JsonObj, key string, def any) any {
	if v, has := pyx.JsonObjGet(o, key); has {
		return v
	}
	return def
}

func dmManageData(c *settingspkg.SsCtx) pyx.JsonObj {
	m := settingspkg.NewSSStructM(c)
	if m == nil {
		settingspkg.SsStructRaiseNow("OSError: cwd")
	}
	comps := m.Measure()
	cmd := ledger.SsDmnMeasureCLI(c) + " "

	activeSkills := []any{}
	names, _ := dmGetOr(dmObj(comps, "skills"), "names", nil).([]any)
	var sorted []string
	for _, n := range names {
		if s, ok := n.(string); ok {
			sorted = append(sorted, s)
		}
	}
	sort.Strings(sorted)
	detail := dmObj(comps, "skills_detail")
	for _, n := range sorted {
		d := dmObj(detail, n)
		activeSkills = append(activeSkills, pyx.JsonObj{
			{K: "name", V: n},
			{K: "skill_name", V: dmGetOr(d, "skill_name", n)},
			{K: "tokens", V: dmGetOr(d, "frontmatter_tokens", int64(100))},
			{K: "description", V: dmGetOr(d, "description", "")},
			{K: "archive_cmd", V: cmd + "skill archive " + dmShlexQuote(n)},
		})
	}

	settingsV, _ := settingspkg.SsReadSettingsChecked(c)
	settings, ok := settingsV.(pyx.JsonObj)
	if !ok {
		settingspkg.SsStructRaiseNow("AttributeError: get")
	}
	servers, disabled := dmServers(settings, "mcpServers"), dmServers(settings, dmDisabledMCPKey)

	activeMCPs := []any{}
	for _, n := range dmSortedKeys(servers) {
		cfg := dmServerCfg(servers, n)
		var tools int
		switch t := dmGetOr(cfg, "tools", []any{}).(type) {
		case []any:
			tools = len(t)
		case pyx.JsonObj:
			tools = len(t)
		case string:
			tools = utf8.RuneCountInString(t)
		default:
			settingspkg.SsStructRaiseNow("TypeError: len")
		}
		activeMCPs = append(activeMCPs, pyx.JsonObj{
			{K: "name", V: n}, {K: "source", V: "local"}, {K: "tool_count", V: int64(tools)},
			{K: "command", V: dmGetOr(cfg, "command", "")},
			{K: "disable_cmd", V: cmd + "mcp disable " + dmShlexQuote(n)},
		})
	}
	disabledMCPs := []any{}
	for _, n := range dmSortedKeys(disabled) {
		disabledMCPs = append(disabledMCPs, pyx.JsonObj{{K: "name", V: n}, {K: "source", V: "local"}, {K: "enable_cmd", V: cmd + "mcp enable " + dmShlexQuote(n)}})
	}

	return pyx.JsonObj{
		{K: "skills", V: pyx.JsonObj{{K: "active", V: activeSkills}, {K: "archived", V: dmArchivedSkills(c, cmd)}}},
		{K: "mcp_servers", V: pyx.JsonObj{{K: "active", V: activeMCPs}, {K: "disabled", V: disabledMCPs}, {K: "cloud", V: dmCloudMCPs(servers, disabled)}}},
		{K: "v5_features", V: dmV5Status(c)},
	}
}

func dmArchivedSkills(c *settingspkg.SsCtx, cmd string) []any {
	out := []any{}
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	dirs := dmSortedNames(backups)
	for i := len(dirs) - 1; i >= 0; i-- {
		ad := filepath.Join(backups, dirs[i])
		if !dmIsDir(ad) || !dmArchivePrefix(dirs[i]) {
			continue
		}
		date := ""
		if parts := strings.SplitN(dirs[i], "-", 3); len(parts) == 3 {
			date = parts[2]
		}
		for _, name := range dmSortedNames(ad) {
			item := filepath.Join(ad, name)
			if !dmIsDir(item) {
				continue
			}
			skillMD := filepath.Join(item, "SKILL.md")
			hasMD := settingspkg.SsStructExists(skillMD)
			link := !hasMD && settingspkg.SsStructExists(filepath.Join(item, dmSymlinkMarker))
			if !hasMD && !link {
				continue
			}
			desc := ""
			if link {
				desc = "Symlinked skill"
			} else {
				data, err := os.ReadFile(skillMD)
				if err != nil {
					continue
				}
				if !utf8.Valid(data) {
					settingspkg.SsStructRaiseNow("UnicodeDecodeError")
				}
				desc = dmArchivedDesc(pyx.RuneHead(ssDmnUniversalNewlines(string(data)), 2000))
			}
			out = append(out, pyx.JsonObj{
				{K: "name", V: name}, {K: "archived_date", V: date}, {K: "archive_dir", V: dirs[i]},
				{K: "description", V: desc}, {K: "symlink", V: link},
				{K: "restore_cmd", V: cmd + "skill restore " + dmShlexQuote(name)},
			})
		}
	}
	return out
}

func dmArchivedDesc(content string) string {
	if !strings.HasPrefix(content, "---") {
		return ""
	}
	end := strings.Index(content[3:], "---")
	if end < 0 {
		return ""
	}
	for _, line := range strings.Split(content[3:3+end], "\n") {
		if s := pyx.StripSpace(line); strings.HasPrefix(s, "description:") {
			return pyx.RuneHead(pyx.StripSpace(s[12:]), 100)
		}
	}
	return ""
}

// dmCloudMCPs lists Claude Desktop's servers that settings.json does not have
// (the macOS path, as Python reads it on every OS).
func dmCloudMCPs(servers, disabled pyx.JsonObj) []any {
	out := []any{}
	home, ok := platform.UserHome()
	if !ok {
		return out
	}
	data, err := os.ReadFile(filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json"))
	if err != nil {
		return out
	}
	if !utf8.Valid(data) {
		settingspkg.SsStructRaiseNow("UnicodeDecodeError")
	}
	doc, err := pyx.JsonLoads(string(data))
	if err != nil {
		return out
	}
	root, ok := doc.(pyx.JsonObj)
	if !ok {
		settingspkg.SsStructRaiseNow("AttributeError: get")
	}
	cloud := dmObj(root, "mcpServers")
	for _, n := range dmSortedKeys(cloud) {
		if settingspkg.SsObjHas(servers, n) || settingspkg.SsObjHas(disabled, n) {
			continue
		}
		cfg := dmServerCfg(cloud, n)
		out = append(out, pyx.JsonObj{{K: "name", V: n}, {K: "source", V: "cloud"}, {K: "command", V: dmGetOr(cfg, "command", "")}})
	}
	return out
}

// dmV5More is what the Manage tab needs of measure.V5_FEATURES beyond
// ssV5Features.
type dmV5More struct {
	value  string
	impact int64
	how    string
	level  string
}

var dmV5Extra = map[string]dmV5More{
	"quality_nudges": {"Catches context rot early so you can /compact at the right moment. Prevents silent quality loss that leads to bad decisions.", 5,
		"Shows a one-line message like '[Token Optimizer] Quality dropped to 58. Consider /compact.' Fires at most 3 times per session with a 5-minute cooldown.", "none"},
	"context_size_advisory": {"Surfaces the size signal proactively at a measured threshold instead of waiting for quality to degrade. Eligibility, not an instruction: at most once per session.", 0,
		"Checks current host/transcript token telemetry (never a guessed window) against the configured threshold (300-400K, default 350K), requires progress beyond the first prompt, a safe pause between turns, and a valid current checkpoint. Silent below 300K and whenever telemetry is missing or contradictory.", "none"},
	"loop_detection": {"Catches loops before they burn through tokens. A single caught loop typically saves 10-50K tokens.", 8,
		"Watches for 3+ similar messages in the last 4 turns, or 3+ identical failing tool calls. Fires at most 2 times per session.", "none"},
	"delta_mode": {"This is the biggest single win. Typical sessions re-read the same file 2-5 times. Delta mode sends only what changed.", 20,
		"Stores file content (up to 50KB per file) in a local cache. On re-read, computes a compact diff. Falls back to full re-read if the diff is too large or the file is too big.", "low"},
	"structure_map_beta": {"Structure Map itself is always ON (soft-block mode). This flag enables local measurement logging. A 180K-token file re-read becomes 250 tokens.", 30,
		"Writes one row to your local SQLite when a code file re-read gets replaced with a function/class summary. The substitution runs regardless of this flag. This only controls whether savings events are recorded.", "none"},
	"bash_compress": {"Strips hundreds of lines of test/build/git output down to just the essentials. Best for sessions with lots of CLI commands.", 10,
		"A PreToolUse hook intercepts safe read-only commands and routes them through a compression wrapper. Only whitelisted commands (git status/log/diff, pytest, jest, npm install, ls) are touched. Compound commands (anything with &&, ;, |, $()) are never touched.", "low"},
	"first_read_shadow": {"Controls whether Token Optimizer ever shortens a large file on its FIRST read (not just re-reads). Turn off to opt out of first-read substitution entirely.", 0,
		"When on, large first reads of supported CODE files (python/typescript, 16KB-256KB) in validated cohorts may be served as a skeleton; everything else is measured only. When off, the entire first-read path is skipped.", "low"},
	"first_read_active": {"A large first-read code file (e.g. a 180KB module) comes back as a compact API skeleton, with the full content one `expand` away. As of v5.11.27 markdown/prose is NOT skeletoned -- only code.", 15,
		"Requires the master switch (above) on. The full original is archived first and recoverable via `expand <key>`, a ranged Read, or a direct Edit. A runtime tripwire auto-demotes a cohort back to measure-only if its live edit-rate exceeds the safety gate.", "low"},
}

// dmV5Status is _get_v5_feature_status() (keep-warm is not listed on Windows).
func dmV5Status(c *settingspkg.SsCtx) pyx.JsonObj {
	out := pyx.JsonObj{}
	for _, f := range ssV5Features {
		more := dmV5Extra[f.name]
		source, recommended := "default", f.recommended
		if _, set := quality.ResolveFeatureEnv(c.Env, f.envVar); set {
			source, recommended = "env", false
		} else if c.ReadConfigFlag(f.configKey, nil) != nil {
			source = "config"
		}
		out = append(out, pyx.JsonKV{K: f.name, V: pyx.JsonObj{
			{K: "label", V: f.label}, {K: "what", V: f.what}, {K: "value", V: more.value}, {K: "impact_pct", V: more.impact},
			{K: "how", V: more.how}, {K: "risk", V: f.risk}, {K: "risk_level", V: more.level}, {K: "recommended", V: recommended},
			{K: "enabled", V: dmV5Enabled(c, f)}, {K: "source", V: source}, {K: "env_var", V: f.envVar}, {K: "config_key", V: f.configKey},
		}})
	}
	return out
}
