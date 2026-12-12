package settings

// ss_qbar.go: lifecycle.setup_quality_bar (3866) for the automatic callers
// (quiet=True; force=True for the clobber recovery) and the helpers it runs
// (skills/token-optimizer/scripts/_measure/lifecycle.py):
//
//	_cloud_kit_owns_hooks (2163)             ssQBarCloudKitOwnsHooks
//	_is_quality_bar_installed (3270)         ssQBarInstalled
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
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const ssQBarCloudKitMarker = "/token-optimizer-cloud-run.sh" // measure._CLOUD_KIT_RUNNER_MARKER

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
	case pyx.Dict:
		for _, kv := range x {
			if strings.Contains(kv.K, marker) || ssQBarStrHas(kv.V, marker) {
				return true
			}
		}
	}
	return false
}

// ssQBarCloudKitOwnsHooks is _cloud_kit_owns_hooks(): the env pin, or a kit
// runner command in settings.json. Any exception there is False.
func ssQBarCloudKitOwnsHooks(c *SsCtx) bool {
	if store.EnvOr(c.Env, "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION") != "" {
		return true
	}
	cur, _ := SsSettingsReadForWrite(c)
	hv := pyx.DictGetOr(cur, "hooks", nil)
	if !pyx.PtQTruthy(hv) {
		return false
	}
	hooks, isObj := hv.(pyx.Dict)
	if !isObj {
		return false
	}
	for _, ev := range hooks {
		groups, isList := ev.V.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyx.Dict)
			if !isObj {
				continue
			}
			hl := pyx.DictGetOr(grp, "hooks", nil)
			if !pyx.PtQTruthy(hl) {
				continue
			}
			switch x := hl.(type) {
			case []any:
				for _, h := range x {
					if ho, isObj := h.(pyx.Dict); isObj && ssQBarStrHas(pyx.DictGetOr(ho, "command", ""), ssQBarCloudKitMarker) {
						return true
					}
				}
			case pyx.Dict, string:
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
	if !pyx.PtQTruthy(v) {
		return nil, nil
	}
	switch x := v.(type) {
	case []any:
		return x, nil
	case pyx.Dict:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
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
		grp, isObj := g.(pyx.Dict)
		if !isObj {
			return false, ssNoAttr(g, "get")
		}
		hooks, err := ssQBarIter(pyx.DictGetOr(grp, "hooks", nil))
		if err != nil {
			return false, err
		}
		for _, h := range hooks {
			ho, isObj := h.(pyx.Dict)
			if !isObj {
				return false, ssNoAttr(h, "get")
			}
			cmd := platform.HookCommand(ho, nil) // a plugin hooks.json line may be exec form
			if !pyx.PtQTruthy(cmd) {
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
		if platform.IsDirFollow(filepath.Join(dir, n)) {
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

// SsQBarGlobPluginHooks is glob.glob(str(cache/"*"/"token-optimizer"/"*"/
// "hooks"/"hooks.json")): literal parts only need to lexist.
func SsQBarGlobPluginHooks(cache string) []string {
	if strings.ContainsAny(cache, "*?[") {
		pyx.Fail("qbar_glob_magic_in_claude_dir")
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

type SsQBarState struct{ Statusline, Hook bool }

// SsQBarInstalled is _is_quality_bar_installed(settings).
func SsQBarInstalled(c *SsCtx, settings pyx.Dict) (SsQBarState, error) {
	var st SsQBarState
	slv := pyx.DictGetOr(settings, "statusLine", nil)
	if !pyx.PtQTruthy(slv) {
		slv = pyx.Dict{}
	}
	sl, isObj := slv.(pyx.Dict)
	if !isObj {
		return st, ssNoAttr(slv, "get")
	}
	st.Statusline = SsStatuslineCmdIsOurs(pyx.DictGetOr(sl, "command", ""))
	hv := pyx.DictGetOr(settings, "hooks", nil)
	if !pyx.PtQTruthy(hv) {
		hv = pyx.Dict{}
	}
	hooks, isObj := hv.(pyx.Dict)
	if !isObj {
		return st, ssNoAttr(hv, "get")
	}
	found, err := ssQBarScanUPS(pyx.DictGetOr(hooks, "UserPromptSubmit", nil))
	if err != nil {
		return st, err
	}
	st.Hook = found
	if st.Hook {
		return st, nil
	}
	cache := filepath.Join(c.Env.ClaudeDir, "plugins", "cache")
	if !quality.PtQExists(cache) {
		return st, nil
	}
	for _, hj := range SsQBarGlobPluginHooks(cache) {
		f := platform.ReadJSONOrSkip(hj, false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			return st, errSsUnicodeDecode // not among the caught exceptions
		case platform.JsonFileOK:
		default:
			continue // JSONDecodeError / OSError: caught
		}
		d, isObj := f.V.(pyx.Dict)
		if !isObj {
			return st, ssNoAttr(f.V, "get")
		}
		ph := pyx.DictGetOr(d, "hooks", pyx.Dict{})
		pho, isObj := ph.(pyx.Dict)
		if !isObj {
			return st, ssNoAttr(ph, "get")
		}
		found, err := ssQBarScanUPS(pyx.DictGetOr(pho, "UserPromptSubmit", nil))
		if err != nil {
			return st, err
		}
		if found {
			st.Hook = true
		}
	}
	return st, nil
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

// SsQBarClearDisabled is _set_quality_bar_disabled(False). _write_config_flag
// lets a UnicodeDecodeError of config.json escape (writeConfigFlag abandons
// the write there), which then escapes setup_quality_bar too.
func SsQBarClearDisabled(c *SsCtx) error {
	c.WriteConfigFlag("quality_bar_disabled", false)
	if platform.ReadJSONOrSkip(quality.ConfigPath(c.Env), false).State == platform.JsonFileBadUTF8 {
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
func ssQBarSetup(c *SsCtx, force bool) error {
	if ssQBarCloudKitOwnsHooks(c) {
		return nil
	}
	settings, ok := SsSettingsReadForWrite(c)
	if !ok {
		return nil // quiet: no notice
	}
	cur, err := SsQBarInstalled(c, settings)
	if err != nil {
		return err
	}
	p, err := SsQBarPlanInstall(c, settings, cur, force)
	if err != nil {
		return err
	}
	if !p.installedSL && !p.Warned {
		return SsQBarClearDisabled(c)
	}
	if p.installedSL {
		if !SsWriteSettingsAtomic(c, p.Mine) {
			return nil
		}
		return SsQBarClearDisabled(c)
	}
	return nil
}

// ssQBarPlanned is what one setup_quality_bar install would write.
type ssQBarPlanned struct {
	Mine                pyx.Dict
	installedSL, Warned bool // warned: a custom status line is kept
	IsPlugin            bool
}

// SsQBarPlanInstall is the install branch of setup_quality_bar up to its write.
// Only the statusLine is written: script installs, which also got a cache hook,
// are dropped.
func SsQBarPlanInstall(c *SsCtx, settings pyx.Dict, cur SsQBarState, force bool) (*ssQBarPlanned, error) {
	slPath := SsGetStatuslinePath(c)
	isPlugin := SsIsRunningFromPluginCache(c)
	if !isPlugin {
		inst, err := SsPluginInstalled(c)
		if err != nil {
			return nil, err
		}
		isPlugin = inst
	}

	mine := SsObjCopy(settings)
	var installedSL, warned bool

	if !cur.Statusline {
		ev, has := pyx.DictGet(settings, "statusLine") // settings.get("statusLine", {})
		set := force
		if !force {
			ex := pyx.Dict{}
			if has {
				o, isObj := ev.(pyx.Dict)
				if !isObj {
					return nil, ssNoAttr(ev, "get")
				}
				ex = o
			}
			if pyx.PtQTruthy(pyx.DictGetOr(ex, "command", nil)) || pyx.PtQTruthy(pyx.DictGetOr(ex, "url", nil)) {
				warned = true // a custom status line: kept (the advisory is not printed when quiet)
			} else {
				set = true
			}
		}
		if set {
			mine = quality.JsonObjSet(mine, "statusLine", pyx.Dict{{K: "type", V: "command"}, {K: "command", V: ssQBarStatuslineCommand(slPath)}})
			installedSL = true
		}
	}

	return &ssQBarPlanned{Mine: mine, installedSL: installedSL, Warned: warned, IsPlugin: isPlugin}, nil
}

// ssQBarEHPlugin is the plugin branch of the quality_bar block once the
// statusLine slot is empty: setup_quality_bar(quiet=True), then the notice
// only when OUR statusLine actually landed (re-read with _read_settings_json).
func ssQBarEHPlugin(c *SsCtx, fail func(error)) {
	if err := ssQBarSetup(c, false); err != nil {
		fail(err)
		return
	}
	data, _ := SsReadSettingsChecked(c)
	d, isObj := data.(pyx.Dict)
	if !isObj {
		fail(ssNoAttr(data, "get"))
		return
	}
	slv := pyx.DictGetOr(d, "statusLine", nil)
	if !pyx.PtQTruthy(slv) {
		slv = pyx.Dict{}
	}
	sl, isObj := slv.(pyx.Dict)
	if !isObj {
		fail(ssNoAttr(slv, "get"))
		return
	}
	cmd := pyx.DictGetOr(sl, "command", "")
	if !pyx.PtQTruthy(cmd) {
		cmd = ""
	}
	if SsStatuslineCmdIsOurs(cmd) {
		c.Warn("  [Token Optimizer] Quality statusline enabled (context % + quality score). " +
			McHint(c, "Opt out: python3 measure.py setup-quality-bar --uninstall\n"))
	}
}

// ssQBarEHRestore is the clobber recovery: a foreign statusLine while our
// cache hook is still in settings.json.
func ssQBarEHRestore(c *SsCtx, fail func(error)) {
	c.Warn("  [Token Optimizer] Statusline was replaced (e.g. /statusline). " +
		McHint(c, "Auto-restored. Opt out: python3 measure.py setup-quality-bar --uninstall\n"))
	if err := ssQBarSetup(c, true); err != nil {
		fail(err)
	}
}

// ssQBarEHSetup is setup_quality_bar(quiet=True) for a script install missing
// its statusLine or cache hook.
func ssQBarEHSetup(c *SsCtx, fail func(error)) {
	if err := ssQBarSetup(c, false); err != nil {
		fail(err)
	}
}
