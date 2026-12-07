//go:build windows

package main

// db_sv_est_keepwarm_windows.go: the summary's keepwarm_estimated line,
// keepwarm_economics.headline_pool(facade, cutoff), see db_sv_est_windows.go.
//
// headline_pool first runs cache_policy.keepwarm_detect_realized(now=now), the booking step
// that may append ledger markers, insert savings rows or write a scheduler log line. This
// port runs only its no-op case: every armed record is skipped before the classifier (no
// pings, a failed ping, or already booked), or the ledger pre-pass raises. Anything else
// hands off (db_sv_est_keepwarm_booking_pending).

import "math"

// dbSvEstKeepwarm mirrors keepwarm_economics.headline_pool(facade, cutoff).
func dbSvEstKeepwarm(c *dbCtx, cutoff string) any {
	now := dbEpoch(c.Now())
	startP := dbKeepwarmEpoch(c, cutoff)
	if startP == nil {
		return nil
	}
	start := *startP
	var pings, realizedCount int64
	var net float64
	if dbSvEstKWTry(func() {
		dbSvEstKeepwarmDetectIdle(c)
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
	return pyObj{
		{"label", "Keep-warm net"},
		{"events", pings + realizedCount},
		{"tokens_saved", int64(0)},
		{"cost_saved_usd", net},
		{"manual_pings", dbSvEstKeepwarmManual(dbCacheLedgerRows(c), start)},
	}
}

// dbSvEstKWTry is headline_pool's `except Exception: return None`.
func dbSvEstKWTry(fn func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case dbCacheRaise, dkModExc, dbSvCoreRaise, colDBError:
				raised = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// dbSvEstKeepwarmDetectIdle is keepwarm_detect_realized(now=now) where it books nothing; it
// hands off where the record loop would reach the classifier or raise (its except branch
// writes a scheduler log line).
func dbSvEstKeepwarmDetectIdle(c *dbCtx) {
	records := (&dkModCtx{snap: c.SnapshotDir}).loadArms()
	if len(records) == 0 {
		return
	}
	rows := dbCacheLedgerRows(c)
	booked := map[string]bool{}
	proved := map[string]int{}
	if dbCacheTry(func() {
		for _, r := range rows {
			if st := dbCacheStatus(r); st == "realized" || st == "loss" {
				if key := ptQGet(r, "pause_key", nil); ptQTruthy(key) {
					booked[ptQPyStr(key)] = true
				}
			}
		}
		for _, r := range rows {
			if ptQGet(r, "source", nil) == "keepwarm-headless" && dbCacheStatus(r) == "ok" &&
				ptQGet(r, "proof", nil) == true {
				k := dbCacheHashKey(ptQGet(r, "pause_key", nil)) // setdefault: TypeError if unhashable
				if _, has := pyObjGet(r, "ts"); !has {
					dbCacheThrow("KeyError: ts")
				}
				proved[k]++
			}
		}
	}) {
		return // except (TypeError, ValueError, KeyError, OSError): return out
	}
	byPause := mcKwtByPause(records) // a TypeError here propagates: headline_pool's except
	for _, key := range byPause.keys {
		rec := byPause.vals[key]
		sid, isStr := ptQGet(rec, "session_id", nil).(string)
		if !isStr {
			ptQFail("db_sv_est_keepwarm_record_sid")
		}
		pauseKey := dkModPauseKey(sid, ptQGet(rec, "ts", nil))
		n := 0
		switch p := dkModOr(ptQGet(rec, "pings_fired", nil), []any{}).(type) {
		case []any:
			n = len(p)
		default:
			ptQFail("db_sv_est_keepwarm_booking_pending") // len() of another type: the logged except
		}
		if m := proved["s"+pauseKey]; m > n {
			n = m
		}
		if n == 0 || ptQTruthy(ptQGet(rec, "ping_failed", nil)) {
			continue
		}
		if booked[pauseKey] {
			continue
		}
		ptQFail("db_sv_est_keepwarm_booking_pending")
	}
}

// dbSvEstKeepwarmVerified is keepwarm_economics.verified_summary(facade, days, now): pings,
// realized_count and net_usd of keepwarm_spend_summary.
func dbSvEstKeepwarmVerified(c *dbCtx, days, now float64) (int64, int64, float64) {
	db, err := c.DB()
	if err != nil {
		dbCacheThrow("trends.db")
	}
	res, err := db.query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	if err != nil {
		dbCacheThrow("savings_events")
	}
	keys := map[string]bool{}
	for _, r := range res {
		keys[dbCacheHashKey(r[0])] = true
	}
	var kept []pyObj
	for _, row := range dbCacheLedgerRows(c) {
		if dbCacheStatus(row) != "realized" || keys[dbCacheHashKey(ptQGet(row, "pause_key", nil))] {
			kept = append(kept, row)
		}
	}
	pings, realizedCount, net, _ := dbSvEstKeepwarmSpend(c, kept, days, now)
	return pings, realizedCount, net
}

// dbSvEstKeepwarmSpend is cache_policy.keepwarm_spend_summary(days, now, rows) for a float days:
// pings, realized_count, net_usd and spend_usd (the per-session table only for what it can raise).
func dbSvEstKeepwarmSpend(c *dbCtx, rows []pyObj, days, now float64) (int64, int64, float64, float64) {
	cutoff := float64(now - float64(days*86400.0))
	tsOf := func(r pyObj) float64 {
		f, ok := dbCacheFloatOr0(ptQGet(r, "ts", int64(0)))
		if !ok {
			return 0.0
		}
		return f
	}
	sidOf := func(r pyObj) any {
		if v := ptQGet(r, "session_id", nil); ptQTruthy(v) {
			return v
		}
		return "unknown"
	}
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch dbCacheStatus(r) {
		case "ok", "error", "timeout", "cancelled":
			ots := tsOf(r)
			k := dbCacheTupleKey(sidOf(r), ptQGet(r, "action_id", nil))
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
		st := dbCacheStatus(r)
		sid := sidOf(r)
		switch st {
		case "ok", "error", "timeout":
			cost := dbCacheMustFloatOr0(ptQGet(r, "cost_usd", 0.0))
			if cost <= 0 && ptQTruthy(ptQGet(r, "prefix_proxy", nil)) {
				cost = dbCachePingCostEst(c, ptQGet(r, "prefix_proxy", nil), ptQGet(r, "model", nil))
			}
			spend = float64(spend + cost)
			pings++
			dbCacheHashKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := dbCacheTupleKey(sid, ptQGet(r, "action_id", nil))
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
				est := dbCacheMustFloatOr0(ptQGet(r, "est_cost_usd", 0.0))
				spend = float64(spend + est)
				pings++
				dbCacheHashKey(sid)
			}
		case "realized", "loss":
			seen := seenRealized
			if st == "loss" {
				seen = seenLoss
			}
			if key := ptQGet(r, "pause_key", nil); key != nil {
				h := dbCacheHashKey(key)
				if seen[h] {
					continue
				}
				seen[h] = true
			}
			if st == "realized" {
				realized = float64(realized + dbCacheMustFloatOr0(ptQGet(r, "realized_usd", 0.0)))
				realizedCount++
				dbCacheHashKey(sid)
			}
		}
	}
	diff := float64(realized - spend)
	if math.IsInf(diff, 0) || diff != diff {
		ptQFail("db_sv_est_keepwarm_spend_not_finite") // json.dumps would write Infinity / NaN
	}
	return pings, realizedCount, pyRoundN(pyFl(diff), 6).f, pyRoundN(pyFl(spend), 6).f
}

// dbSvEstKeepwarmManual is keepwarm_economics.manual_count(rows, start).
func dbSvEstKeepwarmManual(rows []pyObj, start float64) int64 {
	attempts, cancelled := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		dbCacheTry(func() {
			st := dbCacheStatus(row)
			if ptQGet(row, "source", nil) != "claude-code-mod" || ptQGet(row, "action", nil) != "warm" ||
				ptQGet(row, "auto", nil) == true || (st != "firing" && st != "ok" && st != "cancelled") {
				return
			}
			ts, code := pyFloatAny(ptQGet(row, "ts", int64(0)))
			if code != pyFloatOK || !(ts >= start) {
				return // TypeError / ValueError: continue
			}
			k := dbCacheHashKey(ptQGet(row, "action_id", nil)) // unhashable: TypeError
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
