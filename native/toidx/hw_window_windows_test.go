package main

import "testing"

// _utc_naive keeps a naive value as it reads.
func TestHwUTCNaiveTimestamp(t *testing.T) {
	naive, ok1 := avUTCNaiveUS(nil, "2026-01-02T03:04:05.5")
	aware, ok2 := avUTCNaiveUS(nil, "2026-01-02T05:04:05.500000+02:00")
	if !ok1 || !ok2 || naive != aware {
		t.Errorf("naive %d (%v), aware %d (%v)", naive, ok1, aware, ok2)
	}
}

// The settings.json env block must not reach recommend's current window.
func TestHwSettingsOnlyWindow(t *testing.T) {
	settings := pyObj{{"env", pyObj{{avEnvWindow, "150000"}}}}
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != ptQCompactWindow1MDefault {
		t.Errorf("env block read: %d", got)
	}
	settings = append(settings, pyKV{"autoCompactWindow", "400000"})
	if got := avSettingsOnlyWindow("claude-opus-5-5[1m]", settings); got != 400000 {
		t.Errorf("top-level window: %d", got)
	}
}
