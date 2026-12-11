package collect

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// col_tail_counted.go (P5b): the counted-ledger block of collect_sessions
// (sessions.py:2649-2670): transcript backfill pass, then the counted update
// and marker backfill (or counted_backfill_all on a full drain), each adding
// to counted_pending; `except Exception: counted_pending = max(1, counted_pending)`.

func init() {
	colStepCountedTail = colTailCounted
}

func colTailCounted(e *store.ColEnv) int {
	counted := 1
	if _, raised := platform.CatchWhere(func() { colTailCountedRun(e, &counted) }, func(p any) bool {
		switch p.(type) {
		case store.ColDBError, ColTBExc:
			return true
		}
		return false
	}); raised {
		return max(1, counted) // the pending count as far as it got, at least 1
	}
	return counted
}

// colTailCountedRun is the block's try body; *countedp is counted_pending as
// it stands when an exception escapes.
func colTailCountedRun(e *store.ColEnv, countedp *int) {
	counted := *countedp
	defer func() { *countedp = counted }()
	stats := colTranscriptCollectPass(e)
	b := budgets(e)
	if e.Drain == "full" {
		pendingSessions, markerDone := ledger.ColCountedBackfillAll(e)
		counted = pendingSessions
		if !markerDone {
			counted++
		}
	} else {
		counted = ledger.ColCountedUpdate(e, b.CountedSessions, b.CountedSeconds)
		var done bool
		if e.Drain == "inline" {
			done = ledger.ColCountedMarkerBackfill(e, ledger.ColMarkerUnlimited, b.CountedSeconds)
		} else {
			done = ledger.ColCountedMarkerBackfill(e, ledger.ColMarkerDefault, colCountedPassDeadline)
		}
		if !done {
			counted++
		}
	}
	if colTBBackfillPending(stats) {
		counted++
	}
}
