package main

import (
	"slices"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
)

// dashboardUnits are the units the dashboard registered when it was one flat
// package (recorded before the T5 split). Each registers from an init() in
// internal/analytics, which runs only when the binary links that package.
var dashboardUnits = []string{
	"cache", "coach", "health", "hooks", "manage", "plan", "quality", "runway",
	"savings-closes", "savings-core", "savings-counted", "savings-effect",
	"savings-estimators", "savings-routing", "savings-story", "savings-story-capacity",
	"savings-structural", "session-turns", "small", "small-memory", "small-ttl",
	"snapshot", "trends",
}

// The binary registers every dashboard unit, and every model key has an owner,
// so a full build never falls back with "not ported yet".
func TestBinaryRegistersEveryDashboardUnit(t *testing.T) {
	reg := (&dbcore.DbCtx{}).Registry()
	if got := reg.Ids(); !slices.Equal(got, dashboardUnits) {
		t.Errorf("registered units = %v\nwant %v", got, dashboardUnits)
	}
	if missing := reg.Missing(); len(missing) > 0 {
		t.Errorf("model keys without a unit: %v", missing)
	}
}
