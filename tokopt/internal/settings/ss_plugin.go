package settings

// ss_plugin.go: the plugin-install probes of the SessionStart blocks and the
// quality-cache self-heal step:
//
//	lifecycle._is_running_from_plugin_cache  (2412)  SsIsRunningFromPluginCache
//	lifecycle._is_running_from_synced_plugin (2421)  SsIsRunningFromSyncedPlugin
//	lifecycle._is_plugin_installed           (788)   SsIsPluginInstalled / SsPluginInstalled
//	lifecycle._quality_cache_hook_present    (3256)  SsQualityCacheHookPresent
//	sessionstart_runner._quality_cache_self_heal      SsQualitySelfHeal
//
// measure.__file__ is <plugin root>/skills/token-optimizer/scripts/measure.py;
// Path.resolve() of it is ptResolveExisting (GetFinalPathNameByHandle, the
// spelling CPython returns). Where the resolve cannot be reproduced the hook
// hands off.

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SsMeasurePy is str(Path(measure.__file__).resolve()); once measure.py is
// gone, the same place (RpPluginScript).
func SsMeasurePy(c *SsCtx) string {
	p, _, ok := RpPluginScript(c.Plan.Root, "measure.py")
	if !ok {
		pyx.PtQFail("measure_py_resolve")
	}
	return p
}

// SsMeasureCLI is _measure_cli() on Windows, `python "<measure.py>"`; the
// tokopt binary once measure.py is gone (RpMeasureCLI).
func SsMeasureCLI(c *SsCtx) string {
	s, ok := RpMeasureCLI(c.Plan.Root)
	if !ok {
		pyx.PtQFail("measure_py_resolve")
	}
	return s
}

// ssMeasurePySlashed is the resolved measure.py with "\" turned into "/"
// (the os.name == "nt" branch of both plugin-tree probes).
func ssMeasurePySlashed(c *SsCtx) string {
	return strings.ReplaceAll(SsMeasurePy(c), `\`, "/")
}

// SsIsRunningFromPluginCache is _is_running_from_plugin_cache.
func SsIsRunningFromPluginCache(c *SsCtx) bool {
	return strings.Contains(ssMeasurePySlashed(c), "/plugins/cache/")
}

// SsIsRunningFromSyncedPlugin is _is_running_from_synced_plugin.
func SsIsRunningFromSyncedPlugin(c *SsCtx) bool {
	return strings.Contains(ssMeasurePySlashed(c), "/plugins/synced/")
}

// ssPyRaised is an exception _is_plugin_installed lets escape; its text is
// str(e) (only callers that print it to stderr use it).
type ssPyRaised struct{ msg string }

func (e ssPyRaised) Error() string { return e.msg }

var errSsUnicodeDecode = ssPyRaised{"'utf-8' codec can't decode bytes: invalid utf-8"}

// ssPyTypeName is type(v).__name__ for a decoded JSON value.
func ssPyTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case pyx.JsonObj:
		return "dict"
	case float64:
		return "float"
	default:
		if n, ok := x.(interface{ String() string }); ok && strings.ContainsAny(n.String(), ".eE") {
			return "float"
		}
		return "int"
	}
}

// SsPyLowerContains is `needle in s.lower()` (hook_text.go).
func SsPyLowerContains(s, needle string) bool { return strings.Contains(pyx.HookLower(s), needle) }

// SsPluginInstalled is _is_plugin_installed: (installed, the exception it
// raises). json.JSONDecodeError and OSError are caught there; a
// UnicodeDecodeError, an AttributeError (data or a key that is not a dict /
// str) and a TypeError (a "plugins" value that is not iterable) escape.
func SsPluginInstalled(c *SsCtx) (bool, error) {
	registry := filepath.Join(c.Env.ClaudeDir, "plugins", "installed_plugins.json")
	if quality.PtQExists(registry) {
		f := platform.PtQReadJSON(registry, false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			return false, errSsUnicodeDecode
		case platform.JsonFileOK:
			d, ok := f.V.(pyx.JsonObj)
			if !ok {
				return false, ssPyRaised{"'" + ssPyTypeName(f.V) + "' object has no attribute 'get'"}
			}
			switch p := pyx.PtQGet(d, "plugins", pyx.JsonObj{}).(type) {
			case pyx.JsonObj:
				for _, kv := range p {
					if SsPyLowerContains(kv.K, "token-optimizer") {
						return true, nil
					}
				}
			case []any:
				for _, k := range p {
					s, ok := k.(string)
					if !ok {
						return false, ssPyRaised{"'" + ssPyTypeName(k) + "' object has no attribute 'lower'"}
					}
					if SsPyLowerContains(s, "token-optimizer") {
						return true, nil
					}
				}
			case string:
				// iterating a str yields single characters: never a match
			default:
				return false, ssPyRaised{"'" + ssPyTypeName(p) + "' object is not iterable"}
			}
		}
		// missing / not a regular file / OSError / JSONDecodeError: caught
	}
	return SsIsRunningFromSyncedPlugin(c), nil
}

// SsIsPluginInstalled is _is_plugin_installed for a caller that does not
// catch what it raises (the hook hands off where Python would crash).
func SsIsPluginInstalled(c *SsCtx) bool {
	ok, err := SsPluginInstalled(c)
	if err != nil {
		pyx.PtQFail("is_plugin_installed_raises")
	}
	return ok
}

// ssQualityCacheMarkers is measure._QUALITY_CACHE_HOOK_MARKERS. The
// UserPromptSubmit verb hooks.json names now is not a marker of its own: a
// bare "user-prompt-submit" also occurs in a user's own hook script name.
// ssStrHasMarker reads a string through platform.HookCmdLegacy instead, so only a real
// `hook --root <root> user-prompt-submit` line counts (as its script path).
var ssQualityCacheMarkers = [...]string{"quality-cache", "userpromptsubmit_runner.py"}

var errSsNotIterable = errors.New("object is not iterable")

// ssStrHasMarker is _command_drives_quality_cache(str(v)). A marker is made
// of letters, "-", "_" and "." only, so it occurs in the repr of a JSON value
// exactly when it occurs in one of the strings (keys or values) inside it:
// quotes, separators and escapes cannot join two pieces into one marker, and
// None/True/numbers never spell one.
func ssStrHasMarker(v any) bool {
	switch x := v.(type) {
	case string:
		x = platform.HookCmdLegacy(x) // a hooks.json verb reads as its script path
		for _, m := range ssQualityCacheMarkers {
			if strings.Contains(x, m) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if ssStrHasMarker(e) {
				return true
			}
		}
	case pyx.JsonObj:
		for _, kv := range x {
			if ssStrHasMarker(kv.K) || ssStrHasMarker(kv.V) {
				return true
			}
		}
	}
	return false
}

// SsQualityCacheHookPresent is _quality_cache_hook_present(groups): any group
// in (groups or []) whose str() carries a marker. Iterating a dict yields its
// keys, a str its single characters (never a marker); a truthy number or
// True raises TypeError (the error).
func SsQualityCacheHookPresent(groups any) (bool, error) {
	if !pyx.PtQTruthy(groups) {
		return false, nil
	}
	switch g := groups.(type) {
	case []any:
		for _, e := range g {
			if ssStrHasMarker(e) {
				return true, nil
			}
		}
		return false, nil
	case pyx.JsonObj:
		for _, kv := range g {
			if ssStrHasMarker(kv.K) {
				return true, nil
			}
		}
		return false, nil
	case string:
		return false, nil
	}
	return false, errSsNotIterable
}

// SsQualitySelfHeal is sessionstart_runner._quality_cache_self_heal: a no-op
// for a plugin install (and wherever Python's blanket except fires); a script
// install whose settings.json lacks the quality-cache hook runs
// setup_quality_bar(quiet=True) (ss_qbar.go).
func SsQualitySelfHeal(c *SsCtx) {
	if SsIsRunningFromPluginCache(c) {
		return
	}
	installed, err := SsPluginInstalled(c)
	if err != nil || installed {
		return
	}
	if cfgPath := quality.ConfigPath(c.Env); quality.PtQExists(cfgPath) {
		f := platform.PtQReadJSON(cfgPath, false)
		if f.State != platform.JsonFileOK {
			return // read_text / json.loads raised: swallowed
		}
		d, ok := f.V.(pyx.JsonObj)
		if !ok {
			return // .get on a non-dict: AttributeError, swallowed
		}
		if pyx.PtQTruthy(pyx.PtQGet(d, "quality_bar_disabled", false)) {
			return
		}
	}
	settings := filepath.Join(c.Env.ClaudeDir, "settings.json")
	if !quality.PtQExists(settings) {
		return
	}
	f := platform.PtQReadJSON(settings, false)
	if f.State != platform.JsonFileOK {
		return
	}
	d, ok := f.V.(pyx.JsonObj)
	if !ok {
		return
	}
	hooks, ok := pyx.PtQGet(d, "hooks", pyx.JsonObj{}).(pyx.JsonObj)
	if !ok {
		return
	}
	present, err := SsQualityCacheHookPresent(pyx.PtQGet(hooks, "UserPromptSubmit", []any{}))
	if err != nil || present {
		return
	}
	_ = ssQBarSetup(c, false) // setup_quality_bar(quiet=True); its exceptions are swallowed (ss_qbar.go)
}
