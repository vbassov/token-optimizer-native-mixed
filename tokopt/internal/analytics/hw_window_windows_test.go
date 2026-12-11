package analytics

import (
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The settings.json env block must not reach recommend's current window.
func TestHwSettingsOnlyWindow(t *testing.T) {
	settings := pyx.JsonObj{{K: "env", V: pyx.JsonObj{{K: AvEnvWindow, V: "150000"}}}}
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != quality.PtQCompactWindow1MDefault {
		t.Errorf("env block read: %d", got)
	}
	settings = append(settings, pyx.JsonKV{K: "autoCompactWindow", V: "400000"})
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != 400000 {
		t.Errorf("top-level window: %d", got)
	}
}
