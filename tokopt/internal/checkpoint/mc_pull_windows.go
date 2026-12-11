//go:build windows

package checkpoint

import (
	"io"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// McPullKnobs reads the relevance knobs measure.py takes from the environment
// at import time (_float_env / _int_env, then _clamp), with the warning a
// value float()/int() rejects prints.
func McPullKnobs(e *platform.Env) {
	clamp := func(v, lo, hi float64) float64 {
		if v != v {
			return lo
		}
		return max(lo, min(hi, v))
	}
	warn := func(key, raw, def string) {
		_, _ = io.WriteString(platform.PtTextStdout(os.Stderr), "[Token Optimizer] Warning: invalid "+key+"="+
			pyx.ReprStr(raw)+", using default "+def+"\n")
	}
	floatEnv := func(key string, def float64, defText string) float64 {
		raw, _ := e.Getenv(key)
		if raw = pyx.StripSpace(raw); raw == "" {
			return def
		}
		v, valid, sure := pyx.ParseFloatStr(raw)
		if !sure {
			pyx.PtQFail("a relevance knob float() may read differently")
		}
		if !valid {
			warn(key, raw, defText)
			return def
		}
		return v
	}
	SsRelevanceThreshold = clamp(floatEnv("TOKEN_OPTIMIZER_CHECKPOINT_RELEVANCE_THRESHOLD", 0.25, "0.25"), 0.1, 0.9)
	ssRelevanceBonusFloor = clamp(floatEnv("TOKEN_OPTIMIZER_RELEVANCE_RESUME_BONUS_PRECISION_FLOOR", 0.5, "0.5"), 0.0, 0.99)
	ssRelevanceIDFCap = clamp(floatEnv("TOKEN_OPTIMIZER_RELEVANCE_IDF_CAP", 3.0, "3.0"), 1.0, 100.0)
	ssRelevancePathTFW = clamp(floatEnv("TOKEN_OPTIMIZER_RELEVANCE_PATH_TF_WEIGHT", 0.5, "0.5"), 0.0, 2.0)
	capV := 8.0
	if raw, _ := e.Getenv("TOKEN_OPTIMIZER_RELEVANCE_PATH_TF_CAP"); pyx.StripSpace(raw) != "" {
		n, valid, sure := pyx.IntStr(raw)
		switch {
		case !sure && valid:
			capV = 50 // beyond int64: _clamp keeps the bound
			if strings.HasPrefix(pyx.StripSpace(raw), "-") {
				capV = 1
			}
		case !sure:
			pyx.PtQFail("a relevance knob int() may read differently")
		case !valid:
			warn("TOKEN_OPTIMIZER_RELEVANCE_PATH_TF_CAP", pyx.StripSpace(raw), "8")
		default:
			capV = float64(n)
		}
	}
	ssRelevancePathTFCap = int(clamp(capV, 1, 50))
}
