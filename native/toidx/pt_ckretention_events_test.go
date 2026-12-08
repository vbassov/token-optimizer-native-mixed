package main

import (
	"os"
	"strings"
	"testing"
)

// TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX of 0 or less means no limit: not one
// line of the event log may be cut.
func TestPtCheckpointEventMaxZeroKeepsTheLog(t *testing.T) {
	for _, limit := range []string{"0", "-5"} {
		e := &ptQEnv{cacheDir: t.TempDir(), lookup: func(string) (string, bool) { return limit, true }}
		log := strings.Repeat("{}\n", 1500)
		if err := os.WriteFile(e.checkpointEventLog(), []byte(log), 0o666); err != nil {
			t.Fatal(err)
		}
		e.rotateCheckpointEvents(false)
		got, err := os.ReadFile(e.checkpointEventLog())
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != log {
			t.Errorf("limit %s: log changed from %d to %d bytes", limit, len(log), len(got))
		}
	}
}
