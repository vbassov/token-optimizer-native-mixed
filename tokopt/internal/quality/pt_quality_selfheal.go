package quality

// pt_quality_selfheal.go: quality_cache_gate._quality_cache_self_heal
// (skills/token-optimizer/scripts/quality_cache_gate.py 290-316), run on a
// due tick before quality_cache, with
// lifecycle._is_running_from_plugin_cache (2412), _is_plugin_installed
// (788) and _is_running_from_synced_plugin (2421).
//
// A plugin install (the only way tokopt's hook front door runs) returns at
// once. For a script install with config.json, quality_bar_disabled unset
// and a regular settings.json, the gate passes the WHOLE settings dict to
// _quality_cache_hook_present (which expects the UserPromptSubmit list), so
// the scan sees only top-level keys and setup_quality_bar rewrites
// settings.json on every due tick: that installer path hands off.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// selfHealIsNoop reports whether _quality_cache_self_heal does nothing;
// it hands off (pyx.PtQFail) where setup_quality_bar would run.
func selfHealIsNoop(e *platform.Env, pluginRoot string) {
	resolved, err := RpEvalPluginScript(pluginRoot, "measure.py") // its directory once it is gone
	if err != nil {
		pyx.PtQFail("measure.py path that Path.resolve may spell differently")
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	slashed := strings.ReplaceAll(resolved, `\`, "/")
	if strings.Contains(slashed, "/plugins/cache/") {
		return
	}
	reg := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, "plugins", "installed_plugins.json"), false)
	switch reg.State {
	case platform.JsonFileOK:
		// An AttributeError/TypeError here escapes _is_plugin_installed and
		// the gate swallows it: the self-heal does nothing.
		d, ok := reg.V.(pyx.JsonObj)
		if !ok {
			return
		}
		switch p := pyx.PtQGet(d, "plugins", pyx.JsonObj{}).(type) {
		case pyx.JsonObj:
			for _, kv := range p {
				if strings.Contains(pyx.PtQLower(kv.K), "token-optimizer") {
					return
				}
			}
		case []any:
			for _, k := range p {
				s, ok := k.(string)
				if !ok {
					return
				}
				if strings.Contains(pyx.PtQLower(s), "token-optimizer") {
					return
				}
			}
		case string:
			// iterating a str yields single characters: no match
		default:
			return
		}
	case platform.JsonFileBadUTF8:
		return // UnicodeDecodeError is not caught there: swallowed by the gate
	}
	if strings.Contains(slashed, "/plugins/synced/") {
		return
	}
	cfgPath := ConfigPath(e)
	if !PtQExists(cfgPath) {
		return
	}
	cfg := platform.PtQReadJSON(cfgPath, false)
	if cfg.State == platform.JsonFileOK {
		d, ok := cfg.V.(pyx.JsonObj)
		if !ok {
			return // .get on a non-dict raises; the gate swallows it
		}
		if pyx.PtQTruthy(pyx.PtQGet(d, "quality_bar_disabled", nil)) {
			return
		}
	}
	settings := filepath.Join(e.ClaudeDir, "settings.json")
	if st, err := os.Stat(settings); err != nil || !st.Mode().IsRegular() {
		return
	}
	s := platform.PtQReadJSON(settings, false)
	if s.State != platform.JsonFileOK {
		return
	}
	pyx.PtQFail("setup_quality_bar would rewrite settings.json (script install self-heal)")
}
