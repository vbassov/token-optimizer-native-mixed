//go:build windows

package advice

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// avCatchOnly is analytics.AvCatch for `except (names...)` over analytics.AvExc: any other
// exception goes on as it was raised.
func avCatchOnly(fn func(), names ...string) string {
	e, caught := platform.CatchAs[analytics.AvExc](fn)
	if caught && !settings.ContainsStr(names, e.Name) {
		panic(e)
	}
	return e.Name
}

// avPlanItems is plan['items'] as dicts.
func avPlanItems(plan pyx.JsonObj) []pyx.JsonObj {
	list, _ := pyx.PtQGet(plan, "items", nil).([]any)
	out := make([]pyx.JsonObj, 0, len(list))
	for _, v := range list {
		o, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("plan item that is not a dict")
		}
		out = append(out, o)
	}
	return out
}
