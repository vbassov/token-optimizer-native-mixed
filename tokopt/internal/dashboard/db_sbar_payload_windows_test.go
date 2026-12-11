//go:build windows

package dashboard

import (
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// --no-savings (the band's clock and quality refreshes) leaves the savings block
// out: no cache read and no detached refresh, while the clock and quality keys
// are still answered.
func TestDbSbarPayloadNoSavingsSkipsSavingsBlock(t *testing.T) {
	snIsolate(t)
	c, err := dbcore.DbNewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Without the flag the block runs: no trends.db and no cache say so (and
	// start nothing).
	full := analytics.DbSbarPayload(c, "sess-abc123", nil, false, false)
	if got := pyx.PtQGet(full, "savings_reason", nil); got != analytics.DbSbarNoSavings {
		t.Fatalf("full payload savings_reason = %v, want %q", got, analytics.DbSbarNoSavings)
	}

	lite := analytics.DbSbarPayload(c, "sess-abc123", nil, false, true)
	if got := pyx.PtQGet(lite, "savings_reason", nil); got != analytics.DbSbarNotRequested {
		t.Fatalf("--no-savings savings_reason = %v, want %q", got, analytics.DbSbarNotRequested)
	}
	if got := pyx.PtQGet(lite, "refresh_started", nil); got != false {
		t.Errorf("--no-savings refresh_started = %v", got)
	}
	if got := pyx.PtQGet(lite, "savings", "missing"); got != nil {
		t.Errorf("--no-savings savings = %v", got)
	}
	for _, k := range []string{"quality", "last_request_epoch", "cache_lifetime", "compactWindow"} {
		if !settings.SsObjHas(lite, k) {
			t.Errorf("--no-savings payload lost %q", k)
		}
	}
}
