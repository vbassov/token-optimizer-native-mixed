package collect

// col_prefetch.go: the per-file loop of ColCore reads each new transcript
// three ways before it writes (the session parse of the file and of its
// subagents, and the quality parse of the stale-waste count), one file after
// another. A ledger.ColPrefetch runs those reads for the next files on a few
// goroutines while the loop writes the current one: the session parses land
// in ColParseSession's memo, the stale-waste counts in colStaleMemo, each
// keyed by the file state it read. The loop still asks for everything itself,
// in its order, and computes what is not there (ledger/col_prefetch.go).

import (
	"os"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// colStaleEntry is one prefetched stale-waste count: done closes when the
// count is known or the prefetch gave up (ok=false).
type colStaleEntry struct {
	done        chan struct{}
	size, mtime int64
	waste       int64
	ok          bool
}

var colStaleMemo struct {
	mu sync.Mutex
	m  map[string]*colStaleEntry
}

// colStaleClaim registers the stale-waste count of path as being computed
// (nil when it already is): the loop waits for it instead of computing it
// twice. The caller fills it with colStalePrefetch, which closes it.
func colStaleClaim(path string) *colStaleEntry {
	en := &colStaleEntry{done: make(chan struct{})}
	colStaleMemo.mu.Lock()
	defer colStaleMemo.mu.Unlock()
	if colStaleMemo.m == nil {
		colStaleMemo.m = map[string]*colStaleEntry{}
	}
	if _, dup := colStaleMemo.m[path]; dup {
		return nil
	}
	colStaleMemo.m[path] = en
	return en
}

// colStalePrefetch computes colSessionStaleWasteTokens(e, path) into en,
// keeping it only when the file kept one size and mtime throughout. A
// transcript over LARGE_BYTES is left to the loop, and so is one when step
// refuses (the prefetch is stopping).
func colStalePrefetch(e *store.ColEnv, path string, en *colStaleEntry, step ledger.ColPrefetchStep) {
	defer close(en.done)
	before, err := os.Stat(path)
	if err != nil || before.Size() > transcript.LargeBytes || !step(before.Size()) {
		return
	}
	qd, reason, raised, ok := quality.ParseJSONLForQualityLenient(e.Env, path)
	after, err := os.Stat(path)
	if !ok || err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return
	}
	var waste int64
	if !raised && reason == "" && qd != nil {
		_, _, waste = quality.PtDetectStaleReads(qd)
	}
	en.size, en.mtime, en.waste, en.ok = before.Size(), before.ModTime().UnixNano(), waste, true
}

// colStalePrefetched is the prefetched count of path when the file still has
// the size and mtime it was computed at (waiting for one still running).
func colStalePrefetched(path string) (int64, bool) {
	colStaleMemo.mu.Lock()
	en := colStaleMemo.m[path]
	delete(colStaleMemo.m, path)
	colStaleMemo.mu.Unlock()
	if en == nil {
		return 0, false
	}
	<-en.done
	if !en.ok {
		return 0, false
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() != en.size || st.ModTime().UnixNano() != en.mtime {
		return 0, false
	}
	return en.waste, true
}

// colSkillsEntry is one prefetched colExtractSkillsAndAgentsFromSubagent
// result, handed to the first caller that asks for it.
type colSkillsEntry struct {
	done           chan struct{}
	size, mtime    int64
	skills, agents pyx.Dict
	ok             bool
}

var colSkillsMemo struct {
	mu sync.Mutex
	m  map[string]*colSkillsEntry // nil: no prefetch running
}

// colSkillsPrefetch reads the skills and agents of the subagent transcript
// path ahead of the loop; kept only when the file kept one size and mtime
// throughout and the read raised nothing.
func colSkillsPrefetch(e *store.ColEnv, path string) {
	en := &colSkillsEntry{done: make(chan struct{})}
	colSkillsMemo.mu.Lock()
	_, dup := colSkillsMemo.m[path]
	if colSkillsMemo.m == nil || dup {
		colSkillsMemo.mu.Unlock()
		return
	}
	colSkillsMemo.m[path] = en
	colSkillsMemo.mu.Unlock()
	defer close(en.done)
	defer func() { _ = recover() }() // a hand-off: left to the loop
	before, err := os.Stat(path)
	if err != nil || before.Size() > transcript.LargeBytes {
		return // a large one goes through the transcript index: left to the loop
	}
	skills, agents := colExtractSkillsAndAgentsRead(e, path)
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return
	}
	en.size, en.mtime, en.skills, en.agents, en.ok = before.Size(), before.ModTime().UnixNano(), skills, agents, true
}

// colSkillsPrefetched is the prefetched result for path when the file still
// has the size and mtime it was read at (waiting for one still running). The
// caller owns it.
func colSkillsPrefetched(path string) (skills, agents pyx.Dict, ok bool) {
	colSkillsMemo.mu.Lock()
	en := colSkillsMemo.m[path]
	delete(colSkillsMemo.m, path)
	colSkillsMemo.mu.Unlock()
	if en == nil {
		return nil, nil, false
	}
	<-en.done
	if !en.ok {
		return nil, nil, false
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() != en.size || st.ModTime().UnixNano() != en.mtime {
		return nil, nil, false
	}
	return en.skills, en.agents, true
}

// colLoopPrefetch maps the loop's file indices to the prefetch's items.
type colLoopPrefetch struct {
	p       *ledger.ColPrefetch
	upTo    []int // upTo[i]: items whose file index is <= i
	stopped bool
}

// colStartLoopPrefetch starts the prefetch of the files the loop will likely
// parse: not in the collected snapshot (or in it but changed since), not a
// stale usage row, and small enough to share the memory budget. A guess only:
// the loop decides for itself, and a file it skips was just warmed for nothing.
func colStartLoopPrefetch(e *store.ColEnv, files []ColFile, rows *colCollectedRows, stale map[string]bool) *colLoopPrefetch {
	if rows == nil || DepParseSession == nil || !ledger.ColPrefetchOK(e) {
		return nil
	}
	ok := true
	func() {
		defer func() {
			if recover() != nil {
				ok = false
			}
		}()
		// Cached on e.Env the first time; done here so no warm-up fills it.
		quality.DetectContextWindow(e.Env)
	}()
	if !ok {
		return nil
	}
	colSkillsMemo.mu.Lock()
	colSkillsMemo.m = map[string]*colSkillsEntry{}
	colSkillsMemo.mu.Unlock()
	lp := &colLoopPrefetch{upTo: make([]int, len(files))}
	var items []int
	for i, f := range files {
		if f.size <= ledger.ColPrefetchBudget && colLikelyNew(e, rows, f, stale) {
			items = append(items, i)
		}
		lp.upTo[i] = len(items)
	}
	lp.p = ledger.StartColPrefetch(len(items), ledger.ColPrefetchWorkers(),
		func(k int, step ledger.ColPrefetchStep) {
			f := files[items[k]]
			en := colStaleClaim(f.Path) // claimed first: the loop waits for it rather than parse twice
			parsed := false
			func() {
				defer func() { _ = recover() }() // left to the loop
				if !step(f.size) {
					return
				}
				parsed = ledger.ColPrefetchSession(e, f.Path)
				for _, s := range FindSubagentJSONL(f.Path) {
					if !step(ledger.ColPrefetchFileSize(s)) {
						return
					}
					ledger.ColPrefetchSession(e, s)
					colSkillsPrefetch(e, s)
				}
			}()
			if en == nil {
				return
			}
			if !parsed {
				// The loop counts stale waste only for a transcript that parses
				// to something; a failed or empty parse is left to it.
				close(en.done)
				return
			}
			colStalePrefetch(e, f.Path, en, step)
		})
	if lp.p == nil {
		colDropPrefetched()
		return nil
	}
	return lp
}

// colDropPrefetched forgets what the prefetch left unread.
func colDropPrefetched() {
	colStaleMemo.mu.Lock()
	colStaleMemo.m = nil
	colStaleMemo.mu.Unlock()
	colSkillsMemo.mu.Lock()
	colSkillsMemo.m = nil
	colSkillsMemo.mu.Unlock()
}

// colLikelyNew guesses whether the loop will parse f.
func colLikelyNew(e *store.ColEnv, rows *colCollectedRows, f ColFile, stale map[string]bool) (yes bool) {
	if stale[f.Path] {
		return true
	}
	at, ok := rows.at[f.Path]
	if !ok {
		return true
	}
	defer func() {
		if recover() != nil {
			yes = false
		}
	}()
	collected, ok := colParseCollected(e, at)
	return !ok || !collected.notAfter(f.Mtime)
}

// reached: the loop is at file i.
func (lp *colLoopPrefetch) reached(i int) {
	if lp != nil {
		lp.p.Reached(lp.upTo[i] - 1)
	}
}

// stop ends the prefetch (the loop is done) and drops what it left unread.
func (lp *colLoopPrefetch) stop() {
	if lp == nil || lp.stopped {
		return
	}
	lp.stopped = true
	lp.p.Stop()
	colDropPrefetched()
}
