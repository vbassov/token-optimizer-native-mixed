//go:build windows

package analytics

// Ported from upstream tests/test_handover_same_era.py (a2fb843c): handover
// re-work is compared within a month, then pooled, and floored only at the end
// (by dbSvEstHandover). All data is invented.

import "testing"

// seSessions adds n restored ("r") and baseline ("b") sessions of one month.
func seSessions(out []dbSvEstSession, month string, restored, baseline []int64) []dbSvEstSession {
	for arm, values := range map[string][]int64{"r": restored, "b": baseline} {
		for i, w := range values {
			out = append(out, dbSvEstSession{stem: month + "-" + arm + string(rune('a'+i)), month: month, waste: w})
		}
	}
	return out
}

func seRepeat(v int64, n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func seRestored(stem string) bool { return len(stem) > 8 && stem[8] == 'r' }

func TestSameEraPooling(t *testing.T) {
	cases := []struct {
		name         string
		sessions     []dbSvEstSession
		total        float64
		nT, nB       int64
		floorsToZero bool
	}{
		{
			// Each month the arms are equal. Pooled over both months the restored
			// sessions look better, only because most of them fall in the cheap month.
			name: "an era difference is not credited",
			sessions: seSessions(seSessions(nil, "2026-10", seRepeat(900, 3), seRepeat(900, 9)),
				"2026-11", seRepeat(100, 9), seRepeat(100, 3)),
			total: 0, nT: 12, nB: 12,
		},
		{
			// Oct: 3 restored, gap 1000 - 400 = +600. Nov: 4 restored, gap 100 - 300 = -200.
			name: "signed month gaps are pooled by restored sessions",
			sessions: seSessions(seSessions(nil, "2026-10", seRepeat(400, 3), seRepeat(1000, 5)),
				"2026-11", seRepeat(300, 4), seRepeat(100, 3)),
			total: 3*600 - 4*200, nT: 7, nB: 8,
		},
		{
			name: "a negative total stays negative for the caller to floor",
			sessions: seSessions(seSessions(nil, "2026-10", seRepeat(400, 3), seRepeat(1000, 5)),
				"2026-11", seRepeat(1000, 4), seRepeat(100, 3)),
			total: 3*600 - 4*900, nT: 7, nB: 8, floorsToZero: true,
		},
		{
			name: "a month below the minimum in either arm is left out",
			sessions: seSessions(seSessions(nil, "2026-10", seRepeat(0, 2), seRepeat(9000, 8)),
				"2026-11", seRepeat(100, 3), seRepeat(300, 3)),
			total: 600, nT: 3, nB: 3,
		},
		{
			name: "no month qualifies",
			sessions: seSessions(seSessions(nil, "2026-10", seRepeat(0, 2), seRepeat(9000, 8)),
				"2026-11", seRepeat(0, 2), seRepeat(9000, 8)),
			total: 0, nT: 0, nB: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			total, nT, nB := dbSvEstSameEra(c.sessions, seRestored, 3)
			if total != c.total || nT != c.nT || nB != c.nB {
				t.Errorf("got (%v, %d, %d), want (%v, %d, %d)", total, nT, nB, c.total, c.nT, c.nB)
			}
			if c.floorsToZero != (total < 0) {
				t.Errorf("total %v: floors to zero = %v, want %v", total, total < 0, c.floorsToZero)
			}
		})
	}
}

func TestMonthWasteKeepsTheMonthAndTheLastRowOfAStem(t *testing.T) {
	got := dbSvEstMonthWaste([][]any{
		{"/x/a.jsonl", int64(5), "2026-10-10"},
		{"/x/b.jsonl", int64(7), "2026-11-02"},
		{"/x/a.jsonl", int64(9), "2026-12-01"},
		{nil, int64(1), "2026-12-01"}, // Path(None) raises: skipped
	})
	want := []dbSvEstSession{{"a", "2026-12", 9}, {"b", "2026-11", 7}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: got %v, want %v", i, got[i], want[i])
		}
	}
}
