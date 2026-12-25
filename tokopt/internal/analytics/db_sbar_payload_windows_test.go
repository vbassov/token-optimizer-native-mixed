package analytics

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// A cache of another schema holds totals the plugin's own notes were not taken off: it is
// no cache at all, while one this version wrote is read back.
func TestStatusBarIgnoresACacheOfAnotherSchema(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	c, err := dbcore.NewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, name := range []string{"global.json", "global-pending-1.json", "sess-abc123.json"} {
		testkit.WriteFile(t, filepath.Join(dbSBDir(c), name),
			`{"schema": 1, "computed_at": 4000000000.0, "savings": {"savings_headline": {"usd_30d": 9999.0}}}`)
	}
	if cached, ok := dbStatusBarReadCache(c); ok {
		t.Fatalf("read %v", cached)
	}
	if err := dbStatusBarWriteCache(c, pyx.Dict{{K: "total_30d_usd", V: -3.0}}, "", nil); err != nil {
		t.Fatal(err)
	}
	cached, ok := dbStatusBarReadCache(c)
	savings, _ := pyx.DictGetOr(cached, "savings", nil).(pyx.Dict)
	if usd, _ := pyx.NumOf(pyx.DictGetOr(savings, "total_30d_usd", nil)); !ok || usd.Float() != -3 {
		t.Errorf("read back %v, %v", cached, ok)
	}
}

// --no-savings (the band's clock and quality refreshes) leaves the savings block
// out: no cache read and no detached refresh, while the clock and quality keys
// are still answered.
func TestDbSbarPayloadNoSavingsSkipsSavingsBlock(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	c, err := dbcore.NewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Without the flag the block runs: no trends.db and no cache say so (and
	// start nothing).
	full := DbSbarPayload(c, "sess-abc123", nil, false, false)
	if got := pyx.DictGetOr(full, "savings_reason", nil); got != DbSbarNoSavings {
		t.Fatalf("full payload savings_reason = %v, want %q", got, DbSbarNoSavings)
	}

	lite := DbSbarPayload(c, "sess-abc123", nil, false, true)
	if got := pyx.DictGetOr(lite, "savings_reason", nil); got != DbSbarNotRequested {
		t.Fatalf("--no-savings savings_reason = %v, want %q", got, DbSbarNotRequested)
	}
	if got := pyx.DictGetOr(lite, "refresh_started", nil); got != false {
		t.Errorf("--no-savings refresh_started = %v", got)
	}
	if got := pyx.DictGetOr(lite, "savings", "missing"); got != nil {
		t.Errorf("--no-savings savings = %v", got)
	}
	for _, k := range []string{"quality", "last_request_epoch", "cache_lifetime", "compactWindow"} {
		if !settings.SsObjHas(lite, k) {
			t.Errorf("--no-savings payload lost %q", k)
		}
	}
}
