package analytics

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var UpsColdModelRe = pyx.LazyRe(`^[A-Za-z0-9_.:@/-]{1,160}$`)
