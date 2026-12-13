package analytics

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// FdLoadJSON is json.loads(path.read_text(encoding="utf-8")): ok=false for any
// error (unreadable, over capBytes, invalid UTF-8, a BOM, bad JSON, nesting
// too deep), which every caller below treats as run.py's except clause does.
// The value is shared with the per-process JSON memo: callers only read it.
func FdLoadJSON(p string, capBytes int64) (any, bool) {
	f := platform.ReadJSONFileRO(p, platform.JSONFileOpts{MaxBytes: capBytes})
	return f.V, f.State == platform.JsonFileOK
}

// FdPluginDataIdentity is plugin_env.resolve_claude_plugin_data_env: the
// CLAUDE_PLUGIN_DATA dir when installed_plugins.json declares it as this
// plugin's, else "". platform.ClaudeHome is runtime_env.claude_home().
func FdPluginDataIdentity(claudeHome string) string {
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return ""
	}
	resolved := platform.ResolveLoose(envVal)
	base := filepath.Join(claudeHome, "plugins", "data")
	if !platform.IsSafeSubdir(resolved, base) {
		return ""
	}
	registry := filepath.Join(claudeHome, "plugins", "installed_plugins.json")
	if !platform.IsFileFollow(registry) {
		return ""
	}
	rv, ok := FdLoadJSON(registry, 1_048_576)
	if !ok {
		return ""
	}
	ro, ok := rv.(pyx.Dict)
	if !ok {
		return ""
	}
	plugins := pyx.Dict{}
	if pv, present := pyx.DictGet(ro, "plugins"); present {
		po, isObj := pv.(pyx.Dict)
		if !isObj {
			return ""
		}
		plugins = po
	}
	for _, kv := range plugins {
		if !strings.HasPrefix(kv.K, "token-optimizer@") {
			continue
		}
		mkt := kv.K[len("token-optimizer@"):]
		if !platform.SafeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if platform.IsSafeSubdir(cand, base) && platform.SamePath(platform.ResolveLoose(cand), resolved) {
			return resolved
		}
	}
	return ""
}
