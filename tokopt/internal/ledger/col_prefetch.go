package ledger

// col_prefetch.go: transcript computations run ahead of a serial caller.
//
// collect and the dashboard read transcripts one after another (each
// ColParseSession: projection + compute, then the caller's own work). A
// ColPrefetch runs the same computations for the next items on a few
// goroutines, so that when the caller reaches an item its result is in a
// memo (ColParseSession's, or the caller's own). Nothing the caller sees
// changes:
//   - a warm-up only fills memos keyed by the file state it read (path, size,
//     mtime): the caller still asks for every item itself, in its own order,
//     and anything not memoized (a file that changed, a failure, an item not
//     warmed yet) it computes itself as before;
//   - a warm-up that panics (a hand-off, a fallback) is dropped: the caller
//     meets the same condition itself, at its own point. Warm-ups run under
//     pyx.Quiet, so the hand-off reason (pyx.Why) is the caller's alone;
//   - an item the caller is about to compute or has passed is not started.
//
// Memory: at most `workers` items run at once, never more than `ahead` items
// past the caller, and the warm-ups hold at most budget bytes of transcript
// between them (a file over the budget is read alone). A warm-up reads its
// files one after another (a transcript, its subagents, another parse of the
// transcript): before each one it trades what it held for that file's size
// (ColPrefetchStep), and it ends there when the prefetch is stopping.

import (
	"os"
	"runtime"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const (
	// ColPrefetchAhead: items warmed past the caller's position at most.
	ColPrefetchAhead = 16
	// ColPrefetchBudget: transcript bytes the running warm-ups may hold
	// between them.
	ColPrefetchBudget = 48 << 20
)

// ColPrefetchWorkers is the number of warm-up goroutines: min(4, GOMAXPROCS-1),
// so the caller keeps a processor of its own. 0 turns the prefetch off.
func ColPrefetchWorkers() int {
	return max(0, min(4, runtime.GOMAXPROCS(0)-1))
}

// ColPrefetch warms items [0, n) ahead of a caller that walks them in order.
type ColPrefetch struct {
	mu      sync.Mutex
	cond    *sync.Cond
	n       int
	next    int   // the next item a worker takes
	reached int   // the item the caller is at (-1 before the first)
	ahead   int   // items allowed past reached
	held    int64 // bytes of the items running
	budget  int64
	stopped bool
	warm    func(i int, step ColPrefetchStep)
	wg      sync.WaitGroup
}

// ColPrefetchStep is what a warm-up calls before each file it reads, with the
// file's size: that size replaces what the warm-up held against the budget
// (waiting while the other warm-ups hold too much for it). False: stop here
// (the prefetch is stopping, or the caller reached the item before its first
// file started); the warm-up then reads nothing more.
type ColPrefetchStep func(bytes int64) bool

// StartColPrefetch starts workers goroutines running warm(i, step) for each
// item. nil when there is nothing to do; every method accepts a nil
// *ColPrefetch.
func StartColPrefetch(n, workers int, warm func(i int, step ColPrefetchStep)) *ColPrefetch {
	if n <= 0 || workers <= 0 {
		return nil
	}
	p := &ColPrefetch{n: n, reached: -1, ahead: ColPrefetchAhead, budget: ColPrefetchBudget, warm: warm}
	p.cond = sync.NewCond(&p.mu)
	for range min(workers, n) {
		p.wg.Add(1)
		go p.work()
	}
	return p
}

// Reached tells the workers the caller is at item i (it computes i itself,
// or takes the warm result): items up to i+ahead may start.
func (p *ColPrefetch) Reached(i int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if i > p.reached {
		p.reached = i
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

// Stop starts no more items and waits for the running ones.
func (p *ColPrefetch) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.stopped = true
	p.cond.Broadcast()
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *ColPrefetch) work() {
	defer p.wg.Done()
	var (
		item    int
		started bool  // the item read a file already
		held    int64 // what this worker holds of p.held
	)
	// step trades held for the next file's bytes. It never waits while it holds
	// anything, so two warm-ups cannot wait on each other.
	step := func(bytes int64) bool {
		w := max(0, min(bytes, p.budget))
		p.mu.Lock()
		defer p.mu.Unlock()
		p.held -= held
		held = 0
		p.cond.Broadcast()
		for !p.stopped && p.held > 0 && p.held+w > p.budget {
			p.cond.Wait()
		}
		if p.stopped || (!started && item <= p.reached) {
			return false
		}
		started = true
		p.held += w
		held = w
		return true
	}
	for {
		p.mu.Lock()
		for !p.stopped && p.next < p.n && p.next > p.reached+p.ahead {
			p.cond.Wait()
		}
		if p.next <= p.reached { // the caller got there first
			p.next = p.reached + 1
		}
		if p.stopped || p.next >= p.n {
			p.mu.Unlock()
			return
		}
		item, started = p.next, false
		p.next++
		p.mu.Unlock()
		func() {
			defer func() { _ = recover() }()         // dropped: the caller meets it itself
			pyx.Quiet(func() { p.warm(item, step) }) // and sets its reason then, not this goroutine
		}()
		p.mu.Lock()
		p.held -= held
		held = 0
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}

// ColPrefetchOK says whether transcript computations may be warmed on other
// goroutines for e: the custom redaction setup loads exactly (otherwise the
// topic step writes a status file and a warning once, which must stay where
// the caller's own run puts them). When it may, the side effects of the
// process's first redaction (the status file, its stderr lines) run here, on
// the caller's goroutine, before any warm-up's topic step could run them.
func ColPrefetchOK(e *store.ColEnv) bool {
	if e == nil || e.Env == nil || ColPrefetchWorkers() == 0 {
		return false
	}
	if _, why := redact.CustomLoad(); why != "" {
		return false
	}
	colRedactFirst(e)
	return true
}

// ColPrefetchSession warms ColParseSession(e, path): its result lands in the
// memo the caller reads. A transcript the memo would not keep (over
// LARGE_BYTES, changing, no cache folder) is left to the caller. True: the
// memo holds a non-empty parse of it.
func ColPrefetchSession(e *store.ColEnv, path string) bool {
	return len(colParseSessionWindow(e, path, "", "", colParsePrefetch)) > 0
}

// ColPrefetchFileSize is the size of the file at path for a ColPrefetchStep
// (0 when it cannot be read: the read that follows fails fast).
func ColPrefetchFileSize(path string) int64 {
	if st, err := os.Stat(path); err == nil {
		return st.Size()
	}
	return 0
}
