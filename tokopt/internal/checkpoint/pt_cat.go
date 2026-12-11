package checkpoint

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptCompactMarkers = [][]byte{[]byte("compact_boundary"), []byte("isCompactSummary"), []byte("microcompact_boundary"),
	[]byte("clear_tool_uses"), []byte("client_cut_tool_uses")}

func ptHasCompactMarker(b []byte) bool {
	for _, m := range ptCompactMarkers {
		if bytes.Contains(b, m) {
			return true
		}
	}
	return false
}

// ptNonnegInt is compact_markers._nonneg_int; ok=false for values whose int()
// this port does not follow (a str, a float, a container).
func ptNonnegInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil, bool:
		return 0, true
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return 0, false
		}
		n, err := strconv.ParseInt(pyx.IntRepr(x), 10, 64)
		if err != nil {
			return 0, false
		}
		return max(0, n), true
	}
	return 0, false
}

func BytesValidUTF8(b []byte) bool { return strings.ToValidUTF8(string(b), "�") == string(b) }
