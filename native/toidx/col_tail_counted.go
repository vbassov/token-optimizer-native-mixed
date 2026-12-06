package main

// col_tail_counted.go (P5b): the counted-ledger block of collect_sessions
// (sessions.py:2649-2670): transcript backfill pass, then the counted update
// and marker backfill (or counted_backfill_all on a full drain), each adding
// to counted_pending; `except Exception: counted_pending = max(1, counted_pending)`.

func init() {
	colStepCountedTail = colTailCounted
}

func colTailCounted(e *colEnv) (counted int) {
	counted = 1
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch r.(type) {
		case colDBError, colTBExc:
			counted = max(1, counted)
			return
		}
		panic(r)
	}()
	stats := colTranscriptCollectPass(e)
	b := e.budgets()
	if e.Drain == "full" {
		pendingSessions, markerDone := colCountedBackfillAll(e)
		counted = pendingSessions
		if !markerDone {
			counted++
		}
	} else {
		counted = colCountedUpdate(e, b.CountedSessions, b.CountedSeconds)
		var done bool
		if e.Drain == "inline" {
			done = colCountedMarkerBackfill(e, colMarkerUnlimited, b.CountedSeconds)
		} else {
			done = colCountedMarkerBackfill(e, colMarkerDefault, colCountedPassDeadline)
		}
		if !done {
			counted++
		}
	}
	if colTBBackfillPending(stats) {
		counted++
	}
	return counted
}
