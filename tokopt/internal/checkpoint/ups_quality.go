package checkpoint

import (
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// UpsSelfHealNoop is userpromptsubmit_runner._quality_cache_self_heal: a
// plugin install (the plugin cache path, or the plugin registry naming this
// plugin) does nothing. A script install reads settings.json's
// UserPromptSubmit hooks and may run setup_quality_bar, which this port does
// not judge here: whenever settings.json exists it answers true and the run
// phase runs the self-heal (upsRunSelfHeal; the quality-cache gate's version
// of the self-heal differs, so selfHealIsNoop is not used).
func UpsSelfHealNoop(e *platform.Env, pluginRoot string) (run bool) {
	resolved, err := quality.RpEvalPluginScript(pluginRoot, "measure.py") // its directory once it is gone
	if err != nil {
		pyx.PtQFail("measure.py path that Path.resolve may spell differently")
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if strings.Contains(strings.ReplaceAll(resolved, `\`, "/"), "/plugins/cache/") {
		return false
	}
	reg := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, "plugins", "installed_plugins.json"), false)
	switch reg.State {
	case platform.JsonFileOK:
		d, ok := reg.V.(pyx.JsonObj)
		if !ok {
			return false // an AttributeError the runner's try swallows
		}
		switch p := pyx.PtQGet(d, "plugins", pyx.JsonObj{}).(type) {
		case pyx.JsonObj:
			for _, kv := range p {
				if strings.Contains(pyx.PtQLower(kv.K), "token-optimizer") {
					return false
				}
			}
		case []any:
			for _, k := range p {
				s, ok := k.(string)
				if !ok {
					return false
				}
				if strings.Contains(pyx.PtQLower(s), "token-optimizer") {
					return false
				}
			}
		case string:
			// iterating a str yields single characters: no match
		default:
			return false
		}
	case platform.JsonFileBadUTF8:
		return false // UnicodeDecodeError escapes _is_plugin_installed into the runner's try
	}
	if quality.PtQExists(filepath.Join(e.ClaudeDir, "settings.json")) {
		// A script install: the run phase repeats the whole self-heal
		// (settings.SsQualitySelfHeal, the same code as sessionstart_runner's) and may run
		// setup_quality_bar there. Its port limit is checked now.
		if strings.ContainsAny(e.ClaudeDir, "*?[") {
			pyx.PtQFail("qbar_glob_magic_in_claude_dir")
		}
		return true
	}
	return false
}
