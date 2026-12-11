package platform

import (
	"time"
)

// PtNow is time.time().
func PtNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }
