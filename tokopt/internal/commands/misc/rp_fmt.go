package cmdmisc

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// RpGet is d.get(key, def) on a dict (pyx.Dict); a value that is not a dict
// raises AttributeError in Python: hand off.
func RpGet(d any, key string, def any) any {
	switch x := d.(type) {
	case pyx.Dict:
		if v, ok := pyx.DictGet(x, key); ok {
			return v
		}
		return def
	case nil:
		pyx.Fail(".get on None")
	}
	pyx.Fail(".get on a value that is not a dict")
	return nil
}
