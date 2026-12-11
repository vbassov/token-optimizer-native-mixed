package main

// db_hooks.go: the hooks card (unit "hooks"). Mirrors
// skills/token-optimizer/scripts/_measure/dashboard.py
// _collect_hook_status_for_dashboard and _shell_script_path, and from
// _measure/lifecycle.py _read_settings_json, _is_hook_installed (settings_only
// None), _is_smart_compact_installed and _is_compaction_runner, with
// measure._TO_SESSION_END_CMD_RE and runtime_env.hint_python / shell_path.
// The ownership test (owned_hooks.session_end_view, owner, matches_shape,
// hook_provenance.Provenance) is the SessionStart port's (ss_hheal*.go).
//
// None of these readers catches an AttributeError or TypeError (and the
// plugin-cache readers not a UnicodeDecodeError): where Python's build would
// crash, the unit hands off with ptQFail.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

func init() {
	dbRegister(dbUnit{ID: "hooks", Keys: []string{"hooks"}, Build: dbHooksBuild})
}

// dbHooksRunnerRe is the _is_compaction_runner pattern per runner name
// (compiled on first use: a translation problem hands off).
var dbHooksRunnerRe = sync.OnceValues(func() (map[string]*regexp2.Regexp, error) {
	out := map[string]*regexp2.Regexp{}
	for _, name := range []string{"sessionstart_runner", "stop_runner"} {
		re, err := reCompile(`(?:^|[\s\"'/\\])`+name+`\.py(?:$|[\s\"';])`, 0)
		if err != nil {
			return nil, err
		}
		out[name] = re
	}
	return out, nil
})

func dbHooksBuild(c *dbCtx) (jsonObj, error) {
	if c.PluginRoot == "" {
		ptQFail("db_hooks_plugin_root_unknown")
	}
	sc := &ssCtx{in: map[string]any{}, now: c.Now(), plan: hookPlan{root: c.PluginRoot},
		home: c.ClaudeDir, snap: c.SnapshotDir, env: c.Env}
	settings, _ := ssReadSettingsChecked(sc)
	sessionEnd := dbHooksSessionEndInstalled(c, sc, settings)
	detail := dbHooksSmartCompact(c, settings)
	cli := ssMeasureCLI(sc)
	all, some := true, false
	for _, kv := range detail {
		b := kv.v.(bool)
		all = all && b
		some = some || b
	}
	return jsonObj{{"hooks", jsonObj{
		{"session_end", jsonObj{
			{"installed", sessionEnd},
			{"label", "Session Tracking"},
			{"description", "Collects usage data after each session. Powers Trends and Health tabs."},
			{"install_cmd", cli + " setup-hook"},
			{"uninstall_cmd", cli + " setup-hook --uninstall"},
		}},
		{"smart_compact", jsonObj{
			{"installed", all},
			{"partial", some && !all},
			{"detail", detail},
			{"label", "Smart Compaction"},
			{"description", "Captures session state before compaction, restores it after. Protects your working memory."},
			{"install_cmd", cli + " setup-smart-compact"},
			{"uninstall_cmd", cli + " setup-smart-compact --uninstall"},
		}},
	}}}, nil
}

// dbHooksIter is `for x in v` over a JSON value: a list's items, a dict's
// keys, a str's characters; anything else raises TypeError.
func dbHooksIter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case jsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.k
		}
		return out
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	ptQFail("db_hooks_not_iterable")
	return nil
}

// dbHooksCheckCmd hands off where Python's \b / \s may classify a character differently.
func dbHooksCheckCmd(cmd string) {
	if pyUnicodeRisky(cmd) {
		ptQFail("db_hooks_command_unicode")
	}
}

// dbHooksIsRunner is _is_compaction_runner(cmd, event) for a str cmd.
func dbHooksIsRunner(cmd, event string) bool {
	name := "stop_runner"
	if event == "SessionStart" {
		name = "sessionstart_runner"
	}
	if event != "SessionStart" && event != "Stop" && event != "SessionEnd" {
		return false
	}
	dbHooksCheckCmd(cmd)
	cmd = hookCmdLegacy(cmd)
	res, err := dbHooksRunnerRe()
	if err != nil {
		ptQFail("db_hooks_runner_regex")
	}
	return reSearch(res[name], cmd) != nil
}

// dbHooksIsSessionEndCmd is `_TO_SESSION_END_CMD_RE.search(cmd) or
// _is_compaction_runner(cmd, "SessionEnd")`.
func dbHooksIsSessionEndCmd(cmd string) bool {
	dbHooksCheckCmd(cmd)
	return reSearch(ssSessionEndCmdRe(), cmd) != nil || dbHooksIsRunner(cmd, "SessionEnd")
}

// dbHooksPluginHookFiles is glob.glob(CLAUDE_DIR/plugins/cache/*/token-optimizer/*/hooks/hooks.json)
// when the cache dir exists: hidden names never match "*", every level but
// the last must be a directory.
func dbHooksPluginHookFiles(c *dbCtx) []string {
	cache := filepath.Join(c.ClaudeDir, "plugins", "cache")
	if !ptQExists(cache) {
		return nil
	}
	var out []string
	for _, market := range dbHooksSubdirs(cache) {
		to := filepath.Join(cache, market, "token-optimizer")
		if st, err := os.Stat(to); err != nil || !st.IsDir() {
			continue
		}
		for _, version := range dbHooksSubdirs(to) {
			hooks := filepath.Join(to, version, "hooks")
			if st, err := os.Stat(hooks); err != nil || !st.IsDir() {
				continue
			}
			p := filepath.Join(hooks, "hooks.json")
			if _, err := os.Lstat(p); err == nil {
				out = append(out, p)
			}
		}
	}
	return out
}

// dbHooksSubdirs lists the directories (symlinks followed) "*" matches in dir.
func dbHooksSubdirs(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.IsDir() {
			out = append(out, name)
		}
	}
	return out
}

// dbHooksReadPluginHooks is `open(hooks_file, encoding="utf-8")` + json.load
// under `except (JSONDecodeError, PermissionError, OSError): continue`:
// ok=false skips the file; a UnicodeDecodeError escapes.
func dbHooksReadPluginHooks(p string) (any, bool) {
	f := ptQReadJSON(p, false)
	switch f.state {
	case jsonFileOK:
		return f.v, true
	case jsonFileBadUTF8:
		ptQFail("db_hooks_plugin_hooks_not_utf8")
	}
	return nil, false
}

// dbHooksSessionEndInstalled is _is_hook_installed(settings).
func dbHooksSessionEndInstalled(c *dbCtx, sc *ssCtx, settings any) bool {
	// owned_hooks.session_end_view(facade, settings)["hooks"]["SessionEnd"][0]["hooks"]
	var groups any
	if d, ok := settings.(jsonObj); ok {
		if hooks, ok := ptQGet(d, "hooks", nil).(jsonObj); ok {
			groups = ptQGet(hooks, "SessionEnd", nil)
		}
	}
	o := &ssHHealOwner{c: sc, shapes: ssHHealSessionEndShapes}
	var mine []jsonObj
	if list, ok := groups.([]any); ok {
		for _, g := range list {
			grp, ok := g.(jsonObj)
			if !ok {
				continue
			}
			entries, _ := ptQGet(grp, "hooks", nil).([]any)
			for _, h := range entries {
				if hook, ok := h.(jsonObj); ok && o.owns("SessionEnd", grp, hook) {
					mine = append(mine, hook)
				}
			}
		}
	}
	for _, hook := range mine {
		if cmd, ok := ptQGet(hook, "command", "").(string); ok && dbHooksIsSessionEndCmd(cmd) {
			return true
		}
	}
	for _, p := range dbHooksPluginHookFiles(c) {
		v, ok := dbHooksReadPluginHooks(p)
		if !ok {
			continue
		}
		d, isObj := v.(jsonObj)
		if !isObj {
			ptQFail("db_hooks_plugin_hooks_not_dict") // .get: AttributeError
		}
		hooks, isObj := ptQGet(d, "hooks", jsonObj{}).(jsonObj)
		if !isObj {
			ptQFail("db_hooks_plugin_hooks_key_not_dict")
		}
		ph, isList := ptQGet(hooks, "SessionEnd", []any{}).([]any)
		if !isList {
			continue
		}
		for _, e := range ph {
			entry, isObj := e.(jsonObj)
			if !isObj {
				continue
			}
			for _, h := range dbHooksIter(ptQGet(entry, "hooks", []any{})) {
				hook, isObj := h.(jsonObj)
				if !isObj {
					continue
				}
				if cmd, ok := ptQGet(hook, "command", "").(string); ok && dbHooksIsSessionEndCmd(cmd) {
					return true
				}
			}
		}
	}
	return false
}

// dbHooksSmartCompact is _is_smart_compact_installed(settings): event -> bool.
func dbHooksSmartCompact(c *dbCtx, settings any) jsonObj {
	d, ok := settings.(jsonObj)
	if !ok {
		ptQFail("db_hooks_settings_not_dict") // settings.get: AttributeError
	}
	var all jsonObj
	switch h := ptQGet(d, "hooks", jsonObj{}).(type) {
	case jsonObj:
		all = append(jsonObj{}, h...)
	case []any:
		if len(h) > 0 {
			ptQFail("db_hooks_dict_of_list") // dict([...]) of pairs, or a raise
		}
		all = jsonObj{}
	case string:
		if h != "" {
			ptQFail("db_hooks_dict_of_str")
		}
		all = jsonObj{}
	default:
		ptQFail("db_hooks_dict_of_scalar") // dict(None / number / bool): TypeError
	}
	for _, p := range dbHooksPluginHookFiles(c) {
		v, ok := dbHooksReadPluginHooks(p)
		if !ok {
			continue
		}
		pd, isObj := v.(jsonObj)
		if !isObj {
			ptQFail("db_hooks_plugin_hooks_not_dict")
		}
		ph, isObj := ptQGet(pd, "hooks", jsonObj{}).(jsonObj)
		if !isObj {
			ptQFail("db_hooks_plugin_hooks_key_not_dict") // .items(): AttributeError
		}
		for _, kv := range ph {
			cur, has := jsonObjGet(all, kv.k)
			if !has {
				all = jsonObjSet(all, kv.k, kv.v)
				continue
			}
			a, ok1 := cur.([]any)
			b, ok2 := kv.v.([]any)
			if !ok1 || !ok2 {
				ptQFail("db_hooks_merge_not_lists")
			}
			all = jsonObjSet(all, kv.k, append(append([]any{}, a...), b...))
		}
	}
	status := jsonObj{}
	for _, event := range []string{"PreCompact", "SessionStart", "Stop", "SessionEnd"} {
		installed := false
		for _, g := range dbHooksIter(ptQGet(all, event, []any{})) {
			grp, isObj := g.(jsonObj)
			if !isObj {
				ptQFail("db_hooks_group_not_dict") // hook_group.get: AttributeError
			}
			for _, h := range dbHooksIter(ptQGet(grp, "hooks", []any{})) {
				hook, isObj := h.(jsonObj)
				if !isObj {
					ptQFail("db_hooks_hook_not_dict")
				}
				cmd, isStr := ptQGet(hook, "command", "").(string)
				if !isStr {
					continue
				}
				cmd = hookCmdLegacy(cmd) // a hooks.json verb reads as its script
				if dbHooksIsRunner(cmd, event) || mcIsToidxCompact(c.PluginRoot, cmd) || strings.Contains(cmd, "measure.py") && (strings.Contains(cmd, "compact-capture") ||
					strings.Contains(cmd, "compact-restore") ||
					(event == "SessionEnd" && (strings.Contains(cmd, "session-end-flush") || strings.Contains(cmd, "collect")))) {
					installed = true
					break
				}
			}
		}
		status = append(status, jsonKV{event, installed})
	}
	return status
}
