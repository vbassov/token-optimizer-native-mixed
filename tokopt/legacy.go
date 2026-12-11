package main

// legacy.go: the binary's former name, the one place code may spell it.
// Older installs wrote it into users' settings, hook lines, process names and
// the cache folder; the recognisers and the migrations build their patterns
// from these constants. rp_shipped_hooks.go keeps the Python-era hook lines
// verbatim (data). legacy_test.go fails when the name appears anywhere else
// in the repo.

const (
	// LegacyBinName is the binary's name before it became tokopt.
	LegacyBinName = "toidx"
	// LegacyLauncher is the front-door launcher older hooks.json lines named.
	LegacyLauncher = "hooks/" + LegacyBinName + "-launch.sh"
	// legacyCacheDirName is <snapshot>/<name>, the cache folder before
	// <snapshot>/tokopt (cache_root_windows.go moves it).
	legacyCacheDirName = LegacyBinName
)
