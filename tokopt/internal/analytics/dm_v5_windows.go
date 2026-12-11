//go:build windows

package analytics

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// DmV5Interpret is plugin_env.interpret_flag_value(v, env_truthy_value=tv):
// (value, decisive). A tri-state word flag is always decisive.
func DmV5Interpret(v any, tv string) (bool, bool) {
	if tv != "" {
		switch x := v.(type) {
		case string:
			return strings.ToLower(pyx.StripSpace(x)) == tv, true
		case []any, pyx.JsonObj:
			return false, true
		}
	}
	return quality.PtQInterpretFlag(v)
}

// DmV5Enabled is _is_v5_feature_enabled(name): env, then config, then default.
func DmV5Enabled(c *settings.SsCtx, f SsV5Feature) bool {
	if v, set := quality.ResolveFeatureEnv(c.Env, f.EnvVar); set {
		if r, ok := DmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	if v := c.ReadConfigFlag(f.ConfigKey, nil); v != nil {
		if r, ok := DmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	return f.def
}
