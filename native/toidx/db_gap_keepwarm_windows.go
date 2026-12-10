//go:build windows

package main

// db_gap_keepwarm_windows.go: cache_policy.keepwarm_detect_realized(now=now), the booking step
// keepwarm_economics.headline_pool runs before it reads the ledger (db_sv_est_keepwarm_windows.go).
//
// The record loop is the keep-warm tick's (mc_kwtick_book_windows.go: detectOne, which settles
// every hand-off before it writes a ledger marker). Where the tick skips a pause it cannot
// judge, the dashboard hands off instead: Python then re-runs the step, and the pauses booked
// here already carry their ledger marker (and the savings row its pause_key), so it books
// nothing twice.

// dbGapKeepwarmDetect mirrors keepwarm_detect_realized(now=now) with records=None.
func dbGapKeepwarmDetect(c *dbCtx, now float64) {
	e := dbDetectColEnv(c)
	dk := &dkModCtx{e: e, snap: c.SnapshotDir}
	k := &mcKwt{x: &mcScEnv{e: e, dk: dk}, dk: dk, snap: c.SnapshotDir,
		stamp: colCtdISO(dbSmallNaive(c).UnixMicro())}
	records := k.loadRecords(dk.sidecarPath(), false)
	var booked map[string]bool
	var proved map[string][]any
	if mcKwtCatch(func() {
		rows := dk.loadLedgerRows()
		booked = map[string]bool{}
		for _, r := range rows {
			if st := ptQGet(r, "status", nil); dkModStrIs(st, "realized") || dkModStrIs(st, "loss") {
				if key := ptQGet(r, "pause_key", nil); ptQTruthy(key) {
					booked[ptQPyStr(key)] = true
				}
			}
		}
		proved = map[string][]any{}
		for _, r := range rows {
			if dkModStrIs(ptQGet(r, "source", nil), "keepwarm-headless") && dkModStrIs(ptQGet(r, "status", nil), "ok") &&
				ptQGet(r, "proof", nil) == true {
				key := dkKwKey(ptQGet(r, "pause_key", nil))
				proved[key] = append(proved[key], dkKwGet(r, "ts"))
			}
		}
	}, dkKwCaught) {
		return // except (TypeError, ValueError, KeyError, OSError): return out
	}
	byPause := mcKwtByPause(records) // a TypeError here propagates: headline_pool's except
	for _, key := range byPause.keys {
		rec := byPause.vals[key]
		if exc := dbGapKeepwarmOne(k, rec, now, booked, proved); exc != "" {
			// except Exception: one scrubbed scheduler log line, then continue.
			func() {
				defer func() { _ = recover() }()
				k.logAppend(jsonObj{{"ts", now}, {"event", "detect_realized_error"},
					{"session_id", dkModHead(ptQPyStr(ptQGet(rec, "session_id", nil)), 64)}, {"error", exc}})
			}()
		}
	}
}

// dbGapKeepwarmOne runs one pass of the record loop: the exception class Python's per-record
// except would catch, "" when the pass ended normally. A value the port cannot judge hands off.
func dbGapKeepwarmOne(k *mcKwt, rec jsonObj, now float64, booked map[string]bool, proved map[string][]any) (exc string) {
	defer func() {
		if r := recover(); r != nil {
			switch x := r.(type) {
			case dkModExc:
				exc = x.class
			case ptQUnsure:
				ptQFail("db_gap_keepwarm_" + colReasonSlug(x.why))
			case colHandoff:
				ptQFail("db_gap_keepwarm_" + colReasonSlug(x.why))
			default:
				ptQFail("db_gap_keepwarm_record_unsure")
			}
		}
	}()
	k.detectOne(rec, now, booked, proved)
	return ""
}
