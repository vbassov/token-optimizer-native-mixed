package quality

import (
	"os"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX of 0 or less means no limit: not one
// line of the event log may be cut.
func TestPtCheckpointEventMaxZeroKeepsTheLog(t *testing.T) {
	for _, limit := range []string{"0", "-5"} {
		e := &platform.Env{CacheDir: t.TempDir(), Lookup: func(string) (string, bool) { return limit, true }}
		log := strings.Repeat("{}\n", 1500)
		if err := os.WriteFile(CheckpointEventLog(e), []byte(log), 0o666); err != nil {
			t.Fatal(err)
		}
		RotateCheckpointEvents(e, false)
		got, err := os.ReadFile(CheckpointEventLog(e))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != log {
			t.Errorf("limit %s: log changed from %d to %d bytes", limit, len(log), len(got))
		}
	}
}
