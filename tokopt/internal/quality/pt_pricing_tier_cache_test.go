package quality

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// PricingTier is cached per config file (path, size, mtime); a change made
// while the process lives must still be seen.
func TestPricingTierCacheSeesConfigChanges(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	e := &platform.Env{Lookup: func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
			return dir, true
		}
		return "", false
	}}
	write := func(body string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(cfg, at, at); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		for i := 0; i < 2; i++ { // the second call is the cached one
			if got := PricingTier(e); got != want {
				t.Fatalf("pricingTier() = %q, want %q", got, want)
			}
		}
	}
	write(`{"pricing_tier":"bedrock"}`, time.Hour)
	check("bedrock")
	write(`{"pricing_tier":"vertex-global"}`, time.Hour) // another size
	check("vertex-global")
	write(`{"pricing_tier":"vertex-regional"}`, 2*time.Hour) // another size and time
	check("vertex-regional")
	write(`{"pricing_tier":"bedrocx"}`, time.Hour) // unknown tier, falls back
	check("anthropic")
	write(`{"pricing_tier":"bedrock"}`, 0) // same size as before, rewritten just now
	check("bedrock")
	write(`{"pricing_tier":"bedrocx"}`, 0) // and again within the same second
	check("anthropic")
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	check("anthropic") // the absent file is cached...
	ptTierCache.Lock()
	absent := ptTierCache.have && ptTierCache.sig.absent
	ptTierCache.Unlock()
	if !absent {
		t.Fatal("a missing config.json was not cached")
	}
	write(`{"pricing_tier":"bedrock"}`, time.Hour) // ...and creating it is seen
	check("bedrock")
}
