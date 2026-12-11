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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	mcStartRunnerRe = pyx.LazyPy(`(?:^|[\s"'/\\])sessionstart_runner\.py(?:$|[\s"';])`, 0)
	mcStopRunnerRe  = pyx.LazyPy(`(?:^|[\s"'/\\])stop_runner\.py(?:$|[\s"';])`, 0)
)

// mcCompactionRunner is _is_compaction_runner(cmd, event).
func mcCompactionRunner(cmd, event string) bool {
	cmd = platform.HookCmdLegacy(cmd)
	switch event {
	case "SessionStart":
		return pyx.ReSearch(mcStartRunnerRe(), cmd) != nil
	case "Stop", "SessionEnd":
		return pyx.ReSearch(mcStopRunnerRe(), cmd) != nil
	}
	return false
}

// mcHookEntries is owned_hooks._entries(groups): (group, hook) for every dict.
func mcHookEntries(groups any, visit func(group, hook pyx.JsonObj)) {
	list, _ := groups.([]any)
	for _, g := range list {
		group, isObj := g.(pyx.JsonObj)
		if !isObj {
			continue
		}
		hooks, _ := pyx.PtQGet(group, "hooks", nil).([]any)
		for _, h := range hooks {
			if hook, ok := h.(pyx.JsonObj); ok {
				visit(group, hook)
			}
		}
	}
}

// mcOwnSessionEnd is session_end_view: our own SessionEnd hooks.
func mcOwnSessionEnd(c *ssCtx, settings any) []pyx.JsonObj {
	o, _ := settings.(pyx.JsonObj)
	hooks, _ := pyx.PtQGet(o, "hooks", nil).(pyx.JsonObj)
	owner := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
	var mine []pyx.JsonObj
	mcHookEntries(pyx.PtQGet(hooks, "SessionEnd", nil), func(group, hook pyx.JsonObj) {
		if owner.owns("SessionEnd", group, hook) {
			mine = append(mine, hook)
		}
	})
	return mine
}

func mcSessionEndCommand(cmd string) bool {
	return pyx.ReSearch(ssSessionEndCmdRe(), cmd) != nil || mcCompactionRunner(cmd, "SessionEnd")
}

// mcRegularSettings reads settings.json (utf-8-sig); missing, unreadable or
// not a regular file is (nil, false).
func mcRegularSettings(c *ssCtx) (any, bool) {
	if !ssIsRegular(ssSettingsPath(c)) {
		return nil, false
	}
	f := platform.PtQReadJSON(ssSettingsPath(c), true)
	if f.State != platform.JsonFileOK {
		return nil, false
	}
	return f.V, true
}

// mcHookInstalled is _is_hook_installed(settings); a plugin hooks.json on
// which Python raises hands off (the doctor's use).
func mcHookInstalled(c *ssCtx, settings any) bool {
	found, raise := mcHookInstalledRaise(c, settings)
	if raise != "" {
		pyx.PtQFail(raise)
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
		if cmd, ok := pyx.PtQGet(hook, "command", "").(string); ok && mcSessionEndCommand(cmd) {
			return true, ""
		}
	}
	cache := filepath.Join(c.env.ClaudeDir, "plugins", "cache")
	if !quality.PtQExists(cache) {
		return false, ""
	}
	for _, path := range ssQBarGlobPluginHooks(cache) {
		f := platform.PtQReadJSON(path, false)
		if f.State == platform.JsonFileBadUTF8 {
			return false, "a plugin hooks.json is not UTF-8: " + path // UnicodeDecodeError is not caught
		}
		if f.State != platform.JsonFileOK {
			continue
		}
		d, isObj := f.V.(pyx.JsonObj)
		hooks, isHooks := pyx.PtQGet(d, "hooks", pyx.JsonObj{}).(pyx.JsonObj)
		if !isObj || !isHooks {
			return false, "a plugin hooks.json is not a JSON object with a \"hooks\" object: " + path // .get raises AttributeError
		}
		found := false
		mcHookEntries(pyx.PtQGet(hooks, "SessionEnd", nil), func(_, hook pyx.JsonObj) {
			if cmd, ok := pyx.PtQGet(hook, "command", "").(string); ok && mcSessionEndCommand(cmd) {
				found = true
			}
		})
		if found {
			return true, ""
		}
	}
	return false, ""
}

func runCheckHook([]string) int {
	return mcWithContext(func(c *ssCtx, _ *strings.Builder) int {
		if ssIsRegular(ssSettingsPath(c)) && platform.PtQReadJSON(ssSettingsPath(c), true).State == platform.JsonFileBadUTF8 {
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
	dir := filepath.Join(c.env.ClaudeDir, "_backups", "token-optimizer")
	if os.MkdirAll(dir, 0o777) != nil {
		return "", false
	}
	dest := filepath.Join(dir, "settings.json."+prefix+"-"+quality.LocalNaive(c.env, time.Now()).Format("20060102-150405"))
	path := ssSettingsPath(c)
	if !quality.PtQExists(path) {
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
	settings := pyx.JsonObj{}
	if quality.PtQExists(path) {
		if !ssIsRegular(path) {
			line("[Error] Could not read " + path + ": it is not a regular file.")
			return 1
		}
		f := platform.PtQReadJSON(path, true)
		switch f.State {
		case platform.JsonFileBadUTF8:
			mcFail("settings.json is not UTF-8") // UnicodeDecodeError is not caught: a traceback
		case platform.JsonFileOK:
		default:
			// Python prints the JSONDecodeError / OSError text, not reproduced.
			pyx.PtQFail("a settings.json that does not read or decode (Python prints the exception text)")
		}
		o, isObj := f.V.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("a settings.json that is not a JSON object")
		}
		settings = o
	}
	c.settings.snapshot = nil // setup_hook reads without recording a snapshot

	if uninstall {
		mine := ssObjCopy(settings)
		removed := 0
		if hooks, isObj := pyx.PtQGet(settings, "hooks", nil).(pyx.JsonObj); isObj {
			owner := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
			kept, dropped, _ := ssHHealMapGroups(hooks, "SessionEnd", func(group, hook pyx.JsonObj) (any, bool, bool) {
				cmd, ok := pyx.PtQGet(hook, "command", "").(string)
				drop := ok && pyx.ReSearch(ssSessionEndCmdRe(), cmd) != nil && owner.owns("SessionEnd", group, hook)
				return hook, !drop, false
			})
			removed = dropped
			mine = quality.JsonObjSet(mine, "hooks", kept)
		}
		n := pyx.Itoa64(int64(removed))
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
	if ssIsRunningFromPluginCache(c) || ssIsPluginInstalled(c) {
		if installed {
			line("[Token Optimizer] SessionEnd hook active via plugin hooks.json. Nothing to do.")
		} else {
			line("[Token Optimizer] Running as plugin. SessionEnd hook managed by hooks.json.")
		}
		return 0
	}
	line("[Token Optimizer] No hook written: " + ssWhyScriptInstall + ".")
	line(mcHint(c, "  To remove an old one: python3 measure.py setup-hook --uninstall"))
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
func mcCompactStatus(c *ssCtx, settings pyx.JsonObj) []bool {
	all := map[string][]any{}
	add := func(v any) {
		hooks, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("hooks that is not a dict")
		}
		for _, kv := range hooks {
			if !containsStr(mcCompactEvents, kv.K) {
				continue
			}
			list, isList := kv.V.([]any)
			if !isList {
				pyx.PtQFail("hook event that is not a list")
			}
			all[kv.K] = append(all[kv.K], list...)
		}
	}
	add(pyx.PtQGet(settings, "hooks", pyx.JsonObj{}))
	if cache := filepath.Join(c.env.ClaudeDir, "plugins", "cache"); quality.PtQExists(cache) {
		for _, path := range ssQBarGlobPluginHooks(cache) {
			f := platform.PtQReadJSON(path, false)
			if f.State == platform.JsonFileBadUTF8 {
				pyx.PtQFail("plugin hooks.json that does not decode")
			}
			if f.State != platform.JsonFileOK {
				continue
			}
			d, isObj := f.V.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("plugin hooks.json that is not a dict")
			}
			add(pyx.PtQGet(d, "hooks", pyx.JsonObj{}))
		}
	}
	status := make([]bool, len(mcCompactEvents))
	for i, event := range mcCompactEvents {
		for _, g := range all[event] {
			group, isObj := g.(pyx.JsonObj)
			hooks, isList := pyx.PtQGet(group, "hooks", []any{}).([]any)
			if !isObj || !isList {
				pyx.PtQFail("hook group of an unusual shape")
			}
			for _, h := range hooks {
				hook, isObj := h.(pyx.JsonObj)
				if !isObj {
					pyx.PtQFail("hook entry that is not a dict")
				}
				cmd, ok := pyx.PtQGet(hook, "command", "").(string)
				if !ok {
					continue
				}
				cmd = platform.HookCmdLegacy(cmd) // a hooks.json verb reads as its script
				if mcCompactionRunner(cmd, event) || mcIsOurCompact(c.plan.root, cmd) || strings.Contains(cmd, "measure.py") &&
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

// mcOurCompactCommands is the four smart-compact hooks, run by the binary, in
// mcCompactEvents order.
func mcOurCompactCommands(root string) []string { return mcCompactCommandsFor(rpBinPath(root)) }

func mcCompactCommandsFor(exe string) []string {
	bin := ssHHealSh(exe)
	head := "[ -r " + bin + " ] || exit 0; " + bin + " "
	return []string{head + "compact-capture --trigger auto", head + "compact-restore",
		head + "compact-capture --trigger stop", head + "compact-capture --trigger end"}
}

// mcLegacyCompactExe is root's binary in the 6.0.x layout as those releases
// wrote it into a compact line (resolved, like rpBinPath): the file may be
// gone, so the root is resolved when the binary is not.
func mcLegacyCompactExe(root string) string {
	if real, ok := platform.ResolveExisting(platform.LegacyPluginExe(root)); ok {
		return real
	}
	if real, ok := platform.ResolveExisting(root); ok {
		return platform.LegacyPluginExe(real)
	}
	return platform.LegacyPluginExe(root)
}

// mcIsOurCompact reports a hook command exactly as this install wrote it,
// under the binary's current or former name (LegacyBinName), in the current
// layout or the 6.0.x one (platform.LegacyExeRel). Only script installs write these
// lines, so the folder is the same before and after the rename.
func mcIsOurCompact(root, cmd string) bool {
	cmd = strings.TrimSuffix(cmd, " --new-session-only")
	cmd = strings.ReplaceAll(cmd, "/"+platform.LegacyBinDirRel+"/"+platform.LegacyBinName+".exe", "/"+platform.LegacyExeRel)
	if containsStr(mcOurCompactCommands(root), cmd) {
		return true
	}
	return root != "" && containsStr(mcCompactCommandsFor(mcLegacyCompactExe(root)), cmd)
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
	var settings pyx.JsonObj
	if statusOnly {
		v, _ := ssReadSettingsChecked(c)
		settings, _ = v.(pyx.JsonObj)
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
	commands := mcOurCompactCommands(c.plan.root)
	before := ssQBarContextsOf(settings)
	mine := ssDeepCopy(settings).(pyx.JsonObj)
	hooks := pyx.JsonObj{}
	if v, has := pyx.JsonObjGet(mine, "hooks"); has {
		h, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("hooks that is not a dict")
		}
		hooks = h
	}
	eventList := func(event string) []any {
		v, has := pyx.JsonObjGet(hooks, event)
		list, isList := v.([]any)
		if has && !isList {
			pyx.PtQFail("hook event that is not a list")
		}
		return list
	}
	group := func(command string) pyx.JsonObj {
		return pyx.JsonObj{{K: "hooks", V: []any{pyx.JsonObj{{K: "type", V: "command"}, {K: "command", V: command}}}}}
	}
	var installed, skipped, written []string
	for i, event := range mcCompactEvents {
		command := commands[i]
		if event == "SessionStart" {
			list := eventList(event)
			hasCompact, hasNew := false, false
			for _, g := range list {
				grp, isObj := g.(pyx.JsonObj)
				if !isObj {
					pyx.PtQFail("hook group that is not a dict")
				}
				_, matched := pyx.JsonObjGet(grp, "matcher")
				mcHookEntries([]any{grp}, func(_, hook pyx.JsonObj) {
					cmd, ok := pyx.PtQGet(hook, "command", "").(string)
					if !ok {
						pyx.PtQFail("hook command that is not a string")
					}
					if m, _ := pyx.PtQGet(grp, "matcher", nil).(string); m == "compact" && strings.Contains(cmd, "compact-restore") {
						hasCompact = true
					}
					if !matched && strings.Contains(cmd, "--new-session-only") {
						hasNew = true
					}
				})
			}
			added := false
			if !hasCompact {
				list = append(list, append(pyx.JsonObj{{K: "matcher", V: "compact"}}, group(command)...))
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
			hooks = quality.JsonObjSet(hooks, event, list)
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
		hooks = quality.JsonObjSet(hooks, event, append(eventList(event), group(command)))
		installed = append(installed, event)
	}
	mine = quality.JsonObjSet(mine, "hooks", hooks)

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
	if v := pyx.PtQGet(mine, "compactInstructions", ""); pyx.PyTruthy(v) {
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
	line("\n  Checkpoints stored in: " + quality.CheckpointDir(c.env))
	line(mcHint(c, "  To remove: python3 measure.py setup-smart-compact --uninstall"))
	return 0
}

// mcSmartCompactRemove is the --uninstall branch.
func mcSmartCompactRemove(c *ssCtx, line func(string), settings pyx.JsonObj, dry bool) {
	mine := ssObjCopy(settings)
	removed := 0
	if hooks, isObj := pyx.PtQGet(settings, "hooks", nil).(pyx.JsonObj); isObj {
		owner := &ssHHealOwner{c: c, shapes: mcCompactShapes()}
		for _, event := range mcCompactEvents {
			kept, dropped, _ := ssHHealMapGroups(hooks, event, func(group, hook pyx.JsonObj) (any, bool, bool) {
				cmd, ok := pyx.PtQGet(hook, "command", nil).(string)
				drop := ok && (strings.Contains(cmd, "compact-capture") || strings.Contains(cmd, "compact-restore")) &&
					(mcIsOurCompact(c.plan.root, cmd) || owner.owns(event, group, hook))
				return hook, !drop, false
			})
			hooks = kept
			removed += dropped
		}
		mine = quality.JsonObjSet(mine, "hooks", hooks)
	}
	n := pyx.Itoa64(int64(removed))
	if dry {
		line("\n  [Dry run] Would remove " + n + " smart compact hook(s) from " + ssSettingsPath(c))
		line("  Run without --dry-run to apply.\n")
		return
	}
	// _remove_our_compact_instructions
	instructions := false
	if v, has := pyx.JsonObjGet(mine, "compactInstructions"); has {
		if text, isStr := v.(string); isStr {
			if user, ours := mcSplitInstructions(text); ours {
				instructions = true
				if user != "" {
					mine = quality.JsonObjSet(mine, "compactInstructions", user)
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
