//go:build windows

package analytics

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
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
func dbGapKeepwarmDetect(c *dbcore.Ctx, now float64) {
	e := dbDetectColEnv(c)
	dk := &keepwarm.DkModCtx{E: e, Snap: c.SnapshotDir}
	k := &keepwarm.McKwt{X: &keepwarm.McScEnv{E: e, Dk: dk}, Dk: dk, Snap: c.SnapshotDir,
		Stamp: ledger.ColCtdISO(DbSmallNaive(c).UnixMicro())}
	records := k.LoadRecords(dk.SidecarPath(), false)
	var booked map[string]bool
	var proved map[string][]any
	if keepwarm.McKwtCatch(func() {
		rows := dk.LoadLedgerRows()
		booked = map[string]bool{}
		for _, r := range rows {
			if st := pyx.DictGetOr(r, "status", nil); keepwarm.DkModStrIs(st, "realized") || keepwarm.DkModStrIs(st, "loss") {
				if key := pyx.DictGetOr(r, "pause_key", nil); pyx.PtQTruthy(key) {
					booked[quality.PtQPyStr(key)] = true
				}
			}
		}
		proved = map[string][]any{}
		for _, r := range rows {
			if keepwarm.DkModStrIs(pyx.DictGetOr(r, "source", nil), "keepwarm-headless") && keepwarm.DkModStrIs(pyx.DictGetOr(r, "status", nil), "ok") &&
				pyx.DictGetOr(r, "proof", nil) == true {
				key := keepwarm.DkKwKey(pyx.DictGetOr(r, "pause_key", nil))
				proved[key] = append(proved[key], keepwarm.DkKwGet(r, "ts"))
			}
		}
	}, keepwarm.DkKwCaught) {
		return // except (TypeError, ValueError, KeyError, OSError): return out
	}
	byPause := keepwarm.McKwtByPause(records) // a TypeError here propagates: headline_pool's except
	for _, key := range byPause.Keys {
		rec := byPause.Vals[key]
		if exc := dbGapKeepwarmOne(k, rec, now, booked, proved); exc != "" {
			// except Exception: one scrubbed scheduler log line, then continue.
			func() {
				defer func() { _ = recover() }()
				k.LogAppend(pyx.Dict{{K: "ts", V: now}, {K: "event", V: "detect_realized_error"},
					{K: "session_id", V: keepwarm.DkModHead(quality.PtQPyStr(pyx.DictGetOr(rec, "session_id", nil)), 64)}, {K: "error", V: exc}})
			}()
		}
	}
}

// dbGapKeepwarmOne runs one pass of the record loop: the exception class Python's per-record
// except would catch, "" when the pass ended normally. A value the port cannot judge hands off.
func dbGapKeepwarmOne(k *keepwarm.McKwt, rec pyx.Dict, now float64, booked map[string]bool, proved map[string][]any) (exc string) {
	defer func() {
		if r := recover(); r != nil {
			switch x := r.(type) {
			case dbcore.DkModExc:
				exc = x.Class
			case pyx.Unsure:
				pyx.Fail("db_gap_keepwarm_" + dbcore.ColReasonSlug(x.Why))
			case store.ColHandoff:
				pyx.Fail("db_gap_keepwarm_" + dbcore.ColReasonSlug(x.Why))
			default:
				pyx.Fail("db_gap_keepwarm_record_unsure")
			}
		}
	}()
	k.DetectOne(rec, now, booked, proved)
	return ""
}
