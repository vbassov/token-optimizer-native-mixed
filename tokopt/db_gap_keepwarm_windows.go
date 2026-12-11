//go:build windows

package main

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// db_gap_keepwarm_windows.go: cache_policy.keepwarm_detect_realized(now=now), the booking step
// keepwarm_economics.headline_pool runs before it reads the ledger (db_sv_est_keepwarm_windows.go).
//
// The record loop is the keep-warm tick's (mc_kwtick_book_windows.go: detectOne, which settles
// every hand-off before it writes a ledger marker). Where the tick skips a pause it cannot
// judge, the dashboard hands off instead: Python then re-runs the step, and the pauses booked
// here already carry their ledger marker (and the savings row its pause_key), so it books
// nothing twice.

// dbGapKeepwarmDetect mirrors keepwarm_detect_realized(now=now) with records=None.
func dbGapKeepwarmDetect(c *dbcore.DbCtx, now float64) {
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
			if st := pyx.PtQGet(r, "status", nil); dkModStrIs(st, "realized") || dkModStrIs(st, "loss") {
				if key := pyx.PtQGet(r, "pause_key", nil); pyx.PtQTruthy(key) {
					booked[quality.PtQPyStr(key)] = true
				}
			}
		}
		proved = map[string][]any{}
		for _, r := range rows {
			if dkModStrIs(pyx.PtQGet(r, "source", nil), "keepwarm-headless") && dkModStrIs(pyx.PtQGet(r, "status", nil), "ok") &&
				pyx.PtQGet(r, "proof", nil) == true {
				key := dkKwKey(pyx.PtQGet(r, "pause_key", nil))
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
				k.logAppend(pyx.JsonObj{{K: "ts", V: now}, {K: "event", V: "detect_realized_error"},
					{K: "session_id", V: dkModHead(quality.PtQPyStr(pyx.PtQGet(rec, "session_id", nil)), 64)}, {K: "error", V: exc}})
			}()
		}
	}
}

// dbGapKeepwarmOne runs one pass of the record loop: the exception class Python's per-record
// except would catch, "" when the pass ended normally. A value the port cannot judge hands off.
func dbGapKeepwarmOne(k *mcKwt, rec pyx.JsonObj, now float64, booked map[string]bool, proved map[string][]any) (exc string) {
	defer func() {
		if r := recover(); r != nil {
			switch x := r.(type) {
			case dbcore.DkModExc:
				exc = x.Class
			case pyx.PtQUnsure:
				pyx.PtQFail("db_gap_keepwarm_" + dbcore.ColReasonSlug(x.Why))
			case store.ColHandoff:
				pyx.PtQFail("db_gap_keepwarm_" + dbcore.ColReasonSlug(x.Why))
			default:
				pyx.PtQFail("db_gap_keepwarm_record_unsure")
			}
		}
	}()
	k.detectOne(rec, now, booked, proved)
	return ""
}
