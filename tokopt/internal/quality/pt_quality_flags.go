package quality

// pt_quality_flags.go: lifecycle._is_v5_feature_enabled (lifecycle.py 3654)
// and _read_config_flag (lifecycle.py 3430) for the quality tick's v5
// features, with plugin_env.interpret_flag_value and config_cache.read.
// project_config_value only reads inside a Claude Code cloud VM; this port
// runs on local hosts only, where it is always None.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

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
		p, ok := platform.PtPathOverride(ov)
		if !ok {
			pyx.PtQFail("snapshot override pathlib may resolve differently")
		}
		return filepath.Join(p, "config", "config.json")
	}
	pd, ok := ptPluginDataDirMemo()
	if !ok {
		pyx.PtQFail("plugin data dir this port cannot resolve")
	}
	if pd != "" {
		return filepath.Join(pd, "config", "config.json")
	}
	return filepath.Join(e.ClaudeDir, "token-optimizer", "config.json")
}

// ptPluginDataDirMemo is platform.PtPluginDataDir for callers that ask many times a
// second (the dashboard prices every session and turn through PricingTier).
// Resolving the directory costs a dozen file-system calls (symlink walks,
// registry read). The answer is kept while the inputs it is computed from
// (the environment) are unchanged, for at most ptPluginDataMemoTTL, so a
// plugin update seen by a long-running process (dashboard server, daemon) is
// still picked up.
const ptPluginDataMemoTTL = 5 * time.Second

var ptPluginDataMemo struct {
	sync.Mutex
	key  string
	at   time.Time
	dir  string
	ok   bool
	have bool
}

func ptPluginDataDirMemo() (string, bool) {
	key := strings.Join([]string{
		os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"), os.Getenv("CLAUDE_PLUGIN_DATA"),
		os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("USERPROFILE"), os.Getenv("HOMEDRIVE") + os.Getenv("HOMEPATH"),
		os.Getenv("USERNAME"),
	}, "\x00")
	m := &ptPluginDataMemo
	m.Lock()
	if m.have && m.key == key && time.Since(m.at) < ptPluginDataMemoTTL {
		dir, ok := m.dir, m.ok
		m.Unlock()
		return dir, ok
	}
	m.Unlock()
	dir, ok := platform.PtPluginDataDir()
	m.Lock()
	m.key, m.at, m.dir, m.ok, m.have = key, time.Now(), dir, ok, true
	m.Unlock()
	return dir, ok
}

// readConfig is config_cache.read(CONFIG_PATH): the dict, or {}.
func readConfig(e *platform.Env) pyx.JsonObj {
	f := platform.PtQReadJSON(ConfigPath(e), false)
	if f.State != platform.JsonFileOK {
		return pyx.JsonObj{}
	}
	if o, ok := f.V.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}

// ReadConfigFlag is _read_config_flag(key, def) on a local host.
func ReadConfigFlag(e *platform.Env, key string, def any) any {
	if key == "pricing_tier" {
		pyx.PtQFail("pricing_tier comes through the config_cache tier snapshot")
	}
	if v, ok := pyx.JsonObjGet(readConfig(e), key); ok {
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
	case []any, pyx.JsonObj:
		return false, false // a repr is never a flag word
	}
	if n, isNum := pyx.PtQNumOf(v); isNum {
		return n.Truthy(), true
	}
	s, ok := v.(string)
	if !ok {
		pyx.PtQFail("flag value of an unexpected type")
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
		pyx.PtQFail("v5 feature not ported: " + name)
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
