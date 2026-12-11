//go:build windows

package analytics

// dm_manage_windows.go: `tokopt api-manage <skill/archive|skill/restore|
// mcp/disable|mcp/enable> <name>`, the daemon's Manage-tab child (cli.py
// "api-manage"): dashboard._manage_skill / _manage_mcp,
// structural_ledger.record_skill_action and _collect_management_data. One JSON
// object {ok, message, manage} on stdout, exit 0; the daemon keys off "ok".
// Everything this port cannot read exactly is found BEFORE the first write
// (exit 75, Python does the whole operation).

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const (
	DmSymlinkMarker  = ".symlink-target" // SYMLINK_TARGET_MARKER
	DmDisabledMCPKey = "_disabledMcpServers"
)

func DmArchivePrefix(name string) bool { // SKILL_ARCHIVE_DIR_PREFIXES
	return strings.HasPrefix(name, "skills-archived") || strings.HasPrefix(name, "skills-deduped")
}

// DmServers is settings.get(key, {}) for a value the code then edits.
func DmServers(settings pyx.JsonObj, key string) pyx.JsonObj {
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

// DmSortedNames is sorted(dir.iterdir()) on Windows (case-insensitive).
func DmSortedNames(dir string) []string {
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

func DmManageData(c *settingspkg.SsCtx) pyx.JsonObj {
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
	servers, disabled := DmServers(settings, "mcpServers"), DmServers(settings, DmDisabledMCPKey)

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
		{K: "v5_features", V: DmV5Status(c)},
	}
}

func dmArchivedSkills(c *settingspkg.SsCtx, cmd string) []any {
	out := []any{}
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	dirs := DmSortedNames(backups)
	for i := len(dirs) - 1; i >= 0; i-- {
		ad := filepath.Join(backups, dirs[i])
		if !platform.DmIsDir(ad) || !DmArchivePrefix(dirs[i]) {
			continue
		}
		date := ""
		if parts := strings.SplitN(dirs[i], "-", 3); len(parts) == 3 {
			date = parts[2]
		}
		for _, name := range DmSortedNames(ad) {
			item := filepath.Join(ad, name)
			if !platform.DmIsDir(item) {
				continue
			}
			skillMD := filepath.Join(item, "SKILL.md")
			hasMD := settingspkg.SsStructExists(skillMD)
			link := !hasMD && settingspkg.SsStructExists(filepath.Join(item, DmSymlinkMarker))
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
				desc = dmArchivedDesc(pyx.RuneHead(pyx.SsDmnUniversalNewlines(string(data)), 2000))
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
// SsV5Features.
type dmV5More struct {
	value  string
	impact int64
	How    string
	level  string
}

var DmV5Extra = map[string]dmV5More{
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

// DmV5Status is _get_v5_feature_status() (keep-warm is not listed on Windows).
func DmV5Status(c *settingspkg.SsCtx) pyx.JsonObj {
	out := pyx.JsonObj{}
	for _, f := range SsV5Features {
		more := DmV5Extra[f.Name]
		source, recommended := "default", f.Recommended
		if _, set := quality.ResolveFeatureEnv(c.Env, f.EnvVar); set {
			source, recommended = "env", false
		} else if c.ReadConfigFlag(f.ConfigKey, nil) != nil {
			source = "config"
		}
		out = append(out, pyx.JsonKV{K: f.Name, V: pyx.JsonObj{
			{K: "label", V: f.Label}, {K: "what", V: f.What}, {K: "value", V: more.value}, {K: "impact_pct", V: more.impact},
			{K: "how", V: more.How}, {K: "risk", V: f.Risk}, {K: "risk_level", V: more.level}, {K: "recommended", V: recommended},
			{K: "enabled", V: DmV5Enabled(c, f)}, {K: "source", V: source}, {K: "env_var", V: f.EnvVar}, {K: "config_key", V: f.ConfigKey},
		}})
	}
	return out
}
