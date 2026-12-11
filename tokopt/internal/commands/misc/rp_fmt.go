package cmdmisc

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// RpGet is d.get(key, def) on a dict (pyx.JsonObj); a value that is not a dict
// raises AttributeError in Python: hand off.
func RpGet(d any, key string, def any) any {
	switch x := d.(type) {
	case pyx.JsonObj:
		if v, ok := pyx.JsonObjGet(x, key); ok {
			return v
		}
		return def
	case nil:
		pyx.PtQFail(".get on None")
	}
	pyx.PtQFail(".get on a value that is not a dict")
	return nil
}
