//go:build windows

package keepwarm

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// McBroken is the panic value of ledger.McFail: input Python itself would crash on
// (a traceback). After the cut-over a clear message and exit 1 replace it.
type McBroken struct{ Why string }

// McPanicWhy is the hand-off reason of a recovered panic.
func McPanicWhy(r any) string {
	switch v := r.(type) {
	case pyx.Unsure:
		return v.Why
	case store.ColHandoff:
		return v.Why
	case McBroken:
		return v.Why
	case dbcore.DkModExc:
		return "a Python " + v.Class + " this port does not word"
	case dbcore.SsStructRaise:
		return "a Python exception (" + v.What + ") this port does not word"
	case store.ColDBError:
		return "a trends.db error (" + v.Err.Error() + ")"
	case error:
		return "an internal error (" + v.Error() + ")"
	}
	if why := pyx.Why(); why != "" {
		return why
	}
	return "an internal error"
}

// McEnvWhy names why quality.PtQualityEnvLive refused this process.
func McEnvWhy() string {
	if !platform.LocalHost() {
		return AvWhyRemoteHost
	}
	return "a Claude home that does not resolve"
}
