//go:build windows

package analytics

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// McOurCompactCommands is the four smart-compact hooks, run by the binary, in
// mcCompactEvents order.
func McOurCompactCommands(root string) []string {
	return McCompactCommandsFor(settingspkg.RpBinPath(root))
}

func McCompactCommandsFor(exe string) []string {
	bin := settingspkg.SsHHealSh(exe)
	head := "[ -r " + bin + " ] || exit 0; " + bin + " "
	return []string{head + "compact-capture --trigger auto", head + "compact-restore",
		head + "compact-capture --trigger stop", head + "compact-capture --trigger end"}
}

// mcLegacyCompactExe is root's binary in the 6.0.x layout as those releases
// wrote it into a compact line (resolved, like settings.RpBinPath): the file may be
// gone, so the root is resolved when the binary is not.
func mcLegacyCompactExe(root string) string {
	if real, ok := platform.ResolveExisting(platform.LegacyPluginExe(root)); ok {
		return real
	}
	if real, ok := platform.ResolveExisting(root); ok {
		return platform.LegacyPluginExe(real)
	}
	return platform.LegacyPluginExe(root)
}

// McIsOurCompact reports a hook command exactly as this install wrote it,
// under the binary's current or former name (LegacyBinName), in the current
// layout or the 6.0.x one (platform.LegacyExeRel). Only script installs write these
// lines, so the folder is the same before and after the rename.
func McIsOurCompact(root, cmd string) bool {
	cmd = strings.TrimSuffix(cmd, " --new-session-only")
	cmd = strings.ReplaceAll(cmd, "/"+platform.LegacyBinDirRel+"/"+platform.LegacyBinName+".exe", "/"+platform.LegacyExeRel)
	if settingspkg.ContainsStr(McOurCompactCommands(root), cmd) {
		return true
	}
	return root != "" && settingspkg.ContainsStr(McCompactCommandsFor(mcLegacyCompactExe(root)), cmd)
}
