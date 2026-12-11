package main

// legacy.go: the binary's former name and former folder, the one place code
// may spell them. Older installs wrote them into users' settings, hook lines,
// the daemon's Scheduled Task, process names and the cache folder; the
// recognisers and the migrations build their patterns from these constants.
// rp_shipped_hooks.go keeps the Python-era hook lines verbatim (data).
// legacy_test.go fails when either appears anywhere else in the repo.

import "path/filepath"

// legacyBinDirRel is the binary's folder under the plugin root up to 6.0.x
// (<root>/native/bin), before pluginExeRel. Lines in settings.json, the
// smart-compact hooks and the daemon's task still name it: the recognisers
// accept it and the SessionStart heals re-point it (ss_exe_layout.go).
const legacyBinDirRel = "native/bin"

// legacyExeRel is the binary under the plugin root up to 6.0.x.
const legacyExeRel = legacyBinDirRel + "/tokopt.exe"

// legacyPluginExe is root's binary in the former layout.
func legacyPluginExe(root string) string {
	return filepath.Join(root, filepath.FromSlash(legacyExeRel))
}

const (
	// LegacyBinName is the binary's name before it became tokopt.
	LegacyBinName = "toidx"
	// LegacyLauncher is the front-door launcher older hooks.json lines named.
	LegacyLauncher = "hooks/" + LegacyBinName + "-launch.sh"
	// legacyCacheDirName is <snapshot>/<name>, the cache folder before
	// <snapshot>/tokopt (cache_root_windows.go moves it).
	legacyCacheDirName = LegacyBinName
)
