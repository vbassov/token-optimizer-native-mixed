package main

import "testing"

// The settings.json env block must not reach recommend's current window.
func TestHwSettingsOnlyWindow(t *testing.T) {
	settings := jsonObj{{"env", jsonObj{{avEnvWindow, "150000"}}}}
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != ptQCompactWindow1MDefault {
		t.Errorf("env block read: %d", got)
	}
	settings = append(settings, jsonKV{"autoCompactWindow", "400000"})
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != 400000 {
		t.Errorf("top-level window: %d", got)
	}
}
