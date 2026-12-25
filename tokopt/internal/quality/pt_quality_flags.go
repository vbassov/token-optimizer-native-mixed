package quality

// pt_quality_flags.go: lifecycle._is_v5_feature_enabled (lifecycle.py 3654)
// and _read_config_flag (lifecycle.py 3430) for the quality tick's v5
// features, with plugin_env.interpret_flag_value and config_cache.read.
// project_config_value only reads inside a Claude Code cloud VM; this port
// runs on local hosts only, where it is always None.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type ptQFeature struct{ envVar, configKey string }

// The V5_FEATURES entries the quality tick reads (all default True, none
// tri-state).
var ptQFeatures = map[string]ptQFeature{
	"quality_nudges":        {"TOKEN_OPTIMIZER_QUALITY_NUDGES", "v5_quality_nudges"},
	"context_size_advisory": {"TOKEN_OPTIMIZER_CONTEXT_ADVISORY", "v5_context_size_advisory"},
	"loop_detection":        {"TOKEN_OPTIMIZER_LOOP_DETECTION", "v5_loop_detection"},
}

// ConfigPath is measure.CONFIG_PATH.
func ConfigPath(e *platform.Env) string {
	if ov := pyx.StripSpace(store.EnvOr(e, "TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		p, ok := platform.PathOverride(ov)
		if !ok {
			pyx.Fail("snapshot override pathlib may resolve differently")
		}
		return filepath.Join(p, "config", "config.json")
	}
	pd, ok := platform.PluginDataDir() // memoized there: the dashboard asks per session and turn
	if !ok {
		pyx.Fail("plugin data dir this port cannot resolve")
	}
	if pd != "" {
		return filepath.Join(pd, "config", "config.json")
	}
	return filepath.Join(e.ClaudeDir, "token-optimizer", "config.json")
}

// readConfig is config_cache.read(CONFIG_PATH): the dict, or {}.
func readConfig(e *platform.Env) pyx.Dict {
	f := platform.ReadJSONOrSkip(ConfigPath(e), false)
	if f.State != platform.JsonFileOK {
		return pyx.Dict{}
	}
	if o, ok := f.V.(pyx.Dict); ok {
		return o
	}
	return pyx.Dict{}
}

// ConfigForWrite is the object a flag is merged into and the bytes it was read
// from (nil: no file yet). A missing or empty config.json gives an empty
// object. ok is false for a file that exists but cannot be read or holds
// anything but a JSON object: writing would replace the user's settings.
func ConfigForWrite(path string) (cfg pyx.Dict, raw []byte, ok bool) {
	f := platform.ReadJSONQuiet(path, false)
	switch f.State {
	case platform.JsonFileOK:
		cfg, ok = f.V.(pyx.Dict)
		return cfg, f.Raw, ok
	case platform.JSONFileMissing:
		_, err := os.Lstat(path) // the read counts any failed stat as missing
		return pyx.Dict{}, nil, os.IsNotExist(err)
	case platform.JsonFileBadJSON:
		data, err := platform.ReadFileShared(path)
		return pyx.Dict{}, nil, err == nil && len(bytes.TrimSpace(data)) == 0
	}
	return nil, nil, false
}

// ReadConfigFlag is _read_config_flag(key, def) on a local host.
func ReadConfigFlag(e *platform.Env, key string, def any) any {
	if key == "pricing_tier" {
		pyx.Fail("pricing_tier comes through the config_cache tier snapshot")
	}
	if v, ok := pyx.DictGet(readConfig(e), key); ok {
		return v
	}
	return def
}

// PtQInterpretFlag is plugin_env.interpret_flag_value (no tri-state): the
// decision, and false when it falls through.
func PtQInterpretFlag(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case nil:
		return false, false // str(None) = "None": unrecognized
	case []any, pyx.Dict:
		return false, false // a repr is never a flag word
	}
	if n, isNum := pyx.NumOf(v); isNum {
		return n.Truthy(), true
	}
	s, ok := v.(string)
	if !ok {
		pyx.Fail("flag value of an unexpected type")
	}
	switch strings.ToLower(pyx.StripSpace(s)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return false, true
	}
	return false, false // no non-ASCII text lowers to one of these words
}

// featureEnabled is _is_v5_feature_enabled(name) for ptQFeatures (default
// True).
func featureEnabled(e *platform.Env, name string) bool {
	f, ok := ptQFeatures[name]
	if !ok {
		pyx.Fail("v5 feature not ported: " + name)
	}
	if v, set := ResolveFeatureEnv(e, f.envVar); set {
		if r, decisive := PtQInterpretFlag(v); decisive {
			return r
		}
	}
	if v := ReadConfigFlag(e, f.configKey, nil); v != nil {
		if r, decisive := PtQInterpretFlag(v); decisive {
			return r
		}
	}
	return true
}
