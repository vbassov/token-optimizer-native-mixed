package keepwarm

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

var colRuntimeChecked bool

// ColDetectRuntime is runtime_env.detect_runtime() (lru_cached: the warning
// for an unknown override is printed once per process).
func ColDetectRuntime(e *store.ColEnv) string {
	if !colRuntimeChecked {
		colRuntimeChecked = true
		v, _ := e.LookupEnv("TOKEN_OPTIMIZER_RUNTIME")
		o := pyx.PtQLower(pyx.StripSpace(v))
		if o != "" && o != "claude" {
			e.Warning("[Token Optimizer] ignoring TOKEN_OPTIMIZER_RUNTIME=" + pyx.ReprStr(pyx.RuneHead(o, 40)) +
				": accepted values are claude; this build supports Claude Code only.\n")
		}
	}
	return "claude"
}
