//go:build windows

package cmdmisc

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- managed blocks -----------------------------------------------------------

var mcBlankRuns = pyx.LazyRe(`\n{3,}`)

// mcFindBlock reads path: found with the text that is left once the section's
// block is cut out. It writes nothing and hands off where the removal could not
// be done.
func mcFindBlock(path, section string) (fresh string, found bool) {
	if !quality.PtQExists(path) {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		pyx.PtQFail("instruction file that does not read")
	}
	re := regexp.MustCompile(`(?s)\n?<!-- TOKEN_OPTIMIZER:` + section + ` -->.*?<!-- /TOKEN_OPTIMIZER:` + section + ` -->\n?`)
	text := analytics.SsPyText(data)
	m := re.FindStringIndex(text)
	if m == nil {
		return "", false
	}
	if !utf8.Valid(data) {
		pyx.PtQFail("instruction file that is not UTF-8")
	}
	return mcBlankRuns().ReplaceAllString(text[:m[0]]+text[m[1]:], "\n\n"), true
}

// McRemoveBlock is injection.remove_managed_block(path, section): true when removed.
func McRemoveBlock(path, section string) bool {
	fresh, found := mcFindBlock(path, section)
	if !found {
		return false
	}
	if platform.WriteStringAtomic(path, quality.PtQCRLF(fresh), 0o666) != nil {
		pyx.PtQFail("instruction file that does not write")
	}
	return true
}

// mcInstructionFiles is _managed_instruction_candidates().
func mcInstructionFiles(c *settings.SsCtx) []string {
	if c.Env.Cwd == "" {
		pyx.PtQFail("current directory unknown")
	}
	return []string{filepath.Join(c.Env.Cwd, "CLAUDE.md"), filepath.Join(c.Env.Cwd, ".claude", "CLAUDE.md"),
		filepath.Join(c.Env.ClaudeDir, "CLAUDE.md")}
}

// McRemoveBlocks removes the section from every candidate file. All of them
// are read before the first write, so a hand-off leaves nothing half done.
// failed: a write failed after another file was already rewritten (too late to
// hand off), and the remaining files were left alone.
func McRemoveBlocks(c *settings.SsCtx, out *strings.Builder, section string) (failed bool) {
	paths := mcInstructionFiles(c)
	for _, path := range paths {
		mcFindBlock(path, section)
	}
	wrote := false
	for _, path := range paths {
		var removed bool
		if !wrote {
			removed = McRemoveBlock(path, section) // a skip still hands off: nothing written yet
		} else if platform.CatchSkip(func() { removed = McRemoveBlock(path, section) }) != nil {
			return true
		}
		if removed {
			wrote = true
			out.WriteString("  Removed " + section + " block from " + path + "\n")
		}
	}
	return
}

func RunInjectRouting(args []string) int {
	if !settings.ContainsStr(args, "--uninstall") {
		return AvInject("inject-routing", args)
	}
	return mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		McRemoveBlocks(c, out, "MODEL_ROUTING") // Python swallows a failure and records the removal
		injected, hasI := analytics.SsReadMarker(c.Snap, sessionstart.SsRoutingInjected)
		_, hasR := analytics.SsReadMarker(c.Snap, sessionstart.SsRoutingRemoved)
		if hasI && !hasR {
			sessionstart.SsRoutingAppendInterval(c.Snap, pyx.JsonObj{{K: "removed_at", V: sessionstart.SsRoutingToday()}}, &injected, nil)
		}
		sessionstart.SsWriteMarker(c.Snap, sessionstart.SsRoutingRemoved, sessionstart.SsRoutingToday())
		out.WriteString("  Routing guidance uninstalled.\n")
		return 0
	})
}

func RunSetupCoachInjection(args []string) int {
	if !settings.ContainsStr(args, "--uninstall") {
		return AvInject("setup-coach-injection", args)
	}
	return mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		if McRemoveBlocks(c, out, "COACH") {
			out.WriteString("  [Error] An instruction file could not be rewritten; run the command again.\n")
			return 1
		}
		out.WriteString("  Coach injection uninstalled.\n")
		return 0
	})
}

// ---- plugin-cleanup -----------------------------------------------------------

// McInstallPaths is the installPath strings of installed_plugins.json for the
// plugins enabled accepts; nil when the file is missing or not JSON.
func McInstallPaths(registry string, enabled func(key string) bool) []string {
	f := platform.PtQReadJSON(registry, false)
	if f.State == platform.JsonFileBadUTF8 {
		pyx.PtQFail("installed_plugins.json that does not decode")
	}
	if f.State != platform.JsonFileOK {
		return nil
	}
	data, isObj := f.V.(pyx.JsonObj)
	plugins, isPlugins := pyx.PtQGet(data, "plugins", pyx.JsonObj{}).(pyx.JsonObj)
	if !isObj || !isPlugins {
		pyx.PtQFail("installed_plugins.json of an unusual shape")
	}
	var out []string
	for _, kv := range plugins {
		installs, isList := kv.V.([]any)
		if !isList || !enabled(kv.K) {
			continue
		}
		for _, i := range installs {
			inst, isObj := i.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("plugin install that is not a dict")
			}
			raw := pyx.PtQGet(inst, "installPath", "")
			if !pyx.PtQTruthy(raw) {
				continue
			}
			s, isStr := raw.(string)
			if !isStr {
				pyx.PtQFail("installPath that is not a string")
			}
			out = append(out, s)
		}
	}
	return out
}

// McSubdirs is the directories of dir, in WindowsPath order.
func McSubdirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		pyx.PtQFail("directory that does not list")
	}
	var out []string
	for _, e := range entries {
		if p := filepath.Join(dir, e.Name()); platform.IsDirFollow(p) {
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

func RunPluginCleanup(args []string) int {
	dry := settings.ContainsStr(args, "--dry-run")
	return mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		mcPluginCleanup(c, func(s string) { out.WriteString(s + "\n") }, dry)
		return 0
	})
}

func mcPluginCleanup(c *settings.SsCtx, line func(string), dry bool) {
	registry := filepath.Join(c.Env.ClaudeDir, "plugins", "installed_plugins.json")
	cache := filepath.Join(c.Env.ClaudeDir, "plugins", "cache")
	all := func(string) bool { return true }

	active := mcDirsAt(McInstallPaths(registry, all))
	stale, withSkills := 0, 0
	if quality.PtQExists(cache) {
		for _, marketplace := range McSubdirs(cache) {
			for _, plugin := range McSubdirs(marketplace) {
				for _, version := range McSubdirs(plugin) {
					if !mcAmongDirs(version, active) {
						stale++
						if platform.IsDirFollow(filepath.Join(version, "skills")) {
							withSkills++
						}
					}
				}
			}
		}
	}
	if stale > 0 {
		line("\n  Stale plugin cache: " + pyx.Itoa64(int64(stale)) + " unreferenced dirs (" + pyx.Itoa64(int64(withSkills)) + " with skills)")
		line("    These are NOT auto-deleted (Claude Code's loader may still use them).")
		line("    Review manually: ls ~/.claude/plugins/cache/")
	} else {
		line("\n  Stale plugin cache: clean")
	}

	// enabledPlugins limits the overlap check to active plugins.
	var enabled pyx.JsonObj
	haveEnabled := false
	if settings.SsIsRegular(settings.SsSettingsPath(c)) {
		f := platform.PtQReadJSON(settings.SsSettingsPath(c), false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			pyx.PtQFail("settings.json that does not decode")
		case platform.JsonFileOK:
			settings, isObj := f.V.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("settings.json that is not an object")
			}
			if v := pyx.PtQGet(settings, "enabledPlugins", nil); v != nil {
				o, isObj := v.(pyx.JsonObj)
				if !isObj {
					pyx.PtQFail("enabledPlugins that is not an object")
				}
				enabled, haveEnabled = o, true
			}
		}
	}
	names := map[string]bool{}
	for _, p := range McInstallPaths(registry, func(key string) bool {
		return !haveEnabled || pyx.PtQTruthy(pyx.PtQGet(enabled, key, false))
	}) {
		skills := filepath.Join(p, "skills")
		if !quality.PtQExists(p) || !platform.IsDirFollow(skills) {
			continue
		}
		for _, item := range McSubdirs(skills) {
			if quality.PtQExists(filepath.Join(item, "SKILL.md")) {
				names[filepath.Base(item)] = true
			}
		}
	}

	skillsDir := filepath.Join(c.Env.ClaudeDir, "skills")
	var overlaps []string
	if quality.PtQExists(skillsDir) && len(names) > 0 {
		for _, item := range McSubdirs(skillsDir) {
			name := filepath.Base(item)
			if !quality.PtQExists(filepath.Join(item, "SKILL.md")) || !names[name] {
				continue
			}
			if st, err := os.Lstat(item); err == nil && st.Mode()&os.ModeSymlink != 0 {
				overlaps = append(overlaps, item)
				continue
			}
			entries, err := os.ReadDir(item)
			if err != nil {
				pyx.PtQFail("skill directory that does not list")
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

	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	applied := 0
	if len(overlaps) == 0 {
		line("  Local/plugin overlaps: none")
	} else {
		line("  Local/plugin overlaps: " + pyx.Itoa64(int64(len(overlaps))) + " skills loaded twice")
		archiveName := "skills-deduped-" + quality.LocalNaive(c.Env, time.Now()).Format("20060102")
		archive := filepath.Join(backups, archiveName)
		for _, item := range overlaps {
			name := filepath.Base(item)
			if dry {
				line("    [dry-run] would archive: " + name + " (exists as plugin + local)")
				continue
			}
			dest := filepath.Join(archive, name)
			err := os.MkdirAll(archive, 0o777)
			if err == nil && quality.PtQExists(dest) {
				line("    [skip] " + name + ": already archived today")
				continue
			}
			if err == nil {
				err = McArchiveSkill(item, dest)
			}
			if err != nil {
				line("    [error] " + name + ": " + err.Error())
				continue
			}
			line("    archived: " + name + " -> " + archiveName + "/")
			DmRecordSkillArchive(c, name, dest)
			applied++
		}
	}
	if applied > 0 {
		line("\n  " + pyx.Itoa64(int64(applied)) + " fixes applied. Restart Claude Code to take effect.")
		line("  Restore archived skills from: " + backups + "/skills-deduped-*/")
	} else if !dry {
		line("\n  Everything clean. No duplicates found.")
	}
	line("")
}

// McArchiveSkill moves a skill directory; a link is recorded and only the link removed.
func McArchiveSkill(item, dest string) error {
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
	if err := os.WriteFile(filepath.Join(dest, analytics.DmSymlinkMarker), []byte(target), 0o666); err != nil {
		return err
	}
	return os.Remove(item)
}

// ---- keepwarm-scheduler -------------------------------------------------------

const (
	McKwLabel  = "com.token-optimizer.keepwarm"
	McKwMarker = ".keepwarm-scheduler-marker"
)

func RunKeepwarmScheduler(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = keepwarm.AvNoPort(keepwarm.McPanicWhy(r)) // status only reads; uninstall hands off before removing
		}
	}()
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	say := func(s string) { _, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), s+"\n") }
	if sub != "install" && sub != "uninstall" && sub != "status" {
		say("[Token Optimizer] usage: keepwarm-scheduler install|uninstall|status")
		return 1
	}
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		return keepwarm.AvNoPort(keepwarm.McEnvWhy())
	}
	home, _ := platform.UserHome()
	if home == "" {
		return keepwarm.AvNoPort("a home directory that does not resolve")
	}
	kw := &keepwarm.DkModCtx{E: e, Snap: e.SnapDir}
	plist := filepath.Join(home, "Library", "LaunchAgents", McKwLabel+".plist")
	marker := filepath.Join(e.SnapDir, McKwMarker)
	gate := func() string { // scheduler_gate: "" = allowed
		reason := kw.KwHeadlessDisabled()
		if reason == "" && kw.KwTripwireMode() == "off" {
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
		c, ok := keepwarm.DmCLIContext("")
		if !ok {
			return keepwarm.AvNoPort("no plugin root or snapshot directory found")
		}
		if sessionstart.SsDmnSandboxed(c) {
			say("[Token Optimizer] " + DmSchedulerRefusal)
			return 1
		}
		var removed []string
		if quality.PtQExists(plist) && os.Remove(plist) == nil {
			removed = append(removed, plist)
		}
		if quality.PtQExists(marker) {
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
	hasPlist := quality.PtQExists(plist)
	reason := gate()
	status := pyx.JsonObj{{K: "installed", V: hasPlist && hasMarker}, {K: "plist_path", V: plist}, {K: "label", V: McKwLabel},
		{K: "plist_exists", V: hasPlist}, {K: "marker_exists", V: hasMarker},
		{K: "last_tick_ok", V: McKwLastTickOK(e.SnapDir)}, {K: "last_tick_age", V: McKwLastTickAge(e.SnapDir)},
		{K: "consent", V: kw.KwConsent()}, {K: "billing_mode", V: kw.KwBillingMode()}, {K: "gate_allowed", V: reason == ""}}
	if reason != "" {
		status = append(status, pyx.JsonKV{K: "reason", V: reason})
	}
	say(pyx.JsonDumps(status, true, false))
	return 0
}

// mcKwStamp is _keepwarm_read_tick_stamp() (nil: None): an OSError, text
// that is not UTF-8 and JSON that raises ValueError (a huge int included)
// are None; very deep JSON (RecursionError) hands off.
func mcKwStamp(snap string) pyx.JsonObj {
	return mcKwReadDict(filepath.Join(snap, ".keepwarm-tick-stamp.json"))
}

// mcKwReadDict is json.loads(path.read_text(encoding="utf-8")) when it is a
// dict, with (OSError, JSONDecodeError, ValueError) read as None (nil).
func mcKwReadDict(path string) pyx.JsonObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	v, jerr := quality.ColTSLoads(keepwarm.DkModUniversal(string(data)))
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail(filepath.Base(path) + " nested deeper than this port reads")
	}
	o, isObj := v.(pyx.JsonObj)
	if jerr != nil || !isObj {
		return nil
	}
	if o == nil {
		o = pyx.JsonObj{} // {} is a stamp (not None)
	}
	return o
}

// McKwLastTickOK is _keepwarm_scheduler_last_tick_ok(): bool or nil.
func McKwLastTickOK(snap string) any {
	if stamp := mcKwStamp(snap); stamp != nil {
		// int(stamp.get("errors", 0) or 0) == 0; TypeError / ValueError: True
		v := pyx.PtQGet(stamp, "errors", int64(0))
		if !pyx.PtQTruthy(v) {
			return true // 0 or 0.0 or "" ... (int(0) == 0)
		}
		switch x := v.(type) {
		case bool, int64:
			return false // truthy: a non-zero int
		case json.Number:
			if pyx.NumberIsInt(x) {
				return false // truthy: a non-zero int
			}
			f := pyx.FloatOf(x)
			switch {
			case math.IsNaN(f):
				return true // ValueError
			case math.IsInf(f, 0):
				pyx.PtQFail("a tick stamp errors of infinity (int() raises OverflowError)")
			}
			return math.Abs(f) < 1
		case float64:
			switch {
			case math.IsNaN(x):
				return true
			case math.IsInf(x, 0):
				pyx.PtQFail("a tick stamp errors of infinity (int() raises OverflowError)")
			}
			return math.Abs(x) < 1
		case string:
			n, valid, sure := pyx.IntStr(x)
			switch {
			case !sure && !pyx.PtQASCII(pyx.StripSpace(x)):
				pyx.PtQFail("a tick stamp errors str with non-ASCII characters (int() reads Unicode digits)")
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
	lines := strings.SplitAfter(analytics.SsPyText(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	tail := strings.Join(lines[max(0, len(lines)-20):], "")
	return !strings.Contains(tail, "Traceback (most recent call last)")
}

// McKwLastTickAge is _keepwarm_scheduler_last_tick_age(): float or nil.
func McKwLastTickAge(snap string) any {
	stamp := mcKwStamp(snap)
	if len(stamp) == 0 {
		return nil
	}
	v := pyx.PtQGet(stamp, "ts", int64(0))
	ts := 0.0
	if pyx.PtQTruthy(v) {
		f, state := pyx.FloatAny(v)
		if state != pyx.FloatOK {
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
