//go:build windows

package hookmisc

import (
	"testing"
	"time"
)

// Each rebuild a flush starts costs a full dashboard build: at most one per
// 10 minutes, and none when nothing changed.
func TestFlDashRebuildDue(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	var zero time.Time
	cases := []struct {
		name                    string
		built, spawned, changed time.Time
		want                    bool
	}{
		{"no page, never spawned", zero, zero, zero, true},
		{"no page, spawned 2 min ago", zero, ago(2 * time.Minute), zero, false},
		{"no page, spawned 11 min ago", zero, ago(11 * time.Minute), zero, true},
		{"built 5 min ago, data newer", ago(5 * time.Minute), zero, ago(time.Minute), false},
		{"built 15 min ago, data newer", ago(15 * time.Minute), zero, ago(time.Minute), true},
		{"built 15 min ago, data older", ago(15 * time.Minute), zero, ago(20 * time.Minute), false},
		{"built 15 min ago, data same", ago(15 * time.Minute), zero, ago(15 * time.Minute), false},
		{"built 15 min ago, no trends.db", ago(15 * time.Minute), zero, zero, false},
		{"built 15 min ago, spawned 3 min ago", ago(15 * time.Minute), ago(3 * time.Minute), ago(time.Minute), false},
		{"built 1 h ago, spawned 30 min ago, data newer", ago(time.Hour), ago(30 * time.Minute), ago(time.Minute), true},
		{"page time in the future", now.Add(time.Hour), zero, now, false},
		{"spawn time in the future", ago(time.Hour), now.Add(time.Hour), now, false},
		{"exactly 10 min", ago(10 * time.Minute), zero, ago(time.Minute), true},
	}
	for _, tc := range cases {
		if got := flDashRebuildDue(now, tc.built, tc.spawned, tc.changed); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
