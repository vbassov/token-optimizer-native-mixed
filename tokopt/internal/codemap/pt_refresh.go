package codemap

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptFlagValue is plugin_env.interpret_flag_value for a scalar; ok=false for
// values whose str() is a repr (containers) this port does not build.
func ptFlagValue(v any) (val, decided, ok bool) {
	switch x := v.(type) {
	case bool:
		return x, true, true
	case json.Number:
		return pyx.FloatOf(x) != 0, true, true
	case string:
		switch strings.ToLower(pyx.StripSpace(x)) {
		case "1", "true", "yes", "on":
			return true, true, true
		case "0", "false", "no", "off", "":
			return false, true, true
		}
		return false, false, true
	case nil:
		return false, false, true // str(None) = "None": unrecognized
	}
	return false, false, false
}

// PtV5Flag is plugin_env.is_v5_flag_enabled(flag, env, default=def) for a
// local (non-cloud) run; ok=false: let Python decide.
func PtV5Flag(flag, env string, def bool) (bool, bool) {
	if v, present := os.LookupEnv(env); present {
		if val, decided, _ := ptFlagValue(v); decided {
			return val, true
		}
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return false, false
	}
	paths := []string{filepath.Join(home, "token-optimizer", "config.json")}
	pd, ok := platform.PtPluginDataDir()
	if !ok {
		return false, false
	}
	if pd != "" {
		paths = append(paths, filepath.Join(pd, "config", "config.json"))
	}
	for _, p := range paths {
		if !platform.IsFileFollow(p) {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			return false, false
		}
		if st.Size() > 1_048_576 {
			continue
		}
		cfg, ok := platform.LoadJSONObject(p, 1_048_576)
		if !ok {
			return false, false
		}
		raw, present := cfg[flag]
		if !present {
			continue
		}
		val, decided, ok := ptFlagValue(raw)
		if !ok || !decided {
			return false, false // Python warns on stderr and falls through
		}
		return val, true
	}
	return def, true
}

func PtTokensFromBytes(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return max(1, int64(math.Ceil(float64(n)/3.3)))
}
