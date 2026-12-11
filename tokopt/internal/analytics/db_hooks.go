package analytics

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
// crash, the unit hands off with pyx.PtQFail.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "hooks", Keys: []string{"hooks"}, Build: dbHooksBuild})
}

// dbHooksRunnerRe is the _is_compaction_runner pattern per runner name
// (compiled on first use: a translation problem hands off).
var dbHooksRunnerRe = sync.OnceValues(func() (map[string]*regexp2.Regexp, error) {
	out := map[string]*regexp2.Regexp{}
	for _, name := range []string{"sessionstart_runner", "stop_runner"} {
		re, err := pyx.ReCompile(`(?:^|[\s\"'/\\])`+name+`\.py(?:$|[\s\"';])`, 0)
		if err != nil {
			return nil, err
		}
		out[name] = re
	}
	return out, nil
})

func dbHooksBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_hooks_plugin_root_unknown")
	}
	sc := &settingspkg.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settingspkg.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	settings, _ := settingspkg.SsReadSettingsChecked(sc)
	sessionEnd := dbHooksSessionEndInstalled(c, sc, settings)
	detail := DbHooksSmartCompact(c, settings)
	cli := settingspkg.SsMeasureCLI(sc)
	all, some := true, false
	for _, kv := range detail {
		b := kv.V.(bool)
		all = all && b
		some = some || b
	}
	return pyx.JsonObj{{K: "hooks", V: pyx.JsonObj{
		{K: "session_end", V: pyx.JsonObj{
			{K: "installed", V: sessionEnd},
			{K: "label", V: "Session Tracking"},
			{K: "description", V: "Collects usage data after each session. Powers Trends and Health tabs."},
			{K: "install_cmd", V: cli + " setup-hook"},
			{K: "uninstall_cmd", V: cli + " setup-hook --uninstall"},
		}},
		{K: "smart_compact", V: pyx.JsonObj{
			{K: "installed", V: all},
			{K: "partial", V: some && !all},
			{K: "detail", V: detail},
			{K: "label", V: "Smart Compaction"},
			{K: "description", V: "Captures session state before compaction, restores it after. Protects your working memory."},
			{K: "install_cmd", V: cli + " setup-smart-compact"},
			{K: "uninstall_cmd", V: cli + " setup-smart-compact --uninstall"},
		}},
	}}}, nil
}

// dbHooksIter is `for x in v` over a JSON value: a list's items, a dict's
// keys, a str's characters; anything else raises TypeError.
func dbHooksIter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case pyx.JsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	pyx.PtQFail("db_hooks_not_iterable")
	return nil
}

// dbHooksCheckCmd hands off where Python's \b / \s may classify a character differently.
func dbHooksCheckCmd(cmd string) {
	if pyx.UnicodeRisky(cmd) {
		pyx.PtQFail("db_hooks_command_unicode")
	}
}

// DbHooksIsRunner is _is_compaction_runner(cmd, event) for a str cmd.
func DbHooksIsRunner(cmd, event string) bool {
	name := "stop_runner"
	if event == "SessionStart" {
		name = "sessionstart_runner"
	}
	if event != "SessionStart" && event != "Stop" && event != "SessionEnd" {
		return false
	}
	dbHooksCheckCmd(cmd)
	cmd = platform.HookCmdLegacy(cmd)
	res, err := dbHooksRunnerRe()
	if err != nil {
		pyx.PtQFail("db_hooks_runner_regex")
	}
	return pyx.ReSearch(res[name], cmd) != nil
}

// dbHooksIsSessionEndCmd is `_TO_SESSION_END_CMD_RE.search(cmd) or
// _is_compaction_runner(cmd, "SessionEnd")`.
func dbHooksIsSessionEndCmd(cmd string) bool {
	dbHooksCheckCmd(cmd)
	return pyx.ReSearch(settingspkg.SsSessionEndCmdRe(), cmd) != nil || DbHooksIsRunner(cmd, "SessionEnd")
}

// dbHooksPluginHookFiles is glob.glob(CLAUDE_DIR/plugins/cache/*/token-optimizer/*/hooks/hooks.json)
// when the cache dir exists: hidden names never match "*", every level but
// the last must be a directory.
func dbHooksPluginHookFiles(c *dbcore.DbCtx) []string {
	cache := filepath.Join(c.ClaudeDir, "plugins", "cache")
	if !quality.PtQExists(cache) {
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
	f := platform.PtQReadJSON(p, false)
	switch f.State {
	case platform.JsonFileOK:
		return f.V, true
	case platform.JsonFileBadUTF8:
		pyx.PtQFail("db_hooks_plugin_hooks_not_utf8")
	}
	return nil, false
}

// dbHooksSessionEndInstalled is _is_hook_installed(settings).
func dbHooksSessionEndInstalled(c *dbcore.DbCtx, sc *settingspkg.SsCtx, settings any) bool {
	// owned_hooks.session_end_view(facade, settings)["hooks"]["SessionEnd"][0]["hooks"]
	var groups any
	if d, ok := settings.(pyx.JsonObj); ok {
		if hooks, ok := pyx.PtQGet(d, "hooks", nil).(pyx.JsonObj); ok {
			groups = pyx.PtQGet(hooks, "SessionEnd", nil)
		}
	}
	o := &settingspkg.SsHHealOwner{C: sc, Shapes: settingspkg.SsHHealSessionEndShapes}
	var mine []pyx.JsonObj
	if list, ok := groups.([]any); ok {
		for _, g := range list {
			grp, ok := g.(pyx.JsonObj)
			if !ok {
				continue
			}
			entries, _ := pyx.PtQGet(grp, "hooks", nil).([]any)
			for _, h := range entries {
				if hook, ok := h.(pyx.JsonObj); ok && o.Owns("SessionEnd", grp, hook) {
					mine = append(mine, hook)
				}
			}
		}
	}
	for _, hook := range mine {
		if cmd, ok := pyx.PtQGet(hook, "command", "").(string); ok && dbHooksIsSessionEndCmd(cmd) {
			return true
		}
	}
	for _, p := range dbHooksPluginHookFiles(c) {
		v, ok := dbHooksReadPluginHooks(p)
		if !ok {
			continue
		}
		d, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_hooks_plugin_hooks_not_dict") // .get: AttributeError
		}
		hooks, isObj := pyx.PtQGet(d, "hooks", pyx.JsonObj{}).(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_hooks_plugin_hooks_key_not_dict")
		}
		ph, isList := pyx.PtQGet(hooks, "SessionEnd", []any{}).([]any)
		if !isList {
			continue
		}
		for _, e := range ph {
			entry, isObj := e.(pyx.JsonObj)
			if !isObj {
				continue
			}
			for _, h := range dbHooksIter(pyx.PtQGet(entry, "hooks", []any{})) {
				hook, isObj := h.(pyx.JsonObj)
				if !isObj {
					continue
				}
				if cmd, ok := pyx.PtQGet(hook, "command", "").(string); ok && dbHooksIsSessionEndCmd(cmd) {
					return true
				}
			}
		}
	}
	return false
}

// DbHooksSmartCompact is _is_smart_compact_installed(settings): event -> bool.
func DbHooksSmartCompact(c *dbcore.DbCtx, settings any) pyx.JsonObj {
	d, ok := settings.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("db_hooks_settings_not_dict") // settings.get: AttributeError
	}
	var all pyx.JsonObj
	switch h := pyx.PtQGet(d, "hooks", pyx.JsonObj{}).(type) {
	case pyx.JsonObj:
		all = append(pyx.JsonObj{}, h...)
	case []any:
		if len(h) > 0 {
			pyx.PtQFail("db_hooks_dict_of_list") // dict([...]) of pairs, or a raise
		}
		all = pyx.JsonObj{}
	case string:
		if h != "" {
			pyx.PtQFail("db_hooks_dict_of_str")
		}
		all = pyx.JsonObj{}
	default:
		pyx.PtQFail("db_hooks_dict_of_scalar") // dict(None / number / bool): TypeError
	}
	for _, p := range dbHooksPluginHookFiles(c) {
		v, ok := dbHooksReadPluginHooks(p)
		if !ok {
			continue
		}
		pd, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_hooks_plugin_hooks_not_dict")
		}
		ph, isObj := pyx.PtQGet(pd, "hooks", pyx.JsonObj{}).(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("db_hooks_plugin_hooks_key_not_dict") // .items(): AttributeError
		}
		for _, kv := range ph {
			cur, has := pyx.JsonObjGet(all, kv.K)
			if !has {
				all = quality.JsonObjSet(all, kv.K, kv.V)
				continue
			}
			a, ok1 := cur.([]any)
			b, ok2 := kv.V.([]any)
			if !ok1 || !ok2 {
				pyx.PtQFail("db_hooks_merge_not_lists")
			}
			all = quality.JsonObjSet(all, kv.K, append(append([]any{}, a...), b...))
		}
	}
	status := pyx.JsonObj{}
	for _, event := range []string{"PreCompact", "SessionStart", "Stop", "SessionEnd"} {
		installed := false
		for _, g := range dbHooksIter(pyx.PtQGet(all, event, []any{})) {
			grp, isObj := g.(pyx.JsonObj)
			if !isObj {
				pyx.PtQFail("db_hooks_group_not_dict") // hook_group.get: AttributeError
			}
			for _, h := range dbHooksIter(pyx.PtQGet(grp, "hooks", []any{})) {
				hook, isObj := h.(pyx.JsonObj)
				if !isObj {
					pyx.PtQFail("db_hooks_hook_not_dict")
				}
				cmd, isStr := pyx.PtQGet(hook, "command", "").(string)
				if !isStr {
					continue
				}
				cmd = platform.HookCmdLegacy(cmd) // a hooks.json verb reads as its script
				if DbHooksIsRunner(cmd, event) || McIsOurCompact(c.PluginRoot, cmd) || strings.Contains(cmd, "measure.py") && (strings.Contains(cmd, "compact-capture") ||
					strings.Contains(cmd, "compact-restore") ||
					(event == "SessionEnd" && (strings.Contains(cmd, "session-end-flush") || strings.Contains(cmd, "collect")))) {
					installed = true
					break
				}
			}
		}
		status = append(status, pyx.JsonKV{K: event, V: installed})
	}
	return status
}
