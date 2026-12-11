//go:build windows

package hookmisc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
)

// When the budget ends first, "stop_flush" names the step that was running and
// the deadline exit runs once (in production it ends the process).
func TestFlushBudgetExitNamesRunningStep(t *testing.T) {
	home, snap := t.TempDir(), t.TempDir()
	saved := checkpoint.PtDeadlineExit
	t.Cleanup(func() { checkpoint.PtDeadlineExit = saved })
	exits := 0
	checkpoint.PtDeadlineExit = func() { exits++ }

	release := make(chan struct{})
	c := &flCtx{home: home, snap: snap, budget: 50 * time.Millisecond, steps: []flStep{
		{"collect", func() {}},
		{"dashboard", func() { <-release }},
		{"checkpoint", func() {}},
	}}
	done := make(chan struct{})
	go func() { c.run(); close(done) }()

	statusPath := filepath.Join(home, "token-optimizer", "hook-status.json")
	var result string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, err := os.ReadFile(statusPath)
		if err != nil {
			continue
		}
		var st map[string]struct {
			Result string `json:"result"`
		}
		if json.Unmarshal(data, &st) == nil && st["stop_flush"].Result != "" {
			result = st["stop_flush"].Result
			break
		}
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after the budget exit")
	}
	if want := flResultBudget + "dashboard"; result != want {
		t.Fatalf("stop_flush = %q, want %q", result, want)
	}
	if exits != 1 {
		t.Fatalf("deadline exit ran %d times, want 1", exits)
	}
	// The lock was released: the next worker gets it.
	lock := flAcquireLock(snap)
	if lock == nil {
		t.Fatal("flush lock still held")
	}
	lock.release()
}
