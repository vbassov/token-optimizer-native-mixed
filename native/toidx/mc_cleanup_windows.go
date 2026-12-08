//go:build windows

package main

// mc_cleanup_windows.go: "plugin-cleanup", "keepwarm-scheduler" and the two
// block removals, "inject-routing --uninstall" and "setup-coach-injection
// --uninstall". Writing the blocks is av_inject_windows.go.

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// ---- managed blocks -----------------------------------------------------------

var mcBlankRuns = regexp.MustCompile(`\n{3,}`)

// mcFindBlock reads path: found with the text that is left once the section's
// block is cut out. It writes nothing and hands off where the removal could not
// be done.
func mcFindBlock(path, section string) (fresh string, found bool) {
	if !ptQExists(path) {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		ptQFail("instruction file that does not read")
	}
	re := regexp.MustCompile(`(?s)\n?<!-- TOKEN_OPTIMIZER:` + section + ` -->.*?<!-- /TOKEN_OPTIMIZER:` + section + ` -->\n?`)
	text := ssPyText(data)
	m := re.FindStringIndex(text)
	if m == nil {
		return "", false
	}
	if !utf8.Valid(data) {
		ptQFail("instruction file that is not UTF-8")
	}
	return mcBlankRuns.ReplaceAllString(text[:m[0]]+text[m[1]:], "\n\n"), true
}

// mcRemoveBlock is injection.remove_managed_block(path, section): true when removed.
func mcRemoveBlock(path, section string) bool {
	fresh, found := mcFindBlock(path, section)
	if !found {
		return false
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + "." + itoa64(int64(os.Getpid())) + ".tmp"
	if os.WriteFile(tmp, []byte(ptQCRLF(fresh)), 0o666) != nil || os.Rename(tmp, path) != nil {
		ptQFail("instruction file that does not write")
	}
	return true
}

// mcInstructionFiles is _managed_instruction_candidates().
func mcInstructionFiles(c *ssCtx) []string {
	if c.env.cwd == "" {
		ptQFail("current directory unknown")
	}
	return []string{filepath.Join(c.env.cwd, "CLAUDE.md"), filepath.Join(c.env.cwd, ".claude", "CLAUDE.md"),
		filepath.Join(c.env.claudeDir, "CLAUDE.md")}
}

// mcRemoveBlocks removes the section from every candidate file. All of them
// are read before the first write, so a hand-off leaves nothing half done.
// failed: a write failed after another file was already rewritten (too late to
// hand off), and the remaining files were left alone.
func mcRemoveBlocks(c *ssCtx, out *strings.Builder, section string) (failed bool) {
	paths := mcInstructionFiles(c)
	for _, path := range paths {
		mcFindBlock(path, section)
	}
	wrote := false
	for _, path := range paths {
		removed := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(ptQUnsure); !ok || !wrote {
						panic(r)
					}
					failed = true
				}
			}()
			removed = mcRemoveBlock(path, section)
		}()
		if failed {
			return
		}
		if removed {
			wrote = true
			out.WriteString("  Removed " + section + " block from " + path + "\n")
		}
	}
	return
}

func runInjectRouting(args []string) int {
	if !containsStr(args, "--uninstall") {
		return avInject("inject-routing", args)
	}
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		mcRemoveBlocks(c, out, "MODEL_ROUTING") // Python swallows a failure and records the removal
		injected, hasI := ssReadMarker(c.snap, ssRoutingInjected)
		_, hasR := ssReadMarker(c.snap, ssRoutingRemoved)
		if hasI && !hasR {
			ssRoutingAppendInterval(c.snap, pyObj{{"removed_at", ssRoutingToday()}}, &injected, nil)
		}
		ssWriteMarker(c.snap, ssRoutingRemoved, ssRoutingToday())
		out.WriteString("  Routing guidance uninstalled.\n")
		return 0
	})
}

func runSetupCoachInjection(args []string) int {
	if !containsStr(args, "--uninstall") {
		return avInject("setup-coach-injection", args)
	}
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		if mcRemoveBlocks(c, out, "COACH") {
			out.WriteString("  [Error] An instruction file could not be rewritten; run the command again.\n")
			return 1
		}
		out.WriteString("  Coach injection uninstalled.\n")
		return 0
	})
}

// ---- plugin-cleanup -----------------------------------------------------------

// mcInstallPaths is the installPath strings of installed_plugins.json for the
// plugins enabled accepts; nil when the file is missing or not JSON.
func mcInstallPaths(registry string, enabled func(key string) bool) []string {
	f := ptQReadJSON(registry, false)
	if f.state == ptQFileBadUTF8 {
		ptQFail("installed_plugins.json that does not decode")
	}
	if f.state != ptQFileOK {
		return nil
	}
	data, isObj := f.v.(pyObj)
	plugins, isPlugins := ptQGet(data, "plugins", pyObj{}).(pyObj)
	if !isObj || !isPlugins {
		ptQFail("installed_plugins.json of an unusual shape")
	}
	var out []string
	for _, kv := range plugins {
		installs, isList := kv.v.([]any)
		if !isList || !enabled(kv.k) {
			continue
		}
		for _, i := range installs {
			inst, isObj := i.(pyObj)
			if !isObj {
				ptQFail("plugin install that is not a dict")
			}
			raw := ptQGet(inst, "installPath", "")
			if !ptQTruthy(raw) {
				continue
			}
			s, isStr := raw.(string)
			if !isStr {
				ptQFail("installPath that is not a string")
			}
			out = append(out, s)
		}
	}
	return out
}

// mcSubdirs is the directories of dir, in WindowsPath order.
func mcSubdirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		ptQFail("directory that does not list")
	}
	var out []string
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name()); isDirFollow(p) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	return out
}

// mcDirsAt and mcAmongDirs compare folders by identity, which is what comparing
// Path.resolve() results decides, junctions, long and UNC paths included.
func mcDirsAt(paths []string) []os.FileInfo {
	var out []os.FileInfo
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			out = append(out, st)
		}
	}
	return out
}

func mcAmongDirs(path string, dirs []os.FileInfo) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	for _, d := range dirs {
		if os.SameFile(st, d) {
			return true
		}
	}
	return false
}

func runPluginCleanup(args []string) int {
	dry := containsStr(args, "--dry-run")
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		mcPluginCleanup(c, func(s string) { out.WriteString(s + "\n") }, dry)
		return 0
	})
}

func mcPluginCleanup(c *ssCtx, line func(string), dry bool) {
	registry := filepath.Join(c.env.claudeDir, "plugins", "installed_plugins.json")
	cache := filepath.Join(c.env.claudeDir, "plugins", "cache")
	all := func(string) bool { return true }

	active := mcDirsAt(mcInstallPaths(registry, all))
	stale, withSkills := 0, 0
	if ptQExists(cache) {
		for _, marketplace := range mcSubdirs(cache) {
			for _, plugin := range mcSubdirs(marketplace) {
				for _, version := range mcSubdirs(plugin) {
					if !mcAmongDirs(version, active) {
						stale++
						if isDirFollow(filepath.Join(version, "skills")) {
							withSkills++
						}
					}
				}
			}
		}
	}
	if stale > 0 {
		line("\n  Stale plugin cache: " + itoa64(int64(stale)) + " unreferenced dirs (" + itoa64(int64(withSkills)) + " with skills)")
		line("    These are NOT auto-deleted (Claude Code's loader may still use them).")
		line("    Review manually: ls ~/.claude/plugins/cache/")
	} else {
		line("\n  Stale plugin cache: clean")
	}

	// enabledPlugins limits the overlap check to active plugins.
	var enabled pyObj
	haveEnabled := false
	if ssIsRegular(ssSettingsPath(c)) {
		f := ptQReadJSON(ssSettingsPath(c), false)
		switch f.state {
		case ptQFileBadUTF8:
			ptQFail("settings.json that does not decode")
		case ptQFileOK:
			settings, isObj := f.v.(pyObj)
			if !isObj {
				ptQFail("settings.json that is not an object")
			}
			if v := ptQGet(settings, "enabledPlugins", nil); v != nil {
				o, isObj := v.(pyObj)
				if !isObj {
					ptQFail("enabledPlugins that is not an object")
				}
				enabled, haveEnabled = o, true
			}
		}
	}
	names := map[string]bool{}
	for _, p := range mcInstallPaths(registry, func(key string) bool {
		return !haveEnabled || ptQTruthy(ptQGet(enabled, key, false))
	}) {
		skills := filepath.Join(p, "skills")
		if !ptQExists(p) || !isDirFollow(skills) {
			continue
		}
		for _, item := range mcSubdirs(skills) {
			if ptQExists(filepath.Join(item, "SKILL.md")) {
				names[filepath.Base(item)] = true
			}
		}
	}

	skillsDir := filepath.Join(c.env.claudeDir, "skills")
	var overlaps []string
	if ptQExists(skillsDir) && len(names) > 0 {
		for _, item := range mcSubdirs(skillsDir) {
			name := filepath.Base(item)
			if !ptQExists(filepath.Join(item, "SKILL.md")) || !names[name] {
				continue
			}
			if st, err := os.Lstat(item); err == nil && st.Mode()&os.ModeSymlink != 0 {
				overlaps = append(overlaps, item)
				continue
			}
			entries, err := os.ReadDir(item)
			if err != nil {
				ptQFail("skill directory that does not list")
			}
			var extra []string
			for _, e := range entries {
				if n := e.Name(); n != "SKILL.md" && !strings.HasPrefix(n, ".") {
					extra = append(extra, n)
				}
			}
			if len(extra) == 0 {
				overlaps = append(overlaps, item)
				continue
			}
			sort.Slice(extra, func(i, j int) bool { return strings.ToUpper(extra[i]) < strings.ToUpper(extra[j]) })
			line("  [skip] " + name + ": local copy has extra files (" + strings.Join(extra[:min(3, len(extra))], ", ") + "), keeping it")
		}
	}

	backups := filepath.Join(c.env.claudeDir, "_backups")
	applied := 0
	if len(overlaps) == 0 {
		line("  Local/plugin overlaps: none")
	} else {
		line("  Local/plugin overlaps: " + itoa64(int64(len(overlaps))) + " skills loaded twice")
		archiveName := "skills-deduped-" + c.env.localNaive(time.Now()).Format("20060102")
		archive := filepath.Join(backups, archiveName)
		for _, item := range overlaps {
			name := filepath.Base(item)
			if dry {
				line("    [dry-run] would archive: " + name + " (exists as plugin + local)")
				continue
			}
			dest := filepath.Join(archive, name)
			err := os.MkdirAll(archive, 0o777)
			if err == nil && ptQExists(dest) {
				line("    [skip] " + name + ": already archived today")
				continue
			}
			if err == nil {
				err = mcArchiveSkill(item, dest)
			}
			if err != nil {
				line("    [error] " + name + ": " + err.Error())
				continue
			}
			line("    archived: " + name + " -> " + archiveName + "/")
			dmRecordSkillArchive(c, name, dest)
			applied++
		}
	}
	if applied > 0 {
		line("\n  " + itoa64(int64(applied)) + " fixes applied. Restart Claude Code to take effect.")
		line("  Restore archived skills from: " + backups + "/skills-deduped-*/")
	} else if !dry {
		line("\n  Everything clean. No duplicates found.")
	}
	line("")
}

// mcArchiveSkill moves a skill directory; a link is recorded and only the link removed.
func mcArchiveSkill(item, dest string) error {
	st, err := os.Lstat(item)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink == 0 {
		return os.Rename(item, dest)
	}
	target, err := os.Readlink(item)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dest, 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dest, dmSymlinkMarker), []byte(target), 0o666); err != nil {
		return err
	}
	return os.Remove(item)
}

// ---- keepwarm-scheduler -------------------------------------------------------

const (
	mcKwLabel  = "com.token-optimizer.keepwarm"
	mcKwMarker = ".keepwarm-scheduler-marker"
)

func runKeepwarmScheduler(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = avNoPort(mcPanicWhy(r)) // status only reads; uninstall hands off before removing
		}
	}()
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	say := func(s string) { _, _ = io.WriteString(ptTextStdout(os.Stdout), s+"\n") }
	if sub != "install" && sub != "uninstall" && sub != "status" {
		say("[Token Optimizer] usage: keepwarm-scheduler install|uninstall|status")
		return 1
	}
	e, ok := newColEnvLive(time.Now())
	if !ok {
		return avNoPort(mcEnvWhy())
	}
	home := pyHome()
	if home == "" {
		return avNoPort("a home directory that does not resolve")
	}
	kw := &dkModCtx{e: e, snap: e.SnapDir}
	plist := filepath.Join(home, "Library", "LaunchAgents", mcKwLabel+".plist")
	marker := filepath.Join(e.SnapDir, mcKwMarker)
	gate := func() string { // scheduler_gate: "" = allowed
		reason := kw.kwHeadlessDisabled()
		if reason == "" && kw.kwTripwireMode() == "off" {
			reason = "tripwire-off"
		}
		return reason
	}
	switch sub {
	case "install":
		if reason := gate(); reason != "" {
			say("[Token Optimizer] Keep-warm scheduler not installed: gate refused (" + reason +
				"). Check the kill switch, opt-out and tripwire.")
			return 1
		}
		say("[Token Optimizer] Keep-warm scheduler is unavailable on Windows; this is a " +
			"documented gap (Task Scheduler support is not yet implemented). Track parity in " +
			"the README platform table. The keepwarm-tick CLI still works if you " +
			"wire your own cron/timer to run it every minute.")
		return 1
	case "uninstall":
		c, ok := dmCLIContext("", "")
		if !ok {
			return avNoPort("no plugin root or snapshot directory found")
		}
		if ssDmnSandboxed(c) {
			say("[Token Optimizer] " + dmSchedulerRefusal)
			return 1
		}
		var removed []string
		if ptQExists(plist) && os.Remove(plist) == nil {
			removed = append(removed, plist)
		}
		if ptQExists(marker) {
			_ = os.Remove(marker)
			removed = append(removed, marker)
		}
		if len(removed) > 0 {
			say("[Token Optimizer] Keep-warm scheduler removed:\n  " + strings.Join(removed, "\n  "))
		} else {
			say("[Token Optimizer] Keep-warm scheduler not installed. Nothing to remove.")
		}
		return 0
	}
	hasMarker := mcKwReadDict(marker) != nil
	hasPlist := ptQExists(plist)
	reason := gate()
	status := pyObj{{"installed", hasPlist && hasMarker}, {"plist_path", plist}, {"label", mcKwLabel},
		{"plist_exists", hasPlist}, {"marker_exists", hasMarker},
		{"last_tick_ok", mcKwLastTickOK(e.SnapDir)}, {"last_tick_age", mcKwLastTickAge(e.SnapDir)},
		{"consent", kw.kwConsent()}, {"billing_mode", kw.kwBillingMode()}, {"gate_allowed", reason == ""}}
	if reason != "" {
		status = append(status, pyKV{"reason", reason})
	}
	say(pyDumps(status, true, false))
	return 0
}

// mcKwStamp is _keepwarm_read_tick_stamp() (nil: None): an OSError, text
// that is not UTF-8 and JSON that raises ValueError (a huge int included)
// are None; very deep JSON (RecursionError) hands off.
func mcKwStamp(snap string) pyObj {
	return mcKwReadDict(filepath.Join(snap, ".keepwarm-tick-stamp.json"))
}

// mcKwReadDict is json.loads(path.read_text(encoding="utf-8")) when it is a
// dict, with (OSError, JSONDecodeError, ValueError) read as None (nil).
func mcKwReadDict(path string) pyObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	v, jerr := colTSLoads(dkModUniversal(string(data)))
	if jerr == errPyJSONUnsure {
		ptQFail(filepath.Base(path) + " nested deeper than this port reads")
	}
	o, isObj := v.(pyObj)
	if jerr != nil || !isObj {
		return nil
	}
	if o == nil {
		o = pyObj{} // {} is a stamp (not None)
	}
	return o
}

// mcKwLastTickOK is _keepwarm_scheduler_last_tick_ok(): bool or nil.
func mcKwLastTickOK(snap string) any {
	if stamp := mcKwStamp(snap); stamp != nil {
		// int(stamp.get("errors", 0) or 0) == 0; TypeError / ValueError: True
		v := ptQGet(stamp, "errors", int64(0))
		if !ptQTruthy(v) {
			return true // 0 or 0.0 or "" ... (int(0) == 0)
		}
		switch x := v.(type) {
		case bool, int64:
			return false // truthy: a non-zero int
		case json.Number:
			if pyNumberIsInt(x) {
				return false // truthy: a non-zero int
			}
			f := pyFloatOf(x)
			switch {
			case math.IsNaN(f):
				return true // ValueError
			case math.IsInf(f, 0):
				ptQFail("a tick stamp errors of infinity (int() raises OverflowError)")
			}
			return math.Abs(f) < 1
		case float64:
			switch {
			case math.IsNaN(x):
				return true
			case math.IsInf(x, 0):
				ptQFail("a tick stamp errors of infinity (int() raises OverflowError)")
			}
			return math.Abs(x) < 1
		case string:
			n, valid, sure := pyIntStr(x)
			switch {
			case !sure && !ptQASCII(pyStrip(x)):
				ptQFail("a tick stamp errors str with non-ASCII characters (int() reads Unicode digits)")
			case !valid:
				return true // ValueError
			case !sure:
				return false // beyond int64: not 0
			}
			return n == 0
		}
		return true // a list or dict: TypeError
	}
	data, err := os.ReadFile(filepath.Join(snap, "keepwarm-tick.log"))
	if err != nil || len(data) == 0 {
		return nil
	}
	lines := strings.SplitAfter(ssPyText(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	tail := strings.Join(lines[max(0, len(lines)-20):], "")
	return !strings.Contains(tail, "Traceback (most recent call last)")
}

// mcKwLastTickAge is _keepwarm_scheduler_last_tick_age(): float or nil.
func mcKwLastTickAge(snap string) any {
	stamp := mcKwStamp(snap)
	if len(stamp) == 0 {
		return nil
	}
	v := ptQGet(stamp, "ts", int64(0))
	ts := 0.0
	if ptQTruthy(v) {
		f, state := pyFloatAny(v)
		if state != pyFloatOK {
			return nil // TypeError / ValueError: None
		}
		ts = f
	}
	age := float64(time.Now().UnixNano())/1e9 - ts
	if math.IsNaN(age) {
		return 0.0 // max(0.0, nan) keeps the first argument
	}
	return max(0.0, age)
}
