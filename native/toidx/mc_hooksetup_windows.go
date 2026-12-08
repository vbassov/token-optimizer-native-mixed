//go:build windows

package main

// mc_hooksetup_windows.go: "check-hook", "setup-hook" and
// "setup-smart-compact". Ownership (owned_hooks) and provenance are the
// SessionStart heal ports.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	mcStartRunnerRe = mustPy(`(?:^|[\s"'/\\])sessionstart_runner\.py(?:$|[\s"';])`, 0)
	mcStopRunnerRe  = mustPy(`(?:^|[\s"'/\\])stop_runner\.py(?:$|[\s"';])`, 0)
)

// mcCompactionRunner is _is_compaction_runner(cmd, event).
func mcCompactionRunner(cmd, event string) bool {
	switch event {
	case "SessionStart":
		return pySearch(mcStartRunnerRe, cmd) != nil
	case "Stop", "SessionEnd":
		return pySearch(mcStopRunnerRe, cmd) != nil
	}
	return false
}

// mcHookEntries is owned_hooks._entries(groups): (group, hook) for every dict.
func mcHookEntries(groups any, visit func(group, hook pyObj)) {
	list, _ := groups.([]any)
	for _, g := range list {
		group, isObj := g.(pyObj)
		if !isObj {
			continue
		}
		hooks, _ := ptQGet(group, "hooks", nil).([]any)
		for _, h := range hooks {
			if hook, ok := h.(pyObj); ok {
				visit(group, hook)
			}
		}
	}
}

// mcOwnSessionEnd is session_end_view: our own SessionEnd hooks.
func mcOwnSessionEnd(c *ssCtx, settings any) []pyObj {
	o, _ := settings.(pyObj)
	hooks, _ := ptQGet(o, "hooks", nil).(pyObj)
	owner := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
	var mine []pyObj
	mcHookEntries(ptQGet(hooks, "SessionEnd", nil), func(group, hook pyObj) {
		if owner.owns("SessionEnd", group, hook) {
			mine = append(mine, hook)
		}
	})
	return mine
}

func mcSessionEndCommand(cmd string) bool {
	return pySearch(ssSessionEndCmdRe, cmd) != nil || mcCompactionRunner(cmd, "SessionEnd")
}

// mcRegularSettings reads settings.json (utf-8-sig); missing, unreadable or
// not a regular file is (nil, false).
func mcRegularSettings(c *ssCtx) (any, bool) {
	if !ssIsRegular(ssSettingsPath(c)) {
		return nil, false
	}
	f := ptQReadJSON(ssSettingsPath(c), true)
	if f.state != ptQFileOK {
		return nil, false
	}
	return f.v, true
}

// mcHookInstalled is _is_hook_installed(settings); a plugin hooks.json on
// which Python raises hands off (the doctor's use).
func mcHookInstalled(c *ssCtx, settings any) bool {
	found, raise := mcHookInstalledRaise(c, settings)
	if raise != "" {
		ptQFail(raise)
	}
	return found
}

// mcHookInstalledCLI is mcHookInstalled for check-hook and setup-hook, where
// Python's exception is a traceback: a clear error, exit 1.
func mcHookInstalledCLI(c *ssCtx, settings any) bool {
	found, raise := mcHookInstalledRaise(c, settings)
	if raise != "" {
		mcFail(raise)
	}
	return found
}

// mcHookInstalledRaise is _is_hook_installed(settings): raise names what
// Python raises on (it stops at the first plugin hooks.json that has the hook).
func mcHookInstalledRaise(c *ssCtx, settings any) (bool, string) {
	for _, hook := range mcOwnSessionEnd(c, settings) {
		if cmd, ok := ptQGet(hook, "command", "").(string); ok && mcSessionEndCommand(cmd) {
			return true, ""
		}
	}
	cache := filepath.Join(c.env.claudeDir, "plugins", "cache")
	if !ptQExists(cache) {
		return false, ""
	}
	for _, path := range ssQBarGlobPluginHooks(cache) {
		f := ptQReadJSON(path, false)
		if f.state == ptQFileBadUTF8 {
			return false, "a plugin hooks.json is not UTF-8: " + path // UnicodeDecodeError is not caught
		}
		if f.state != ptQFileOK {
			continue
		}
		d, isObj := f.v.(pyObj)
		hooks, isHooks := ptQGet(d, "hooks", pyObj{}).(pyObj)
		if !isObj || !isHooks {
			return false, "a plugin hooks.json is not a JSON object with a \"hooks\" object: " + path // .get raises AttributeError
		}
		found := false
		mcHookEntries(ptQGet(hooks, "SessionEnd", nil), func(_, hook pyObj) {
			if cmd, ok := ptQGet(hook, "command", "").(string); ok && mcSessionEndCommand(cmd) {
				found = true
			}
		})
		if found {
			return true, ""
		}
	}
	return false, ""
}

// mcHookCurrent is _is_hook_current(settings).
func mcHookCurrent(c *ssCtx, settings any) bool {
	for _, hook := range mcOwnSessionEnd(c, settings) {
		cmd, ok := ptQGet(hook, "command", "").(string)
		if !ok {
			continue
		}
		if ssHHealIsCollectFossil(cmd) {
			return false
		}
		if ssHHealIsFlush(cmd) {
			return !mcNulRedirectRe(cmd)
		}
	}
	return false
}

var mcNulRe = mustPy(`>\s*NUL\b`, 0)

func mcNulRedirectRe(cmd string) bool { return pySearch(mcNulRe, cmd) != nil }

func runCheckHook([]string) int {
	return mcWithContext(func(c *ssCtx, _ *strings.Builder) int {
		if ssIsRegular(ssSettingsPath(c)) && ptQReadJSON(ssSettingsPath(c), true).state == ptQFileBadUTF8 {
			mcFail("settings.json is not UTF-8") // UnicodeDecodeError is not caught: a traceback
		}
		settings, _ := mcRegularSettings(c)
		if mcHookInstalledCLI(c, settings) {
			return 0
		}
		return 1
	})
}

// mcBackupSettings is the copy2 into CLAUDE_DIR/_backups/token-optimizer.
func mcBackupSettings(c *ssCtx, prefix string) (string, bool) {
	dir := filepath.Join(c.env.claudeDir, "_backups", "token-optimizer")
	if os.MkdirAll(dir, 0o777) != nil {
		return "", false
	}
	dest := filepath.Join(dir, "settings.json."+prefix+"-"+c.env.localNaive(time.Now()).Format("20060102-150405"))
	path := ssSettingsPath(c)
	if !ptQExists(path) {
		return dest, true
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil || os.WriteFile(dest, data, 0o666) != nil {
		return "", false
	}
	_ = os.Chtimes(dest, st.ModTime(), st.ModTime())
	return dest, true
}

// ---- setup-hook ---------------------------------------------------------------

func runSetupHook(args []string) int {
	dry := containsStr(args, "--dry-run")
	uninstall := containsStr(args, "--uninstall")
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		code := mcSetupHook(c, out, dry, uninstall)
		mcFlushWarnings(c)
		return code
	})
}

func mcSetupHook(c *ssCtx, out *strings.Builder, dry, uninstall bool) int {
	line := func(s string) { out.WriteString(s + "\n") }
	path := ssSettingsPath(c)
	settings := pyObj{}
	if ptQExists(path) {
		if !ssIsRegular(path) {
			line("[Error] Could not read " + path + ": it is not a regular file.")
			return 1
		}
		f := ptQReadJSON(path, true)
		switch f.state {
		case ptQFileBadUTF8:
			mcFail("settings.json is not UTF-8") // UnicodeDecodeError is not caught: a traceback
		case ptQFileOK:
		default:
			// Python prints the JSONDecodeError / OSError text, not reproduced.
			ptQFail("a settings.json that does not read or decode (Python prints the exception text)")
		}
		o, isObj := f.v.(pyObj)
		if !isObj {
			ptQFail("a settings.json that is not a JSON object")
		}
		settings = o
	}
	ssSettingsState.snapshot = nil // setup_hook reads without recording a snapshot

	if uninstall {
		mine := ssObjCopy(settings)
		removed := 0
		if hooks, isObj := ptQGet(settings, "hooks", nil).(pyObj); isObj {
			owner := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
			kept, dropped, _ := ssHHealMapGroups(hooks, "SessionEnd", func(group, hook pyObj) (any, bool, bool) {
				cmd, ok := ptQGet(hook, "command", "").(string)
				drop := ok && pySearch(ssSessionEndCmdRe, cmd) != nil && owner.owns("SessionEnd", group, hook)
				return hook, !drop, false
			})
			removed = dropped
			mine = pyObjSet(mine, "hooks", kept)
		}
		n := itoa64(int64(removed))
		if dry {
			line("\n  [Dry run] Would remove " + n + " Token Optimizer SessionEnd hook(s) from " + path)
			line("  Run without --dry-run to apply.\n")
			return 0
		}
		if removed == 0 {
			line("[Token Optimizer] No Token Optimizer SessionEnd hook found in settings.json. Nothing to remove.")
			return 0
		}
		backup, ok := mcBackupSettings(c, "pre-hook-uninstall")
		if !ok {
			mcFail("could not back up settings.json") // mkdir / copy2 raise: a traceback
		}
		if !ssWriteSettingsUser(c, mine) {
			c.Warn("[Error] settings.json write was refused; no SessionEnd hooks were removed.\n")
			return 0
		}
		line("[Token Optimizer] Removed " + n + " Token Optimizer SessionEnd hook(s) from settings.json.")
		line("  Backup: " + backup)
		line("  Other hooks (yours and other tools') were left intact.")
		return 0
	}

	installed := mcHookInstalledCLI(c, settings)
	current := mcHookCurrent(c, settings)
	if ssIsRunningFromPluginCache(c) || ssIsPluginInstalled(c) {
		if installed {
			line("[Token Optimizer] SessionEnd hook active via plugin hooks.json. Nothing to do.")
		} else {
			line("[Token Optimizer] Running as plugin. SessionEnd hook managed by hooks.json.")
		}
		return 0
	}
	if installed && current {
		line("[Token Optimizer] SessionEnd hook already installed and up to date. Nothing to do.")
		return 0
	}

	before := ssQBarContextsOf(settings)
	command := ssHHealHookCommand(c)
	newHook := pyObj{{"type", "command"}, {"command", command}, {"async", true}}
	mine := ssDeepCopy(settings).(pyObj)
	hooks := pyObj{}
	if v, has := pyObjGet(mine, "hooks"); has {
		h, isObj := v.(pyObj)
		if !isObj {
			ptQFail("hooks that is not a dict")
		}
		hooks = h
	}

	upgrading := false
	if installed && !current { // replace_session_end_fossil
		owner := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
		groups, _ := ptQGet(hooks, "SessionEnd", nil).([]any)
		for _, g := range groups {
			group, _ := g.(pyObj)
			entries, _ := ptQGet(group, "hooks", nil).([]any)
			for i, h := range entries {
				hook, isObj := h.(pyObj)
				if isObj && ssHHealIsCollectFossil(ptQGet(hook, "command", "")) && owner.owns("SessionEnd", group, hook) {
					entries[i] = newHook
					upgrading = true
					break
				}
			}
		}
	}
	if !upgrading {
		fresh := []any{pyObj{{"hooks", []any{newHook}}}}
		v, has := pyObjGet(hooks, "SessionEnd")
		list, isList := v.([]any)
		switch {
		case !has || !isList || len(list) == 0:
			hooks = pyObjSet(hooks, "SessionEnd", fresh)
		default:
			first, isObj := list[0].(pyObj)
			if !isObj {
				hooks = pyObjSet(hooks, "SessionEnd", append(list, fresh[0]))
				break
			}
			entries := []any{}
			if v, has := pyObjGet(first, "hooks"); has {
				l, ok := v.([]any)
				if !ok {
					ptQFail("SessionEnd hooks that are not a list")
				}
				entries = l
			}
			list[0] = pyObjSet(first, "hooks", append(entries, newHook))
		}
	}
	mine = pyObjSet(mine, "hooks", hooks)
	dashboard := filepath.Join(c.snap, "dashboard.html")

	if dry {
		action := "install"
		if upgrading {
			action = "upgrade"
		}
		line("[Token Optimizer] Dry run. Would " + action + " a SessionEnd hook.\n")
		line("  What it does:")
		line("    When you close a Claude Code session, it automatically:")
		line("    1. Saves your session stats (skills used, tokens, model mix)")
		line("    2. Refreshes your dashboard with the latest data\n")
		line("  Where data is stored:")
		line("    " + filepath.Join(c.snap, "trends.db"))
		line("    " + dashboard + "\n")
		line("  JSON that would be added to settings.json:")
		line(pyDumpsIndent(ptQGet(hooks, "SessionEnd", []any{}), true))
		line("\n  No changes written.")
		return 0
	}

	rec := ssQBarPlanRecord(c, before, mine, command)
	rec.source = "setup_hook"
	backup, ok := mcBackupSettings(c, "pre-hook")
	if !ok {
		mcFail("could not back up settings.json") // mkdir / copy2 raise: a traceback
	}
	if !ssWriteSettingsUser(c, mine) {
		c.Warn("[Error] settings.json write was refused; SessionEnd hook was not installed.\n")
		return 0
	}
	mcPastWrite(func() { ssQBarRecordWritten(c, rec) })
	action := "installed"
	if upgrading {
		action = "upgraded"
	}
	line("[Token Optimizer] SessionEnd hook " + action + ".")
	line("  Backup: " + backup)
	line("  Hook collects data + regenerates dashboard after each session.")
	line("  Dashboard: " + dashboard)
	return 0
}

// ---- setup-smart-compact --------------------------------------------------------

var mcCompactEvents = []string{"PreCompact", "SessionStart", "Stop", "SessionEnd"}

// mcCompactShapes is owned_hooks.COMPACT_SHAPES.
func mcCompactShapes() []func(py, mp string) string {
	var out []func(py, mp string) string
	for _, sub := range []string{"compact-capture --trigger auto", "compact-restore",
		"compact-restore --new-session-only", "compact-capture --trigger stop", "compact-capture --trigger end"} {
		out = append(out,
			func(_, mp string) string { return "python3 '" + mp + "' " + sub },
			func(_, mp string) string { return "[ -r '" + mp + "' ] || exit 0; python3 '" + mp + "' " + sub },
			func(py, mp string) string {
				m := ssHHealSh(mp)
				return "[ -r " + m + " ] || exit 0; " + ssHHealSh(py) + " " + m + " " + sub
			})
	}
	return out
}

// mcCompactStatus is _is_smart_compact_installed(settings), in mcCompactEvents order.
func mcCompactStatus(c *ssCtx, settings pyObj) []bool {
	all := map[string][]any{}
	add := func(v any) {
		hooks, isObj := v.(pyObj)
		if !isObj {
			ptQFail("hooks that is not a dict")
		}
		for _, kv := range hooks {
			if !containsStr(mcCompactEvents, kv.k) {
				continue
			}
			list, isList := kv.v.([]any)
			if !isList {
				ptQFail("hook event that is not a list")
			}
			all[kv.k] = append(all[kv.k], list...)
		}
	}
	add(ptQGet(settings, "hooks", pyObj{}))
	if cache := filepath.Join(c.env.claudeDir, "plugins", "cache"); ptQExists(cache) {
		for _, path := range ssQBarGlobPluginHooks(cache) {
			f := ptQReadJSON(path, false)
			if f.state == ptQFileBadUTF8 {
				ptQFail("plugin hooks.json that does not decode")
			}
			if f.state != ptQFileOK {
				continue
			}
			d, isObj := f.v.(pyObj)
			if !isObj {
				ptQFail("plugin hooks.json that is not a dict")
			}
			add(ptQGet(d, "hooks", pyObj{}))
		}
	}
	status := make([]bool, len(mcCompactEvents))
	for i, event := range mcCompactEvents {
		for _, g := range all[event] {
			group, isObj := g.(pyObj)
			hooks, isList := ptQGet(group, "hooks", []any{}).([]any)
			if !isObj || !isList {
				ptQFail("hook group of an unusual shape")
			}
			for _, h := range hooks {
				hook, isObj := h.(pyObj)
				if !isObj {
					ptQFail("hook entry that is not a dict")
				}
				cmd, ok := ptQGet(hook, "command", "").(string)
				if !ok {
					continue
				}
				if mcCompactionRunner(cmd, event) || mcIsToidxCompact(c.plan.root, cmd) || strings.Contains(cmd, "measure.py") &&
					(strings.Contains(cmd, "compact-capture") || strings.Contains(cmd, "compact-restore") ||
						event == "SessionEnd" && (strings.Contains(cmd, "session-end-flush") || strings.Contains(cmd, "collect"))) {
					status[i] = true
					break
				}
			}
		}
	}
	return status
}

// mcCompactCommands is _smart_compact_hook_commands(), in mcCompactEvents order.
// Once measure.py is gone the hooks run the toidx binary and need no Python.
func mcCompactCommands(c *ssCtx) []string {
	if rpScriptGone(c.plan.root, "measure.py") {
		return mcToidxCompactCommands(c.plan.root)
	}
	py, mp := ssQBarPythonAndScript(c, ssQBarMeasurePyPath(c))
	head := "[ -r " + mp + " ] || exit 0; " + py + " " + mp + " "
	return []string{head + "compact-capture --trigger auto", head + "compact-restore",
		head + "compact-capture --trigger stop", head + "compact-capture --trigger end"}
}

// mcToidxCompactCommands is the same four hooks run by the toidx binary.
func mcToidxCompactCommands(root string) []string {
	bin := ssHHealSh(rpToidxPath(root))
	head := "[ -r " + bin + " ] || exit 0; " + bin + " "
	return []string{head + "compact-capture --trigger auto", head + "compact-restore",
		head + "compact-capture --trigger stop", head + "compact-capture --trigger end"}
}

// mcIsToidxCompact reports a hook command exactly as this install wrote it,
// under the binary's current or former name (toidx). Only script installs
// write these lines, so the folder is the same before and after the rename.
func mcIsToidxCompact(root, cmd string) bool {
	cmd = strings.TrimSuffix(cmd, " --new-session-only")
	cmd = strings.ReplaceAll(cmd, "/native/bin/toidx.exe", "/native/bin/tokopt.exe")
	return containsStr(mcToidxCompactCommands(root), cmd)
}

func runSetupSmartCompact(args []string) int {
	dry := containsStr(args, "--dry-run")
	uninstall := containsStr(args, "--uninstall")
	status := containsStr(args, "--status")
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		code := mcSmartCompact(c, out, dry, uninstall, status)
		mcFlushWarnings(c)
		return code
	})
}

func mcSmartCompact(c *ssCtx, out *strings.Builder, dry, uninstall, statusOnly bool) int {
	line := func(s string) { out.WriteString(s + "\n") }
	path := ssSettingsPath(c)
	var settings pyObj
	if statusOnly {
		v, _ := ssReadSettingsChecked(c)
		settings, _ = v.(pyObj)
	} else {
		var ok bool
		if settings, ok = mcSettingsForWrite(c); !ok {
			c.Warn("[Token Optimizer] settings.json is unreadable or malformed; refusing to modify smart compaction hooks.\n")
			return 0
		}
	}
	current := mcCompactStatus(c, settings)

	if statusOnly {
		line("\n  Smart Compaction Hook Status")
		line("  " + strings.Repeat("=", 40))
		var missing []string
		for i, event := range mcCompactEvents {
			word := "installed"
			if !current[i] {
				word = "not installed"
				missing = append(missing, event)
			}
			line("    " + mcPadRight(event, 15) + " " + word)
		}
		if len(missing) == 0 {
			line("\n  All hooks installed. Smart Compaction is active.")
		} else {
			line("\n  Missing: " + strings.Join(missing, ", "))
			line(mcHint(c, "  Run: python3 measure.py setup-smart-compact"))
		}
		line("")
		return 0
	}

	if uninstall {
		mcSmartCompactRemove(c, line, settings, dry)
		return 0
	}

	if ssIsRunningFromPluginCache(c) || ssIsRunningFromSyncedPlugin(c) || ssIsPluginInstalled(c) {
		all := true
		for _, ok := range current {
			all = all && ok
		}
		if all {
			line("[Token Optimizer] Smart Compaction active via plugin hooks.json. Nothing to do.")
		} else {
			line("[Token Optimizer] Smart Compaction managed by plugin hooks.json.")
		}
		return 0
	}

	// Only a script install writes hooks, so only it builds the commands.
	commands := mcCompactCommands(c)
	before := ssQBarContextsOf(settings)
	mine := ssDeepCopy(settings).(pyObj)
	hooks := pyObj{}
	if v, has := pyObjGet(mine, "hooks"); has {
		h, isObj := v.(pyObj)
		if !isObj {
			ptQFail("hooks that is not a dict")
		}
		hooks = h
	}
	eventList := func(event string) []any {
		v, has := pyObjGet(hooks, event)
		list, isList := v.([]any)
		if has && !isList {
			ptQFail("hook event that is not a list")
		}
		return list
	}
	group := func(command string) pyObj {
		return pyObj{{"hooks", []any{pyObj{{"type", "command"}, {"command", command}}}}}
	}
	var installed, skipped, written []string
	for i, event := range mcCompactEvents {
		command := commands[i]
		if event == "SessionStart" {
			list := eventList(event)
			hasCompact, hasNew := false, false
			for _, g := range list {
				grp, isObj := g.(pyObj)
				if !isObj {
					ptQFail("hook group that is not a dict")
				}
				_, matched := pyObjGet(grp, "matcher")
				mcHookEntries([]any{grp}, func(_, hook pyObj) {
					cmd, ok := ptQGet(hook, "command", "").(string)
					if !ok {
						ptQFail("hook command that is not a string")
					}
					if m, _ := ptQGet(grp, "matcher", nil).(string); m == "compact" && strings.Contains(cmd, "compact-restore") {
						hasCompact = true
					}
					if !matched && strings.Contains(cmd, "--new-session-only") {
						hasNew = true
					}
				})
			}
			added := false
			if !hasCompact {
				list = append(list, append(pyObj{{"matcher", "compact"}}, group(command)...))
				written = append(written, command)
				added = true
			}
			if !hasNew {
				list = append(list, group(command+" --new-session-only"))
				written = append(written, command+" --new-session-only")
				added = true
			}
			if list == nil {
				list = []any{}
			}
			hooks = pyObjSet(hooks, event, list)
			if added {
				installed = append(installed, event)
			} else {
				skipped = append(skipped, event)
			}
			continue
		}
		if current[i] {
			skipped = append(skipped, event)
			continue
		}
		written = append(written, command)
		hooks = pyObjSet(hooks, event, append(eventList(event), group(command)))
		installed = append(installed, event)
	}
	mine = pyObjSet(mine, "hooks", hooks)

	if dry {
		line("\n  [Dry run] Smart Compaction hook preview")
		line("  " + strings.Repeat("=", 40))
		if len(installed) > 0 {
			line("  Would install hooks for: " + strings.Join(installed, ", "))
		}
		if len(skipped) > 0 {
			line("  Already installed (skip): " + strings.Join(skipped, ", "))
		}
		line("\n  Settings file: " + path)
		line("  Hook commands:")
		for i, event := range mcCompactEvents {
			if containsStr(installed, event) {
				line("    " + event + ": " + commands[i])
			}
		}
		line("\n  Run without --dry-run to apply.\n")
		return 0
	}
	if len(installed) == 0 {
		line("[Token Optimizer] All smart compact hooks already installed.")
		return 0
	}

	rec := ssQBarPlanRecord(c, before, mine, written[0])
	rec.source = "setup_smart_compact"
	for _, command := range written[1:] {
		rec.contexts = append(rec.contexts, ssQBarAddedContexts(before, mine, command)...)
	}
	// Built before the write: past it nothing can be handed off.
	instructions := mcInstructions(c)
	if v := ptQGet(mine, "compactInstructions", ""); pyTruthy(v) {
		if _, isStr := v.(string); !isStr {
			// Python writes the hooks, then crashes on existing.rstrip().
			mcFail("compactInstructions in settings.json is not a string; fix or remove it first")
		}
	}
	if !ssWriteSettingsUser(c, mine) {
		c.Warn("[Error] settings.json write was refused; smart compact hooks were not installed.\n")
		return 0
	}
	mcPastWrite(func() { ssQBarRecordWritten(c, rec) })
	line("[Token Optimizer] Smart Compaction installed.")
	line("  Hooks added: " + strings.Join(installed, ", "))
	if len(skipped) > 0 {
		line("  Already had: " + strings.Join(skipped, ", "))
	}
	line("")
	mcInstallInstructions(c, out, mcReadInstallSettingsAfterWrite(c), instructions, false)
	line("\n  What happens now:")
	line("    Compact Instructions: Guides Claude on what to preserve during compaction")
	line("    PreCompact hook:      Captures structured state before compaction")
	line("    SessionStart hook:    Restores what was lost after compaction")
	line("    Stop hook:            Saves checkpoint when session ends normally")
	line("    SessionEnd hook:      Saves checkpoint on /clear or termination")
	line("\n  Checkpoints stored in: " + c.env.checkpointDir())
	line(mcHint(c, "  To remove: python3 measure.py setup-smart-compact --uninstall"))
	return 0
}

// mcSmartCompactRemove is the --uninstall branch.
func mcSmartCompactRemove(c *ssCtx, line func(string), settings pyObj, dry bool) {
	mine := ssObjCopy(settings)
	removed := 0
	if hooks, isObj := ptQGet(settings, "hooks", nil).(pyObj); isObj {
		owner := &ssHHealOwner{c: c, shapes: mcCompactShapes()}
		for _, event := range mcCompactEvents {
			kept, dropped, _ := ssHHealMapGroups(hooks, event, func(group, hook pyObj) (any, bool, bool) {
				cmd, ok := ptQGet(hook, "command", nil).(string)
				drop := ok && (strings.Contains(cmd, "compact-capture") || strings.Contains(cmd, "compact-restore")) &&
					(mcIsToidxCompact(c.plan.root, cmd) || owner.owns(event, group, hook))
				return hook, !drop, false
			})
			hooks = kept
			removed += dropped
		}
		mine = pyObjSet(mine, "hooks", hooks)
	}
	n := itoa64(int64(removed))
	if dry {
		line("\n  [Dry run] Would remove " + n + " smart compact hook(s) from " + ssSettingsPath(c))
		line("  Run without --dry-run to apply.\n")
		return
	}
	// _remove_our_compact_instructions
	instructions := false
	if v, has := pyObjGet(mine, "compactInstructions"); has {
		if text, isStr := v.(string); isStr {
			if user, ours := mcSplitInstructions(text); ours {
				instructions = true
				if user != "" {
					mine = pyObjSet(mine, "compactInstructions", user)
				} else {
					mine = ssObjDel(mine, "compactInstructions")
				}
			}
		}
	}
	if !ssMisc2WriteRemovingAs(c, mine, "compactInstructions", true) {
		c.Warn("[Error] settings.json write was refused; smart compact hooks were not removed.\n")
		return
	}
	line("[Token Optimizer] Removed smart compact hooks. " + n + " hook(s) removed.")
	if instructions {
		line("[Token Optimizer] Removed Token Optimizer compact instructions.")
	}
}
