//go:build !windows

package main

// colTZWall: the C runtime's reading of TZ is ported for Windows only.
func colTZWall(tz string, set bool) func(int64) int64 {
	if set {
		colFail("tz_env_set")
	}
	return nil
}
