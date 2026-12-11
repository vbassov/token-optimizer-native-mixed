//go:build windows

package ledger

import (
	"errors"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const McRecsWindowDays = 30 // _RECS_WINDOW_DAYS

var mcRecsLabels = map[string]string{"compact_window": "Compact window", "subagent_cache": "Subagent cache"}

// ErrRecsMalformed is the Python exception a recs helper raises on a record or
// history entry of the wrong shape (AttributeError / TypeError). Where Python
// has no try it is a traceback: the command fails with it (McFail).
var ErrRecsMalformed = errors.New("a malformed recommendations record or history entry")

// McRecsBlock is _recs_block() (a local Claude host: never None).
func McRecsBlock(x *keepwarm.McScEnv) pyx.Dict {
	if rec := SsRecsReadRecord(x.C); rec != nil {
		or := func(k string, def any) any {
			if v := pyx.DictGetOr(rec, k, nil); pyx.PtQTruthy(v) {
				return v
			}
			return def
		}
		return pyx.Dict{{K: "present", V: true}, {K: "schema", V: int64(1)},
			{K: "measured_ts", V: pyx.DictGetOr(rec, "measured_ts", nil)},
			{K: "window_days", V: or("window_days", int64(McRecsWindowDays))},
			{K: "complete", V: pyx.PtQTruthy(pyx.DictGetOr(rec, "complete", nil))},
			{K: "items", V: or("items", []any{})},
			{K: "wins", V: or("wins", []any{})}}
	}
	return pyx.Dict{{K: "present", V: false}, {K: "schema", V: int64(1)}, {K: "measured_ts", V: nil},
		{K: "window_days", V: int64(McRecsWindowDays)}, {K: "complete", V: false},
		{K: "items", V: []any{}}, {K: "wins", V: []any{}}}
}

// McRecsItemLine is _recs_item_line(it): ok=false for None. A Python
// exception is ErrRecsMalformed.
func McRecsItemLine(itV any) (string, bool, error) {
	it, isObj := itV.(pyx.Dict)
	if !isObj {
		return "", false, ErrRecsMalformed // it.get: AttributeError
	}
	state, _ := pyx.DictGetOr(it, "state", nil).(string)
	if state == "not_applicable" {
		return "", false, nil
	}
	idV := pyx.DictGetOr(it, "id", nil)
	switch idV.(type) {
	case []any, pyx.Dict:
		return "", false, ErrRecsMalformed // an unhashable dict key: TypeError
	}
	def := idV
	if !pyx.PtQTruthy(def) {
		def = "?"
	}
	label := pyx.Str(def)
	if s, isStr := idV.(string); isStr {
		if l, has := mcRecsLabels[s]; has {
			label = l
		}
	}
	headV := pyx.DictGetOr(it, "headline", nil)
	if !pyx.PtQTruthy(headV) {
		headV = pyx.DictGetOr(it, "state", nil)
	}
	if !pyx.PtQTruthy(headV) {
		headV = "no data"
	}
	head, isStr := headV.(string)
	if !isStr {
		return "", false, ErrRecsMalformed // .rstrip: AttributeError
	}
	head = strings.TrimRight(head, ".")
	if cmd := pyx.DictGetOr(it, "command", nil); state == "recommend" && pyx.PtQTruthy(cmd) {
		return label + ": " + head + ". Run: `" + pyx.Str(cmd) + "`", true, nil
	}
	return label + ": " + head + ".", true, nil
}

// McRecsCovers is _recs_covers(item_id): false where its `except Exception`
// catches (an item that is not a dict).
func McRecsCovers(x *keepwarm.McScEnv, id string) bool {
	items, _ := pyx.DictGetOr(McRecsBlock(x), "items", nil).([]any)
	for _, itV := range items {
		it, isObj := itV.(pyx.Dict)
		if !isObj {
			return false
		}
		if s, isStr := pyx.DictGetOr(it, "id", nil).(string); isStr && s == id {
			return true
		}
	}
	return false
}
