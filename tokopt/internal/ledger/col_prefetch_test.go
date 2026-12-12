package ledger

import (
	"sync"
	"sync/atomic"
	"testing"
)

// The prefetch never runs an item more than ColPrefetchAhead past the
// caller, drops a panicking warm-up, and Stop waits for the running ones.
func TestColPrefetchStaysAheadOfTheCaller(t *testing.T) {
	const n = 200
	var mu sync.Mutex
	reached := -1
	var warmed [n]atomic.Bool
	var bad atomic.Value
	p := StartColPrefetch(n, 4, func(int) int64 { return 1 }, func(i int) {
		mu.Lock()
		r := reached
		mu.Unlock()
		if i > r+ColPrefetchAhead {
			bad.Store(i)
		}
		warmed[i].Store(true)
		if i%7 == 0 {
			panic("dropped")
		}
	})
	for i := range n {
		mu.Lock()
		reached = i
		mu.Unlock()
		p.Reached(i)
	}
	p.Stop()
	if v := bad.Load(); v != nil {
		t.Fatalf("item %v warmed outside the caller's window", v)
	}
	running := false
	p.mu.Lock()
	running = p.held != 0
	p.mu.Unlock()
	if running {
		t.Fatal("Stop returned with warm-ups still holding their budget")
	}
}

// A warm-up over the byte budget runs alone; nothing deadlocks.
func TestColPrefetchBudgetRunsBigItemsAlone(t *testing.T) {
	var cur, peak atomic.Int64
	p := StartColPrefetch(12, 4, func(i int) int64 {
		if i%3 == 0 {
			return ColPrefetchBudget * 2
		}
		return ColPrefetchBudget / 8
	}, func(i int) {
		w := int64(ColPrefetchBudget / 8)
		if i%3 == 0 {
			w = ColPrefetchBudget
		}
		if v := cur.Add(w); v > peak.Load() {
			peak.Store(v)
		}
		for range 1000 {
			_ = i * i
		}
		cur.Add(-w)
	})
	p.Stop()
	if peak.Load() > ColPrefetchBudget {
		t.Fatalf("warm-ups held %d bytes at once, budget %d", peak.Load(), int64(ColPrefetchBudget))
	}
}
