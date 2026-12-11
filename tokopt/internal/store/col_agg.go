package store

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ColSafeJSONDict is _safe_json_dict(raw) for a column value.
func ColSafeJSONDict(raw any) pyx.JsonObj {
	if !ColTruthy(raw) {
		return pyx.JsonObj{}
	}
	s, ok := raw.(string)
	if !ok {
		if _, isBlob := raw.([]byte); isBlob {
			ColFail("json_dict_of_blob")
		}
		return pyx.JsonObj{} // json.loads(int/float) raises TypeError: caught
	}
	v, err := pyx.JsonLoads(s)
	if err != nil {
		if err == pyx.ErrPyJSONDecode {
			return pyx.JsonObj{}
		}
		ColFail("json_dict_unsure")
	}
	if o, ok := v.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}
