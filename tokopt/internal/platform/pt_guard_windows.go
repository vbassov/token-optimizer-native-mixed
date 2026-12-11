package platform

import (
	"os"
	"time"
)

// PtOpenGuard: no fcntl (Windows), session_store_guard connects without a guard.
func PtOpenGuard(string, time.Duration) (*os.File, error) { return nil, nil }
