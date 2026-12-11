//go:build windows

package platform

// ColTZWall is the local wall time (seconds read as UTC) the C runtime gives
// time.localtime() when TZ is set to a non-empty value, which it reads itself
// (MtWall, mt_crttz_windows.go). nil when TZ is unset or empty: the C runtime
// then asks Windows for the zone, which is Go's time.Local.
func ColTZWall(tz string, set bool) func(int64) int64 {
	if !set || tz == "" {
		return nil
	}
	return func(u int64) int64 { return MtWall(u, tz, true) }
}
