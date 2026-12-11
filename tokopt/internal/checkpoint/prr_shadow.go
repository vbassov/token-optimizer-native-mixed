package checkpoint

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PrrShadow is what the shadow measurement writes.
type PrrShadow struct {
	MarkerKey  string
	Marker     pyx.JsonObj // the stored JSON, without its timestamp
	Event      PtCompressionEvent
	Language   string
	Band       string
	ToolOutput []any // the 15 values of the spooled tool_outputs row, timestamp at [8]
}
