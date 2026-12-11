//go:build windows

package ledger

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// McSettingsForWrite is _read_settings_for_write(allow_missing=True).
func McSettingsForWrite(c *settings.SsCtx) (pyx.JsonObj, bool) {
	path := settings.SsSettingsPath(c)
	if quality.PtQExists(path) {
		return settings.SsSettingsReadForWrite(c)
	}
	c.Settings.Snapshot = &settings.SsSettingsSnapshot{Path: settings.SsResolveLoose(path), Base: pyx.JsonObj{}}
	return pyx.JsonObj{}, true
}
