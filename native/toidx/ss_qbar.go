package main

// ss_qbar.go: lifecycle.setup_quality_bar (3866) for the automatic callers
// (quiet=True; force=True for the clobber recovery) and the helpers it runs
// (skills/token-optimizer/scripts/_measure/lifecycle.py):
//
//	_cloud_kit_owns_hooks (2163)             ssQBarCloudKitOwnsHooks
//	_is_quality_bar_installed (3270)         ssQBarInstalled
//	_get_measure_py_path (2438)              ssQBarMeasurePyPath
//	_settings_hook_python_and_script (2567)  ssQBarPythonAndScript
//	_set_quality_bar_disabled(False) (3316)  ssQBarClearDisabled
//	run_ensure_health quality_bar block      ssQBarEHPlugin / ssQBarEHRestore / ssQBarEHSetup
//
// Every native caller passes quiet=True, so nothing is printed to stdout and
// the foreign-statusLine advisory only decides whether the opt-out flag is
// cleared. The interactive modes (dry_run, uninstall, status_only, the
// quiet=False chatter) have no native caller and are not ported.
//
// The quiet guard's _remote_lean_profile() and is_claude_code_cloud() are
// False here: ssRun only runs on a local host (ptLocalHost), and that also
// rules out a non-blank TOKEN_OPTIMIZER_CLOUD_KIT_VERSION (a whitespace-only
// value is still truthy for os.environ.get and is checked below).
//
// Python mutates the settings dict it read; here the payload is built from
// copies so the snapshot _read_settings_for_write recorded stays the base.
// An exception setup_quality_bar lets escape comes back as an error (the
// ensure-health block prints it, the quality-cache self-heal swallows it).

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	ssQBarCloudKitMarker = "/token-optimizer-cloud-run.sh" // measure._CLOUD_KIT_RUNNER_MARKER
	ssQBarPluginMeasure  = "${CLAUDE_PLUGIN_ROOT}/skills/token-optimizer/scripts/measure.py"
	ssQBarSource         = "setup_quality_bar"
)

// ssQBarStrHas is `marker in str(v)` for a decoded JSON value and a marker
// without quotes or backslashes: it occurs in the repr exactly when it occurs
// in one of the strings (keys or values) inside it (see ssStrHasMarker).
func ssQBarStrHas(v any, marker string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, marker)
	case []any:
		for _, e := range x {
			if ssQBarStrHas(e, marker) {
				return true
			}
		}
	case pyObj:
		for _, kv := range x {
			if strings.Contains(kv.k, marker) || ssQBarStrHas(kv.v, marker) {
				return true
			}
		}
	}
	return false
}

// ssQBarCloudKitOwnsHooks is _cloud_kit_owns_hooks(): the env pin, or a kit
// runner command in settings.json. Any exception there is False.
func ssQBarCloudKitOwnsHooks(c *ssCtx) bool {
	if c.env.envOr("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION") != "" {
		return true
	}
	cur, _ := ssSettingsReadForWrite(c)
	hv := ptQGet(cur, "hooks", nil)
	if !ptQTruthy(hv) {
		return false
	}
	hooks, isObj := hv.(pyObj)
	if !isObj {
		return false
	}
	for _, ev := range hooks {
		groups, isList := ev.v.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			if !isObj {
				continue
			}
			hl := ptQGet(grp, "hooks", nil)
			if !ptQTruthy(hl) {
				continue
			}
			switch x := hl.(type) {
			case []any:
				for _, h := range x {
					if ho, isObj := h.(pyObj); isObj && ssQBarStrHas(ptQGet(ho, "command", ""), ssQBarCloudKitMarker) {
						return true
					}
				}
			case pyObj, string:
				// keys / characters: never a dict
			default:
				return false // TypeError (not iterable), swallowed
			}
		}
	}
	return false
}

// ssQBarIter is `for x in (v or [])`: a dict yields its keys, a str its
// characters; a truthy number or True raises TypeError.
func ssQBarIter(v any) ([]any, error) {
	if !ptQTruthy(v) {
		return nil, nil
	}
	switch x := v.(type) {
	case []any:
		return x, nil
	case pyObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.k
		}
		return out, nil
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, nil
	}
	return nil, ssPyExc{"'" + ssPyTypeName(v) + "' object is not iterable"}
}

// ssQBarScanUPS is the UserPromptSubmit loop of _is_quality_bar_installed:
//
//	for group in (ups or []):
//	    for hook in (group.get("hooks") or []):
//	        if _command_drives_quality_cache(hook.get("command") or ""): found; break
//
// The break leaves only the inner loop: every later group is still walked
// (and can still raise).
func ssQBarScanUPS(ups any) (bool, error) {
	groups, err := ssQBarIter(ups)
	if err != nil {
		return false, err
	}
	found := false
	for _, g := range groups {
		grp, isObj := g.(pyObj)
		if !isObj {
			return false, ssNoAttr(g, "get")
		}
		hooks, err := ssQBarIter(ptQGet(grp, "hooks", nil))
		if err != nil {
			return false, err
		}
		for _, h := range hooks {
			ho, isObj := h.(pyObj)
			if !isObj {
				return false, ssNoAttr(h, "get")
			}
			cmd := ptQGet(ho, "command", nil)
			if !ptQTruthy(cmd) {
				cmd = ""
			}
			if ssStrHasMarker(cmd) {
				found = true
				break
			}
		}
	}
	return found, nil
}

// ssQBarListDirs is glob's _listdir(dirname, dironly=True) filtered by a
// "*" pattern: non-hidden names whose entry is a directory (symlinks
// followed); an unreadable directory yields nothing.
func ssQBarListDirs(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		if isDirFollow(filepath.Join(dir, n)) {
			out = append(out, n)
		}
	}
	return out
}

// ssQBarLexists is os.path.lexists.
func ssQBarLexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// ssQBarGlobPluginHooks is glob.glob(str(cache/"*"/"token-optimizer"/"*"/
// "hooks"/"hooks.json")): literal parts only need to lexist.
func ssQBarGlobPluginHooks(cache string) []string {
	if strings.ContainsAny(cache, "*?[") {
		ptQFail("qbar_glob_magic_in_claude_dir")
	}
	var out []string
	for _, m := range ssQBarListDirs(cache) {
		to := filepath.Join(cache, m, "token-optimizer")
		if !ssQBarLexists(to) {
			continue
		}
		for _, v := range ssQBarListDirs(to) {
			hooks := filepath.Join(to, v, "hooks")
			if !ssQBarLexists(hooks) {
				continue
			}
			if hj := filepath.Join(hooks, "hooks.json"); ssQBarLexists(hj) {
				out = append(out, hj)
			}
		}
	}
	return out
}

type ssQBarState struct{ statusline, hook bool }

// ssQBarInstalled is _is_quality_bar_installed(settings).
func ssQBarInstalled(c *ssCtx, settings pyObj) (ssQBarState, error) {
	var st ssQBarState
	slv := ptQGet(settings, "statusLine", nil)
	if !ptQTruthy(slv) {
		slv = pyObj{}
	}
	sl, isObj := slv.(pyObj)
	if !isObj {
		return st, ssNoAttr(slv, "get")
	}
	st.statusline = ssStatuslineCmdIsOurs(ptQGet(sl, "command", ""))
	hv := ptQGet(settings, "hooks", nil)
	if !ptQTruthy(hv) {
		hv = pyObj{}
	}
	hooks, isObj := hv.(pyObj)
	if !isObj {
		return st, ssNoAttr(hv, "get")
	}
	found, err := ssQBarScanUPS(ptQGet(hooks, "UserPromptSubmit", nil))
	if err != nil {
		return st, err
	}
	st.hook = found
	if st.hook {
		return st, nil
	}
	cache := filepath.Join(c.env.claudeDir, "plugins", "cache")
	if !ptQExists(cache) {
		return st, nil
	}
	for _, hj := range ssQBarGlobPluginHooks(cache) {
		f := ptQReadJSON(hj, false)
		switch f.state {
		case ptQFileBadUTF8:
			return st, errSsUnicodeDecode // not among the caught exceptions
		case ptQFileOK:
		default:
			continue // JSONDecodeError / OSError: caught
		}
		d, isObj := f.v.(pyObj)
		if !isObj {
			return st, ssNoAttr(f.v, "get")
		}
		ph := ptQGet(d, "hooks", pyObj{})
		pho, isObj := ph.(pyObj)
		if !isObj {
			return st, ssNoAttr(ph, "get")
		}
		found, err := ssQBarScanUPS(ptQGet(pho, "UserPromptSubmit", nil))
		if err != nil {
			return st, err
		}
		if found {
			st.hook = true
		}
	}
	return st, nil
}

// ssQBarMeasurePyPath is _get_measure_py_path().
func ssQBarMeasurePyPath(c *ssCtx) string {
	if ssIsRunningFromPluginCache(c) || ssIsRunningFromSyncedPlugin(c) {
		return ssQBarPluginMeasure
	}
	return ssMeasurePy(c)
}

// ssQBarShlexQuote is shlex.quote.
func ssQBarShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ssQBarPythonAndScript is _settings_hook_python_and_script(mp): on Windows
// sys.executable (the interpreter the hook process runs, c.interp) and mp,
// both with forward slashes and shell-quoted.
func ssQBarPythonAndScript(c *ssCtx, mp string) (string, string) {
	if rpScriptGone(c.plan.root, "measure.py") {
		ptQFail(ssWhyScriptInstall)
	}
	if runtime.GOOS != "windows" {
		return "python3", "'" + mp + "'"
	}
	if c.interp == "" {
		ptQFail("qbar_unknown_interpreter")
	}
	return ssQBarShlexQuote(strings.ReplaceAll(c.interp, `\`, "/")), ssQBarShlexQuote(strings.ReplaceAll(mp, `\`, "/"))
}

// ssWhyScriptInstall: a script (non-plugin) install writes hooks that run
// measure.py, so there is nothing to write once it is gone.
const ssWhyScriptInstall = "script installs are not supported; install the plugin"

// ssQBarClearDisabled is _set_quality_bar_disabled(False). _write_config_flag
// lets a UnicodeDecodeError of config.json escape (writeConfigFlag abandons
// the write there), which then escapes setup_quality_bar too.
func ssQBarClearDisabled(c *ssCtx) error {
	c.writeConfigFlag("quality_bar_disabled", false)
	if ptQReadJSON(c.env.configPath(), false).state == ptQFileBadUTF8 {
		return errSsUnicodeDecode
	}
	return nil
}

// ssQBarStatuslineCommand is the statusLine command setup_quality_bar writes.
func ssQBarStatuslineCommand(slPath string) string {
	if strings.Contains(slPath, "'") {
		return "node " + ssQBarShlexQuote(slPath)
	}
	return "node '" + slPath + "'"
}

// ssQBarSetup is setup_quality_bar(force=force, quiet=True): nil, or the
// exception it lets escape.
func ssQBarSetup(c *ssCtx, force bool) error {
	if ssQBarCloudKitOwnsHooks(c) {
		return nil
	}
	settings, ok := ssSettingsReadForWrite(c)
	if !ok {
		return nil // quiet: no notice
	}
	cur, err := ssQBarInstalled(c, settings)
	if err != nil {
		return err
	}
	p, err := ssQBarPlanInstall(c, settings, cur, force)
	if err != nil {
		return err
	}
	installed := p.installedHook || p.installedSL
	if !installed && !p.warned {
		return ssQBarClearDisabled(c)
	}
	if installed {
		if !ssWriteSettingsAtomic(c, p.mine) {
			return nil
		}
		if p.installedHook {
			ssQBarRecordWritten(c, p.rec)
		}
		return ssQBarClearDisabled(c)
	}
	return nil
}

// ssQBarPlanned is what one setup_quality_bar install would write.
type ssQBarPlanned struct {
	mine                               pyObj
	installedHook, installedSL, warned bool // warned: a custom status line is kept
	isPlugin                           bool
	rec                                *ssQBarRecord
}

// ssQBarPlanInstall is the install branch of setup_quality_bar up to its write.
func ssQBarPlanInstall(c *ssCtx, settings pyObj, cur ssQBarState, force bool) (*ssQBarPlanned, error) {
	mp := ssQBarMeasurePyPath(c)
	slPath := ssGetStatuslinePath(c)
	isPlugin := ssIsRunningFromPluginCache(c)
	if !isPlugin {
		inst, err := ssPluginInstalled(c)
		if err != nil {
			return nil, err
		}
		isPlugin = inst
	}

	mine := ssObjCopy(settings)
	var installedHook, installedSL, warned bool
	var rec *ssQBarRecord

	// 1. The UserPromptSubmit cache hook (script installs only).
	if !isPlugin && !cur.hook {
		before := ssQBarContextsOf(settings)
		hv, has := pyObjGet(mine, "hooks") // settings.setdefault("hooks", {})
		py, script := ssQBarPythonAndScript(c, mp)
		hookCmd := py + " " + script + " quality-cache --quiet"
		hooks := pyObj{}
		if has {
			h, isObj := hv.(pyObj)
			if !isObj {
				return nil, ssNoAttr(hv, "setdefault")
			}
			hooks = ssObjCopy(h)
		}
		var ups []any
		if uv, has := pyObjGet(hooks, "UserPromptSubmit"); has {
			l, isList := uv.([]any)
			if !isList {
				return nil, ssNoAttr(uv, "append")
			}
			ups = append(ups, l...)
		} else {
			ups = []any{}
		}
		ups = append(ups, pyObj{{"hooks", []any{pyObj{{"type", "command"}, {"command", hookCmd}}}}})
		hooks = pyObjSet(hooks, "UserPromptSubmit", ups)
		mine = pyObjSet(mine, "hooks", hooks)
		installedHook = true
		rec = ssQBarPlanRecord(c, before, mine, hookCmd)
	}

	// 2. The statusLine.
	if !cur.statusline {
		ev, has := pyObjGet(settings, "statusLine") // settings.get("statusLine", {})
		set := force
		if !force {
			ex := pyObj{}
			if has {
				o, isObj := ev.(pyObj)
				if !isObj {
					return nil, ssNoAttr(ev, "get")
				}
				ex = o
			}
			if ptQTruthy(ptQGet(ex, "command", nil)) || ptQTruthy(ptQGet(ex, "url", nil)) {
				warned = true // a custom status line: kept (the advisory is not printed when quiet)
			} else {
				set = true
			}
		}
		if set {
			mine = pyObjSet(mine, "statusLine", pyObj{{"type", "command"}, {"command", ssQBarStatuslineCommand(slPath)}})
			installedSL = true
		}
	}

	return &ssQBarPlanned{mine: mine, installedHook: installedHook, installedSL: installedSL,
		warned: warned, isPlugin: isPlugin, rec: rec}, nil
}

// ---- run_ensure_health's quality_bar block ------------------------------------------

// ssQBarEHPlugin is the plugin branch of the quality_bar block once the
// statusLine slot is empty: setup_quality_bar(quiet=True), then the notice
// only when OUR statusLine actually landed (re-read with _read_settings_json).
func ssQBarEHPlugin(c *ssCtx, fail func(error)) {
	if err := ssQBarSetup(c, false); err != nil {
		fail(err)
		return
	}
	data, _ := ssReadSettingsChecked(c)
	d, isObj := data.(pyObj)
	if !isObj {
		fail(ssNoAttr(data, "get"))
		return
	}
	slv := ptQGet(d, "statusLine", nil)
	if !ptQTruthy(slv) {
		slv = pyObj{}
	}
	sl, isObj := slv.(pyObj)
	if !isObj {
		fail(ssNoAttr(slv, "get"))
		return
	}
	cmd := ptQGet(sl, "command", "")
	if !ptQTruthy(cmd) {
		cmd = ""
	}
	if ssStatuslineCmdIsOurs(cmd) {
		c.Warn("  [Token Optimizer] Quality statusline enabled (context % + quality score). " +
			"Opt out: measure.py setup-quality-bar --uninstall\n")
	}
}

// ssQBarEHRestore is the clobber recovery: a foreign statusLine while our
// cache hook is still in settings.json.
func ssQBarEHRestore(c *ssCtx, fail func(error)) {
	c.Warn("  [Token Optimizer] Statusline was replaced (e.g. /statusline). " +
		"Auto-restored. Opt out: measure.py setup-quality-bar --uninstall\n")
	if err := ssQBarSetup(c, true); err != nil {
		fail(err)
	}
}

// ssQBarEHSetup is setup_quality_bar(quiet=True) for a script install missing
// its statusLine or cache hook.
func ssQBarEHSetup(c *ssCtx, fail func(error)) {
	if err := ssQBarSetup(c, false); err != nil {
		fail(err)
	}
}
