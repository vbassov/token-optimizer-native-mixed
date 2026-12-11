//go:build windows

package analytics

// db_sv_est_keepwarm_windows.go: the summary's keepwarm_estimated line,
// keepwarm_economics.headline_pool(facade, cutoff), see db_sv_est_windows.go.
//
// headline_pool first runs cache_policy.keepwarm_detect_realized(now=now), the booking step
// that may append ledger markers, insert savings rows or write a scheduler log line
// (db_gap_keepwarm_windows.go, on the keep-warm tick's record loop).

import (
	"math"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvEstKeepwarm mirrors keepwarm_economics.headline_pool(facade, cutoff).
func dbSvEstKeepwarm(c *dbcore.Ctx, cutoff string) any {
	now := dbcore.Epoch(c.Now())
	startP := dbcore.KeepwarmEpoch(c, cutoff)
	if startP == nil {
		return nil
	}
	start := *startP
	var pings, realizedCount int64
	var net float64
	if dbSvEstKWTry(func() {
		dbGapKeepwarmDetect(c, now)
		span := float64(now - start)
		days := 0.0
		if span > 0 {
			days = span / 86400
		}
		pings, realizedCount, net = dbSvEstKeepwarmVerified(c, days, now)
	}) {
		return nil
	}
	if pings == 0 && realizedCount == 0 {
		return nil
	}
	return pyx.Dict{
		{K: "label", V: "Keep-warm net"},
		{K: "events", V: pings + realizedCount},
		{K: "tokens_saved", V: int64(0)},
		{K: "cost_saved_usd", V: net},
		{K: "manual_pings", V: DbSvEstKeepwarmManual(keepwarm.DbCacheLedgerRows(c), start)},
	}
}

// dbSvEstKWTry is headline_pool's `except Exception: return None`.
func dbSvEstKWTry(fn func()) bool {
	_, raised := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbcore.CacheRaise, dbcore.DkModExc, dbcore.SvCoreRaise, store.ColDBError:
			return true
		}
		return false
	})
	return raised
}

// dbSvEstKeepwarmVerified is keepwarm_economics.verified_summary(facade, days, now): pings,
// realized_count and net_usd of keepwarm_spend_summary.
func dbSvEstKeepwarmVerified(c *dbcore.Ctx, days, now float64) (int64, int64, float64) {
	db, err := c.DB()
	if err != nil {
		keepwarm.DbCacheThrow("trends.db")
	}
	res, err := db.Query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	if err != nil {
		keepwarm.DbCacheThrow("savings_events")
	}
	keys := map[string]bool{}
	for _, r := range res {
		keys[keepwarm.DbCacheHashKey(r[0])] = true
	}
	var kept []pyx.Dict
	for _, row := range keepwarm.DbCacheLedgerRows(c) {
		if keepwarm.DbCacheStatus(row) != "realized" || keys[keepwarm.DbCacheHashKey(pyx.DictGetOr(row, "pause_key", nil))] {
			kept = append(kept, row)
		}
	}
	pings, realizedCount, net, _ := dbSvEstKeepwarmSpend(c, kept, days, now)
	return pings, realizedCount, net
}

// dbSvEstKeepwarmSpend is cache_policy.keepwarm_spend_summary(days, now, rows) for a float days:
// pings, realized_count, net_usd and spend_usd (the per-session table only for what it can raise).
func dbSvEstKeepwarmSpend(c *dbcore.Ctx, rows []pyx.Dict, days, now float64) (int64, int64, float64, float64) {
	cutoff := float64(now - float64(days*86400.0))
	tsOf := func(r pyx.Dict) float64 {
		f, ok := keepwarm.DbCacheFloatOr0(pyx.DictGetOr(r, "ts", int64(0)))
		if !ok {
			return 0.0
		}
		return f
	}
	sidOf := func(r pyx.Dict) any {
		if v := pyx.DictGetOr(r, "session_id", nil); pyx.PtQTruthy(v) {
			return v
		}
		return "unknown"
	}
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch keepwarm.DbCacheStatus(r) {
		case "ok", "error", "timeout", "cancelled":
			ots := tsOf(r)
			k := keepwarm.DbCacheTupleKey(sidOf(r), pyx.DictGetOr(r, "action_id", nil))
			outcomes[k] = append(outcomes[k], ots)
		}
	}
	spend, realized := 0.0, 0.0
	var pings, realizedCount int64
	seenRealized, seenLoss := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		ts := tsOf(r)
		if ts < cutoff {
			continue
		}
		st := keepwarm.DbCacheStatus(r)
		sid := sidOf(r)
		switch st {
		case "ok", "error", "timeout":
			cost := keepwarm.DbCacheMustFloatOr0(pyx.DictGetOr(r, "cost_usd", 0.0))
			if cost <= 0 && pyx.PtQTruthy(pyx.DictGetOr(r, "prefix_proxy", nil)) {
				cost = keepwarm.DbCachePingCostEst(c, pyx.DictGetOr(r, "prefix_proxy", nil), pyx.DictGetOr(r, "model", nil))
			}
			spend = float64(spend + cost)
			pings++
			keepwarm.DbCacheHashKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := keepwarm.DbCacheTupleKey(sid, pyx.DictGetOr(r, "action_id", nil))
			sib := outcomes[k]
			claimed := false
			for i, at := range sib { // keepwarm_economics.claim_outcome
				if at >= float64(ts-0.001) {
					outcomes[k] = append(sib[:i:i], sib[i+1:]...)
					claimed = true
					break
				}
			}
			if !claimed {
				est := keepwarm.DbCacheMustFloatOr0(pyx.DictGetOr(r, "est_cost_usd", 0.0))
				spend = float64(spend + est)
				pings++
				keepwarm.DbCacheHashKey(sid)
			}
		case "realized", "loss":
			seen := seenRealized
			if st == "loss" {
				seen = seenLoss
			}
			if key := pyx.DictGetOr(r, "pause_key", nil); key != nil {
				h := keepwarm.DbCacheHashKey(key)
				if seen[h] {
					continue
				}
				seen[h] = true
			}
			if st == "realized" {
				realized = float64(realized + keepwarm.DbCacheMustFloatOr0(pyx.DictGetOr(r, "realized_usd", 0.0)))
				realizedCount++
				keepwarm.DbCacheHashKey(sid)
			}
		}
	}
	diff := float64(realized - spend)
	if math.IsInf(diff, 0) || diff != diff {
		pyx.Fail("db_sv_est_keepwarm_spend_not_finite") // json.dumps would write Infinity / NaN
	}
	return pings, realizedCount, pyx.RoundN(pyx.Fl(diff), 6).F, pyx.RoundN(pyx.Fl(spend), 6).F
}

// DbSvEstKeepwarmManual is keepwarm_economics.manual_count(rows, start).
func DbSvEstKeepwarmManual(rows []pyx.Dict, start float64) int64 {
	attempts, cancelled := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		keepwarm.DbCacheTry(func() {
			st := keepwarm.DbCacheStatus(row)
			if pyx.DictGetOr(row, "source", nil) != "claude-code-mod" || pyx.DictGetOr(row, "action", nil) != "warm" ||
				pyx.DictGetOr(row, "auto", nil) == true || (st != "firing" && st != "ok" && st != "cancelled") {
				return
			}
			ts, code := pyx.FloatAny(pyx.DictGetOr(row, "ts", int64(0)))
			if code != pyx.FloatOK || !(ts >= start) {
				return // TypeError / ValueError: continue
			}
			k := keepwarm.DbCacheHashKey(pyx.DictGetOr(row, "action_id", nil)) // unhashable: TypeError
			if st == "cancelled" {
				cancelled[k] = true
			} else {
				attempts[k] = true
			}
		})
	}
	delete(attempts, "z") // attempts.discard(None)
	var n int64
	for k := range attempts {
		if !cancelled[k] {
			n++
		}
	}
	return n
}
