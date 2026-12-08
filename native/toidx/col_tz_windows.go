//go:build windows

package main

// colTZWall is the local wall time (seconds read as UTC) the C runtime gives
// time.localtime() when TZ is set to a non-empty value, which it reads itself
// (mtWall, mt_crttz_windows.go). nil when TZ is unset or empty: the C runtime
// then asks Windows for the zone, which is Go's time.Local.
func colTZWall(tz string, set bool) func(int64) int64 {
	if !set || tz == "" {
		return nil
	}
	return func(u int64) int64 { return mtWall(u, tz, true) }
}
