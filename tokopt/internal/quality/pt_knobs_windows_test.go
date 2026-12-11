package quality

import (
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// A bad or huge retention setting must not prune more than the default would:
// invalid text keeps the default, a huge number keeps everything.
func TestPtRetentionKnobsNeverPruneMore(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	old := PtQCheckpoint{Path: `C:\x\s-a.md`, Filename: "s-a.md", Created: now.AddDate(-1, 0, 0), Mtime: now.AddDate(-1, 0, 0)}
	pruned := func(days string) int {
		e := &platform.Env{Now: now, Lookup: func(k string) (string, bool) {
			if k == "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS" {
				return days, true
			}
			return "", false
		}}
		return len(checkpointsToPrune(e, []PtQCheckpoint{old}))
	}
	for _, huge := range []string{"200000", "700000000", "99999999999999999999"} {
		if n := pruned(huge); n != 0 {
			t.Errorf("RETENTION_DAYS=%s prunes %d", huge, n)
		}
	}
	if n, def := pruned("soon"), pruned(""); n != def {
		t.Errorf("invalid RETENTION_DAYS prunes %d, the default %d", n, def)
	}
}
