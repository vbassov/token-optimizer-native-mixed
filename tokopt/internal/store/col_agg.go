package store

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ColSafeJSONDict is _safe_json_dict(raw) for a column value.
func ColSafeJSONDict(raw any) pyx.Dict {
	if !ColTruthy(raw) {
		return pyx.Dict{}
	}
	s, ok := raw.(string)
	if !ok {
		if _, isBlob := raw.([]byte); isBlob {
			ColFail("json_dict_of_blob")
		}
		return pyx.Dict{} // json.loads(int/float) raises TypeError: caught
	}
	v, err := pyx.Loads(s)
	if err != nil {
		if err == pyx.ErrPyJSONDecode {
			return pyx.Dict{}
		}
		ColFail("json_dict_unsure")
	}
	if o, ok := v.(pyx.Dict); ok {
		return o
	}
	return pyx.Dict{}
}
