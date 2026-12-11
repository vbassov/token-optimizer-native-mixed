//go:build windows

package advice

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// recommendations is the "recommend" lines of the usage-recommendations record
// and the item ids the record covers.
func recommendations(x *analytics.AvCtx) (lines []string, covered map[string]bool) {
	covered = map[string]bool{}
	items, _ := pyx.PtQGet(ledger.McRecsBlock(x.Sc), "items", nil).([]any)
	for _, v := range items {
		it, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("usage recommendation item that is not a dict")
		}
		if id, ok := pyx.PtQGet(it, "id", nil).(string); ok {
			covered[id] = true
		}
		if s, ok := pyx.PtQGet(it, "state", nil).(string); ok && s == "recommend" {
			line, ok, err := ledger.McRecsItemLine(it)
			if err != nil {
				pyx.PtQFail("usage recommendation item that does not word")
			}
			if ok {
				lines = append(lines, line)
			}
		}
	}
	return lines, covered
}

// subagentAdvice is the advice line of an actionable subagent-cache verdict
// ("" when there is none).
func subagentAdvice(x *analytics.AvCtx) string {
	rec, _ := pyx.PtQGet(cmdmisc.SubagentBlock(x), "recommendation", nil).(pyx.JsonObj)
	if a, _ := pyx.PtQGet(rec, "action", nil).(string); a != "enable" && a != "disable" {
		return ""
	}
	line, has := pyx.JsonObjGet(rec, "line")
	if !has {
		return "" // _scr['line']: KeyError, swallowed
	}
	return pyx.PtQStr(line)
}
