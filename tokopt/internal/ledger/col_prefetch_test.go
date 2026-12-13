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
	p := StartColPrefetch(n, 4, func(i int, step ColPrefetchStep) {
		if !step(1) {
			return
		}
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

// The files the warm-ups read hold at most the byte budget between them; a
// file over the budget is read alone; nothing deadlocks.
func TestColPrefetchBudgetRunsBigItemsAlone(t *testing.T) {
	const n = 12
	var cur, peak atomic.Int64
	var done sync.WaitGroup
	done.Add(n)
	p := StartColPrefetch(n, 4, func(i int, step ColPrefetchStep) {
		defer done.Done()
		for f := range 3 { // a transcript and two subagents
			w := int64(ColPrefetchBudget / 8)
			if (i+f)%3 == 0 {
				w = ColPrefetchBudget * 2
			}
			if !step(w) {
				t.Errorf("item %d file %d refused", i, f)
				return
			}
			w = min(w, ColPrefetchBudget)
			v := cur.Add(w)
			for old := peak.Load(); v > old && !peak.CompareAndSwap(old, v); old = peak.Load() {
			}
			for range 1000 {
				_ = i * f
			}
			cur.Add(-w)
		}
	})
	done.Wait() // the caller never moves: every item is within reach
	p.Stop()
	if peak.Load() > ColPrefetchBudget {
		t.Fatalf("warm-ups held %d bytes at once, budget %d", peak.Load(), int64(ColPrefetchBudget))
	}
}

// Once Stop is called a warm-up reads no further file.
func TestColPrefetchStopEndsAWarmUp(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var second atomic.Bool
	p := StartColPrefetch(1, 1, func(i int, step ColPrefetchStep) {
		if !step(1) {
			return
		}
		close(started)
		<-release
		second.Store(step(1))
	})
	<-started
	stopped := make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	for {
		p.mu.Lock()
		s := p.stopped
		p.mu.Unlock()
		if s {
			break
		}
	}
	close(release)
	<-stopped
	if second.Load() {
		t.Fatal("a warm-up read another file after Stop")
	}
}
