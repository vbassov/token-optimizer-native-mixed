package main

// db_cache_windows.go: the dashboard's cache_health card (native/dashboard-contract.md,
// unit "cache", key cache_health).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/dashboard.py generate_standalone_dashboard, the cache_health lines (1541-1555)
//	_measure/cache_policy.py _cache_ttl_waste_cached (days=30, fresh=None)
//	_measure/ttl_period.py cache_health (the cache_health.json sidecar, read and written)
//	_measure/cache_policy.py _get_cache_ttl_waste           db_cache_ttl_windows.go
//	_measure/ttl_file_memo.py                               db_cache_ttl_windows.go
//	_measure/cache_policy.py keepwarm_cache_health_block    db_cache_keepwarm.go
//	_measure/keepwarm_auto.py health_block                  db_cache_keepwarm.go
//
// Order inside one Python build: _dashboard_savings_data (dashboard.py:1530) reaches
// savings._estimate_cache_drop_savings(days=30), which calls _cache_ttl_waste_cached(30)
// first and writes the sidecar; the dashboard's own call (1542) then reads that entry back
// (with its "_cached_ts"). dbCacheDropCall is that earlier call, run once per build: the
// savings port must take its cache_drop numbers from it, not call the sidecar again.
//
// What Python raises out of _get_cache_ttl_waste is a dbCacheRaise here: the dashboard turns it
// into {"available": False, "tier": "opportunity"}, the savings call into "no rebuilds".

import (
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"
)

func init() {
	dbRegister(dbUnit{
		ID:    "cache",
		Keys:  []string{"cache_health"},
		Build: dbCacheBuild,
	})
}

// _CACHE_HEALTH_CACHE_TTL_SECONDS of measure.py.
const dbCacheSidecarTTL = 900

func dbCacheBuild(c *dbCtx) (jsonObj, error) {
	defer dbCacheGuard()
	dbCacheDropCall(c, 30)
	var ch jsonObj
	if dbCacheTry(func() { ch = dbCacheTTLWasteCached(c, 30, false) }) {
		ch = jsonObj{{"available", false}, {"tier", "opportunity"}}
	}
	// keepwarm_cache_health_block and health_block never raise (both fail open inside).
	dbPricingSetKey(&ch, "keepwarm", dbCacheKeepwarmBlock())
	dbPricingSetKey(&ch, "keepwarm_auto", dbCacheKeepwarmAuto(c))
	return jsonObj{{"cache_health", ch}}, nil
}

// dbCacheGuard turns a hand-off of the reused collect / compute code into ptQFail.
func dbCacheGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_cache_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_cache_db_error")
	case fallbackErr:
		ptQFail("db_cache_" + colReasonSlug(r.reason))
	default:
		panic(r)
	}
}

// dbCacheDrop is the memoized result of dbCacheDropCall.
type dbCacheDrop struct {
	out    jsonObj
	raised bool
}

// dbCacheDropCall is the _cache_ttl_waste_cached(days) call of savings._estimate_cache_drop_savings
// (merged savings), made once per build: the result (a private copy), and ok=false when it raised
// (the estimator then reports its zero block).
func dbCacheDropCall(c *dbCtx, days int64) (jsonObj, bool) {
	d := c.Memo("db_cache.drop:"+strconv.FormatInt(days, 10), func() any {
		var out jsonObj
		if dbCacheTry(func() { out = dbCacheTTLWasteCached(c, days, false) }) {
			return dbCacheDrop{raised: true}
		}
		return dbCacheDrop{out: out}
	}).(dbCacheDrop)
	if d.raised {
		return nil, false
	}
	return dbCopy(d.out).(jsonObj), true
}

// dbCacheTTLWasteCached mirrors ttl_period.cache_health(f, days, fresh) for the claude runtime:
// a fresh-enough entry of cache_health.json, else _get_cache_ttl_waste(days) stored back.
// The process memo (_cache_health_memo) is left out: it only spares re-reading the file this
// build wrote, whose content it equals.
func dbCacheTTLWasteCached(c *dbCtx, days int64, fresh bool) jsonObj {
	path := filepath.Join(c.SnapshotDir, "cache_health.json")
	key := strconv.FormatInt(days, 10) + ":claude"
	payload := dbCacheReadSidecar(path)

	entries := jsonObj{}
	if stored, ok := ptQGet(payload, "entries", nil).(jsonObj); ok {
		entries = append(entries, stored...)
	}
	pd, hasPD := jsonObjGet(payload, "period_days")
	pl, hasPL := jsonObjGet(payload, "platform")
	if hasPD && hasPL {
		legacy := dbCacheFStr(pd) + ":" + dbCacheFStr(pl)
		if _, exists := jsonObjGet(entries, legacy); !exists {
			rec := jsonObj{}
			for _, kv := range payload {
				if kv.k != "entries" {
					rec = append(rec, kv)
				}
			}
			entries = append(entries, jsonKV{legacy, rec})
		}
	}
	cand, _ := jsonObjGet(entries, key)
	if d, ok := cand.(jsonObj); ok && !fresh && dbCacheEntryFresh(c, d, days) {
		return dbCopy(d).(jsonObj)
	}
	result := dbCacheTTLWaste(c, days)
	dbCacheWriteSidecar(c, path, key, entries, result)
	return result
}

// dbCacheEntryFresh is the candidate test of ttl_period.cache_health; a TypeError or ValueError
// inside it is `pass` (not fresh).
func dbCacheEntryFresh(c *dbCtx, cand jsonObj, days int64) bool {
	pd, ok := dbPricingIntStrict(ptQGet(cand, "period_days", int64(-1)))
	if !ok || pd != days {
		return false
	}
	if p, isStr := ptQGet(cand, "platform", nil).(string); !isStr || p != "claude" {
		return false
	}
	eng, isNum := ptQNumOf(ptQGet(cand, "engine", nil))
	if _, isBool := ptQGet(cand, "engine", nil).(bool); isBool || !isNum || eng.float() != 2 {
		return false
	}
	ts, code := pyFloatAny(ptQGet(cand, "_cached_ts", int64(0)))
	if code != pyFloatOK {
		return false
	}
	return float64(dbEpoch(c.Now())-ts) < dbCacheSidecarTTL
}

// dbCacheFStr is f"{v}" for a decoded JSON scalar.
func dbCacheFStr(v any) string {
	if f, ok := v.(float64); ok {
		return pyFloatStr(f)
	}
	s, ok := pyStrScalar(v)
	if !ok {
		ptQFail("db_cache_sidecar_legacy_key_container")
	}
	return s
}

// dbCacheReadSidecar is the payload read of ttl_period.cache_health: the decoded dict, or {} on
// OSError, a decode error or a non-dict.
func dbCacheReadSidecar(path string) jsonObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return jsonObj{}
	}
	v, err := jsonLoads(dbCacheUniversalNewlines(string(data)))
	if err == errPyJSONUnsure {
		ptQFail("db_cache_sidecar_json_unsure")
	}
	d, ok := v.(jsonObj)
	if err != nil || !ok {
		return jsonObj{}
	}
	return d
}

// dbCacheWriteSidecar is the store half of ttl_period.cache_health: the record (the result plus
// "_cached_ts") replaces its entry, and the file becomes {**record, "entries": entries}, written
// through mkstemp + os.replace. Any failure is swallowed.
func dbCacheWriteSidecar(c *dbCtx, path, key string, entries, result jsonObj) {
	record := append(append(jsonObj{}, result...), jsonKV{"_cached_ts", dbEpoch(c.Now())})
	dbPricingSetKey(&entries, key, record)
	sidecar := append(append(jsonObj{}, record...), jsonKV{"entries", entries})
	if os.MkdirAll(c.SnapshotDir, 0o777) != nil {
		return
	}
	_ = writeStringAtomic(path, jsonDumps(sidecar, true, false), 0o600)
}
