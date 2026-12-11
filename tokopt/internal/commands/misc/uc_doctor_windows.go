//go:build windows

package cmdmisc

// uc_doctor_windows.go: `tokopt doctor [--json]`, audit.doctor. Every check is a
// port another command already uses; this file orders them and prints them. The
// "Python <version>" row has no meaning here and names the binary instead.

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type ucCheck struct{ status, name, detail string }

type ucDoctor struct {
	x            *analytics.AvCtx
	checks       []ucCheck
	score, total int
}

// add records one scored check.
func (d *ucDoctor) add(ok bool, name, detail string) {
	d.total++
	status := "!!"
	if ok {
		status = "OK"
		d.score++
	}
	d.checks = append(d.checks, ucCheck{status, name, detail})
}

func RunDoctor(args []string) int { return AvRun(args, ucDoctorRun) }

func ucDoctorRun(x *analytics.AvCtx, args []string) int {
	d := &ucDoctor{x: x}
	c := x.C
	settings := quality.ReadSettingsJSON(c.Env)

	isPlugin := ucPluginCached(c.Env.ClaudeDir)
	isSkill := quality.PtQExists(filepath.Join(c.Env.ClaudeDir, "skills", "token-optimizer"))
	switch {
	case isPlugin:
		d.add(true, "Install", "plugin mode")
	case isSkill:
		d.add(true, "Install", "skill mode (symlink)")
	default:
		d.add(false, "Install", "not detected (install the plugin)")
	}
	d.add(true, "tokopt", "native binary")
	window, source := quality.DetectContextWindow(c.Env)
	d.add(true, "Context window", AvFmtWindow(window)+" detected ("+source+")")

	switch {
	case ucSessionEndInSettings(c, settings):
		d.add(true, "SessionEnd hook", "active (settings.json)")
	case settingspkg.SsIsPluginInstalled(c) || mcHookInstalled(c, settings):
		d.add(true, "SessionEnd hook", "active (plugin hooks.json)")
	default:
		d.add(false, "SessionEnd hook", settingspkg.McHint(c, "missing (fix: python3 measure.py setup-hook)"))
	}
	if status, detail, has := ucToolSearch(settings); has {
		d.add(status, "Tool search", detail)
	}
	d.smartCompact(settings)
	d.qualityBar(settings)
	d.trends()

	switch arc := analytics.DbSmallArchiveCheck(x.Db); pyx.PtQGet(arc, "status", nil) {
	case "ok":
		d.add(true, "Tool archive", "replacements confirmed in transcripts")
	case "warning":
		msg, _ := pyx.PtQGet(arc, "message", "replacements not applied").(string)
		d.add(false, "Tool archive", msg)
	}
	if st, err := os.Stat(x.Db.DashboardPath); err == nil {
		d.add(true, "Dashboard", "fresh ("+ucAge(st.ModTime())+")")
	} else {
		d.add(false, "Dashboard", settingspkg.McHint(c, "not generated (fix: python3 measure.py dashboard)"))
	}

	d.total++
	d.checks = append(d.checks, ucAutocompact(settings))
	d.score++ // explain-only: it counts whatever it says

	if broken := ucBrokenSymlinks(filepath.Join(c.Env.ClaudeDir, "skills")); len(broken) == 0 {
		d.add(true, "Symlinks", "no broken symlinks")
	} else {
		d.add(false, "Symlinks", strconv.Itoa(len(broken))+" broken: "+strings.Join(broken[:min(5, len(broken))], ", "))
	}
	if isPlugin && isSkill {
		d.add(false, "Duplicate installs", "both plugin and skill detected (pick one)")
	} else {
		d.add(true, "No duplicate installs", "")
	}
	d.pluginPaths()
	d.daemon()
	d.healRows()

	if settingspkg.ContainsStr(args, "--json") {
		list := make([]any, len(d.checks))
		for i, k := range d.checks {
			list[i] = pyx.JsonObj{{K: "status", V: k.status}, {K: "name", V: k.name}, {K: "detail", V: k.detail}}
		}
		result := pyx.JsonObj{{K: "score", V: int64(d.score)}, {K: "total", V: int64(d.total)}, {K: "checks", V: list},
			{K: "subagent_cache", V: SubagentBlock(x)}}
		if recs := ledger.McRecsBlock(x.Sc); recs != nil {
			result = append(result, pyx.JsonKV{K: "usage_recommendations", V: recs})
		}
		c.Print(quality.JsonDumpsIndent(result, true))
		return 0
	}
	d.print()
	return 0
}

func (d *ucDoctor) print() {
	c := d.x.C
	c.Print("\nTOKEN OPTIMIZER DOCTOR")
	c.Print(strings.Repeat("=", 40))
	for _, k := range d.checks {
		icon, detail := "[!!]", ""
		if k.status == "OK" {
			icon = "[OK]"
		}
		if k.detail != "" {
			detail = "  " + k.detail
		}
		c.Print("  " + icon + "  " + k.name + ": " + detail) // {icon:5s}
	}
	ucOptional(func() { d.subagentRow() })
	ucOptional(func() {
		items, _ := pyx.PtQGet(ledger.McRecsBlock(d.x.Sc), "items", nil).([]any)
		for _, it := range items {
			line, ok, err := ledger.McRecsItemLine(it)
			if err != nil {
				return
			}
			if ok && line != "" {
				c.Print("        " + line)
			}
		}
	})
	c.Print("\n  Score: " + strconv.Itoa(d.score) + "/" + strconv.Itoa(d.total))
	for _, k := range d.checks {
		if _, after, found := strings.Cut(k.detail, "fix: "); k.status == "!!" && found {
			after, _, _ = strings.Cut(after, "fix: ")
			c.Print("  Fix: " + strings.TrimRight(after, ")"))
			break
		}
	}
	c.Print("")
}

// ucOptional is a row doctor must never fail on.
func ucOptional(row func()) {
	defer func() { _ = recover() }()
	row()
}

func (d *ucDoctor) subagentRow() {
	c := d.x.C
	block := SubagentBlock(d.x)
	str := func(o pyx.JsonObj, k string) string { s, _ := pyx.PtQGet(o, k, nil).(string); return s }
	state := str(block, "state")
	if state == "" {
		state = "unknown"
	}
	payoff, _ := pyx.PtQGet(block, "payoff", nil).(pyx.JsonObj)
	net := 0.0
	if n, ok := pyx.PtQNumOf(pyx.PtQGet(payoff, "net_usd_est", nil)); ok {
		net = n.F
		if !n.IsF {
			net = float64(n.I)
		}
	}
	detail := "state: " + state + "; last " + pyx.PtQStr(pyx.PtQGet(payoff, "window_days", int64(30))) +
		"d estimated net " + McRecsUSD(net, false)
	if str(block, "billing_mode") == "subscription" {
		detail += " API-equivalent"
	}
	detail += " (estimate)"
	auto, _ := pyx.PtQGet(block, "auto_decision", nil).(pyx.JsonObj)
	reason := str(auto, "reason")
	if reason != "" {
		detail += "; verdict: " + reason
	}
	c.Print("        Subagent cache: " + detail)
	rec, _ := pyx.PtQGet(block, "recommendation", nil).(pyx.JsonObj)
	if line := str(rec, "line"); line != "" && line != reason && !ledger.McRecsCovers(d.x.Sc, "subagent_cache") {
		c.Print("          advice: " + line)
	}
	if hint := str(block, "hint"); hint != "" {
		c.Print("          note: " + hint)
	}
	if state == "set" {
		c.Print("        Undo: " + ledger.McScCmd(c, "disable"))
	}
}

// ucPluginCached is a glob of plugins/cache/*/token-optimizer/* finding anything.
func ucPluginCached(claudeDir string) bool {
	cache := filepath.Join(claudeDir, "plugins", "cache")
	markets, _ := os.ReadDir(cache)
	for _, m := range markets {
		if strings.HasPrefix(m.Name(), ".") {
			continue
		}
		versions, _ := os.ReadDir(filepath.Join(cache, m.Name(), "token-optimizer"))
		for _, v := range versions {
			if !strings.HasPrefix(v.Name(), ".") {
				return true
			}
		}
	}
	return false
}

// ucSessionEndInSettings is _is_hook_installed(settings, settings_only=True).
func ucSessionEndInSettings(c *settingspkg.SsCtx, settings pyx.JsonObj) bool {
	for _, hook := range mcOwnSessionEnd(c, settings) {
		if cmd, ok := pyx.PtQGet(hook, "command", "").(string); ok && mcSessionEndCommand(cmd) {
			return true
		}
	}
	return false
}

// ucToolSearch is tool_search_diagnostic.diagnose_tool_search.
func ucToolSearch(settings pyx.JsonObj) (ok bool, detail string, has bool) {
	const doc = "https://code.claude.com/docs/en/agent-sdk/tool-search"
	const caveat = "Only enable through a proxy after confirming tool_reference support; " +
		"model, deployment and managed policy can still disable it. " + doc
	env, _ := pyx.PtQGet(settings, "env", nil).(pyx.JsonObj)
	effective := func(key string) string {
		if v, set := os.LookupEnv(key); set {
			return pyx.StripSpace(v)
		}
		s, _ := pyx.PtQGet(env, key, "").(string)
		return pyx.StripSpace(s)
	}
	base, mode := effective("ANTHROPIC_BASE_URL"), effective("ENABLE_TOOL_SEARCH")
	switch strings.ToLower(effective("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS")) {
	case "", "0", "false", "no":
	default:
		return false, "Tool search is disabled by CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS. " + doc, true
	}
	valid := mode == "" || mode == "true" || mode == "false" || mode == "auto"
	if pct, found := strings.CutPrefix(mode, "auto:"); found {
		n, err := strconv.Atoi(pct)
		valid = err == nil && len(pct) <= 3 && pct[0] >= '0' && pct[0] <= '9' && n <= 100
	}
	if !valid {
		return false, "ENABLE_TOOL_SEARCH is invalid; effective behavior is unknown. " + caveat, true
	}
	custom := false
	if base != "" {
		u, err := url.Parse(base)
		custom = err != nil || !(u.Scheme == "https" && strings.ToLower(u.Hostname()) == "api.anthropic.com" &&
			(u.Port() == "" || u.Port() == "443") && (u.User == nil || u.User.String() == "" || u.User.String() == ":"))
	}
	switch {
	case mode == "false":
		return false, "Tool search is explicitly off; tool definitions load upfront. " + caveat, true
	case custom && mode == "":
		return false, "A non-default ANTHROPIC_BASE_URL can disable tool search by default; " +
			"tool definitions may load upfront. " + caveat, true
	case mode != "":
		return true, "ENABLE_TOOL_SEARCH=" + mode + "; proxy compatibility is unverified, " +
			"and model/deployment/managed-policy fallbacks may apply. " + doc, true
	}
	return false, "", false
}

func (d *ucDoctor) smartCompact(settings pyx.JsonObj) {
	count := 0
	var missing []string
	for _, kv := range analytics.DbHooksSmartCompact(d.x.Db, settings) {
		if kv.V == true {
			count++
		} else {
			missing = append(missing, kv.K)
		}
	}
	switch {
	case count == 4:
		d.add(true, "Smart Compaction", "4/4 hooks active")
	case count > 0:
		d.add(false, "Smart Compaction", strconv.Itoa(count)+"/4 hooks (missing: "+strings.Join(missing, ", ")+")")
	default:
		d.add(false, "Smart Compaction", settingspkg.McHint(d.x.C, "not installed (fix: python3 measure.py setup-smart-compact)"))
	}
}

func (d *ucDoctor) qualityBar(settings pyx.JsonObj) {
	c := d.x.C
	qb, err := settingspkg.SsQBarInstalled(c, settings)
	if err != nil {
		pyx.PtQFail("status line state")
	}
	path := ""
	line, _ := pyx.PtQGet(settings, "statusLine", nil).(pyx.JsonObj)
	if cmd, _ := pyx.PtQGet(line, "command", nil).(string); cmd != "" {
		if _, _, p, ok := settingspkg.SsStatuslineJSInCommand(cmd); ok {
			path = p
		}
	}
	expanded := path
	if rest, found := strings.CutPrefix(path, "~"); found && (rest == "" || rest[0] == '/' || rest[0] == '\\') {
		expanded = d.x.Db.Home + rest
	}
	isFile := func() bool { st, err := os.Stat(expanded); return err == nil && st.Mode().IsRegular() }
	switch {
	case qb.Statusline && path != "" && !isFile():
		d.add(false, "Quality bar", settingspkg.McHint(c, "status line runs a missing file: "+path+
			" (fix: start a new session, it re-points it; or python3 measure.py setup-quality-bar --force)"))
	case qb.Statusline && qb.Hook:
		note := ""
		if path != "" {
			a, err1 := filepath.Abs(path)
			b, err2 := filepath.Abs(settingspkg.SsGetStatuslinePath(c))
			if err1 != nil || err2 != nil || !strings.EqualFold(a, b) {
				note = " (runs another Token Optimizer copy: " + path + ")"
			}
		}
		d.add(true, "Quality bar", "status line + hook active"+note)
	default:
		var missing []string
		if !qb.Statusline {
			missing = append(missing, "status line")
		}
		if !qb.Hook {
			missing = append(missing, "cache hook")
		}
		d.add(false, "Quality bar", settingspkg.McHint(c, "missing: "+strings.Join(missing, ", ")+
			" (fix: python3 measure.py setup-quality-bar)"))
	}
}

func ucAge(mod time.Time) string {
	hours := time.Since(mod).Seconds() / 3600
	if hours < 1 {
		return strconv.Itoa(int(hours*60)) + "m ago"
	}
	return strconv.Itoa(int(hours)) + "h ago"
}

func (d *ucDoctor) trends() {
	path := d.x.Db.TrendsDB
	st, err := os.Stat(path)
	if err != nil {
		d.add(false, "Trends DB", settingspkg.McHint(d.x.C, "not found (fix: python3 measure.py collect)"))
		return
	}
	if db, ok := platform.SqlConnectRO(path, 5*time.Second); ok {
		defer db.Close()
		row, err := db.QueryRow("SELECT COUNT(*) FROM session_log")
		if err == nil && len(row) == 1 {
			if n, isInt := row[0].(int64); isInt {
				d.add(true, "Trends DB", strconv.FormatInt(n, 10)+" sessions, last collected "+ucAge(st.ModTime()))
				return
			}
		}
	}
	d.add(false, "Trends DB", "exists but unreadable")
}

// ucAutocompact is _autocompact_pct_override_explanation (read-only).
func ucAutocompact(settings pyx.JsonObj) ucCheck {
	const key = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
	value, source := "", "process env"
	var raw any
	if v, set := os.LookupEnv(key); set {
		raw = v
	} else {
		env, _ := pyx.PtQGet(settings, "env", nil).(pyx.JsonObj)
		v, has := pyx.JsonObjGet(env, key)
		if !has || v == nil {
			return ucCheck{"OK", "Env vars", "no CLAUDE_AUTOCOMPACT_PCT_OVERRIDE override (not set; " +
				"documented: sets the used %% of the compact window at which " + // literal %% as Python prints it
				"auto-compaction runs, lower = earlier)"}
		}
		raw, source = v, "settings env"
	}
	value = pyx.PtQStr(raw)
	detail := key + "=" + value + " (" + source + ") is DOCUMENTED: " +
		"auto-compaction runs when this percentage of the compact window is " +
		"already USED, so a lower value compacts EARLIER; it cannot raise " +
		"the threshold. Kept as-is; Token Optimizer never edits it."
	pct, ok := platform.PyParseIntStr(pyx.StripSpace(value))
	if !ok {
		return ucCheck{"!!", "Env override", detail + " (value is not an integer 1-100)"}
	}
	if pct < 1 || pct > 100 {
		return ucCheck{"!!", "Env override", detail + " (outside the documented 1-100 range)"}
	}
	if pct <= 25 {
		p := strconv.FormatInt(pct, 10)
		detail += " NOTE: " + p + "% is very low -- sessions will compact at " + p + "% " +
			"of the compact window, very early. Raise it (or remove the " +
			"override) if compactions feel too frequent."
	}
	return ucCheck{"OK", "Env override", detail}
}

func ucBrokenSymlinks(dir string) (broken []string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name())); err != nil {
			broken = append(broken, e.Name())
		}
	}
	return broken
}

func (d *ucDoctor) pluginPaths() {
	skills, _ := pyx.PtQGet(d.x.Components(), "plugin_skills", nil).(pyx.JsonObj)
	dupes, _ := pyx.PtQGet(skills, "duplicate_skills", nil).(pyx.JsonObj)
	suspicious, _ := pyx.PtQGet(skills, "suspicious_paths", nil).([]any)
	switch {
	case len(dupes) > 0:
		extra := 0
		var names []string
		for _, kv := range dupes {
			list, _ := kv.V.([]any)
			extra += len(list) - 1
			names = append(names, kv.K)
		}
		d.add(false, "Duplicate plugin skills", strconv.Itoa(extra)+" extra copies ("+
			strings.Join(names[:min(3, len(names))], ", ")+"). Likely from worktrees. "+
			"Clean stale entries from ~/.claude/plugins/installed_plugins.json")
	case len(suspicious) > 0:
		var reasons []string
		for _, v := range suspicious {
			o, _ := v.(pyx.JsonObj)
			if r, _ := pyx.PtQGet(o, "reason", nil).(string); r != "" && !settingspkg.ContainsStr(reasons, r) {
				reasons = append(reasons, r)
			}
		}
		d.add(false, "Suspicious plugin paths", "plugins loaded from "+strings.Join(reasons, ", ")+" directories")
	default:
		d.add(true, "Plugin paths clean", "no duplicates or suspicious sources")
	}
}

func (d *ucDoctor) daemon() {
	ok, detail := func() (ok bool, detail string) {
		defer func() {
			if recover() != nil {
				ok, detail = true, "status unknown (probe failed)"
			}
		}()
		c := d.x.C
		if sessionstart.SsDmnMarkerPresent(c) {
			reason, has := sessionstart.SsDmnInstallFailedReason(c)
			if !has || reason == "" {
				reason = "reason unknown"
			}
			return false, "self-heal disabled by a permanent install failure (" + reason + ") " +
				"(fix: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon)"
		}
		if sessionstart.SsDmnSandboxed(c) {
			return true, "not managed from this process (HOME or data dir redirected: sandbox)"
		}
		if sessionstart.SsDmnResurrectionBlocked(c) {
			return true, "disabled by user (opt-out honored)"
		}
		if job := sessionstart.SsDmn2JobPointsElsewhere(c); job != "" {
			return false, "owned by another install: " + job + " (this install will not re-point it; run " +
				"`setup-daemon --uninstall` from that install, or set TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER=1)"
		}
		if sessionstart.SsDmnVerifyPort() {
			return true, "running at http://localhost:" + strconv.Itoa(sessionstart.SsDmn2Port) + "/token-optimizer"
		}
		if sessionstart.SsDmnServiceInstalled() {
			return false, "installed but not serving (fix: " + ledger.SsDmnMeasureCLI(c) + " setup-daemon)"
		}
		return true, "not installed (self-installs at SessionStart)"
	}()
	d.add(ok, "Dashboard daemon", detail)
}

// healRows is heal_report.doctor_rows: informational, never scored.
func (d *ucDoctor) healRows() {
	c := d.x.C
	ucOptional(func() {
		path := filepath.Join(settingspkg.SsHealDir(c), "heal_log.jsonl")
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			d.checks = append(d.checks, ucCheck{"OK", "Settings self-heal", "no heal history yet"})
			return
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var restores []pyx.JsonObj
		for _, line := range strings.Split(pyx.StripSpace(analytics.SsDmnUniversalNewlines(string(raw))), "\n") {
			if pyx.StripSpace(line) == "" {
				continue
			}
			v, err := pyx.JsonLoads(line)
			entry, isObj := v.(pyx.JsonObj)
			if err != nil || !isObj {
				return
			}
			if pyx.PtQGet(entry, "action", nil) == "restore" {
				restores = append(restores, entry)
			}
		}
		if len(restores) == 0 {
			d.checks = append(d.checks, ucCheck{"OK", "Settings self-heal", "no restores needed"})
			return
		}
		last := restores[len(restores)-1]
		line, _ := pyx.PtQGet(last, "notice", nil).(string)
		if line == "" {
			list, _ := pyx.PtQGet(last, "restored_keys", nil).([]any)
			var keys []string
			for _, k := range list {
				s, isStr := k.(string)
				if !isStr {
					return
				}
				keys = append(keys, s)
			}
			var ok bool
			if line, ok = settingspkg.SsHHealRestoreNotice(keys, nil); !ok {
				return
			}
		}
		at, _ := pyx.PtQGet(last, "timestamp", "?").(string)
		d.checks = append(d.checks, ucCheck{"OK", "Settings self-heal",
			strconv.Itoa(len(restores)) + " restore(s). Last: " + line + " at " + at[:min(19, len(at))]})
	})
	ucOptional(func() {
		for _, line := range mcHealLines(c) {
			if desc, found := strings.CutPrefix(line, "  - "); found {
				d.checks = append(d.checks, ucCheck{"WARN", "Hook left alone", desc})
			}
		}
	})
	ucOptional(d.qualitySilence)
}

// qualitySilence is quality_silence.rows (#377): why the status bar can show
// "Quality --" for good, named in one row. Read-only except for one probe file
// created and removed in the score folder; never scored. The hooks' Python
// check has no counterpart (no Python; quality_silence skips it on Windows).
func (d *ucDoctor) qualitySilence() {
	const row = "Quality score"
	e := d.x.C.Env
	settingsPath := filepath.Join(e.ClaudeDir, "settings.json")
	var reasons []string
	settings := quality.ReadSettingsJSON(e)
	if pyx.PtQGet(settings, "disableAllHooks", nil) == true {
		reasons = append(reasons, "disableAllHooks is on in "+settingsPath)
	}
	plugins, _ := pyx.PtQGet(settings, "enabledPlugins", nil).(pyx.JsonObj)
	for _, kv := range plugins {
		if kv.V == false && strings.HasPrefix(kv.K, "token-optimizer@") {
			reasons = append(reasons, "the plugin is switched off in "+settingsPath)
		}
	}
	folder := e.CacheDir
	if why := ucProbeFolder(folder); why != "" {
		reasons = append(reasons, "the score folder "+folder+" cannot be written ("+why+")")
	}
	if len(reasons) > 0 {
		d.checks = append(d.checks, ucCheck{"WARN", row, `the bar shows "--" because ` + strings.Join(reasons, "; ")})
		return
	}
	var newest time.Time
	matches, _ := filepath.Glob(filepath.Join(folder, "quality-cache-*.json"))
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.ModTime().After(newest) {
			newest = st.ModTime()
		}
	}
	if newest.IsZero() {
		d.checks = append(d.checks, ucCheck{"WARN", row, "no score has ever been written in " + folder +
			". Send one prompt, then run doctor again"})
		return
	}
	detail := "within the hour"
	if hours := int(max(0, time.Since(newest).Hours())); hours > 0 {
		detail = strconv.Itoa(hours) + "h ago"
	}
	d.checks = append(d.checks, ucCheck{"OK", row, "last written " + detail})
}

// ucProbeFolder is quality_silence._folder_reason: create the folder, then one
// temp file in it, removed at once. "" when that worked, else the OS reason.
func ucProbeFolder(folder string) string {
	why := func(err error) string {
		var en syscall.Errno
		if errors.As(err, &en) {
			return strings.TrimRight(en.Error(), ". \r\n")
		}
		return err.Error()
	}
	if err := os.MkdirAll(folder, 0o777); err != nil {
		return why(err)
	}
	f, err := os.CreateTemp(folder, ".doctor-*")
	if err != nil {
		return why(err)
	}
	name := f.Name()
	_ = f.Close()
	if err := os.Remove(name); err != nil {
		return why(err)
	}
	return ""
}
