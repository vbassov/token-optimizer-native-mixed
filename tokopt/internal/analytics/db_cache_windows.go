package analytics

// db_cache_windows.go: the dashboard's cache_health card (dashboard-contract.md,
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
// What Python raises out of _get_cache_ttl_waste is a dbcore.CacheRaise here: the dashboard turns it
// into {"available": False, "tier": "opportunity"}, the savings call into "no rebuilds".

import (
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.Register(dbcore.Unit{
		ID:    "cache",
		Keys:  []string{"cache_health"},
		Build: dbCacheBuild,
	})
}

// _CACHE_HEALTH_CACHE_TTL_SECONDS of measure.py.
const dbCacheSidecarTTL = 900

func dbCacheBuild(c *dbcore.Ctx) (pyx.Dict, error) {
	defer dbcore.Guard(dbcore.CacheGuard)
	dbCacheDropCall(c, 30)
	var ch pyx.Dict
	if keepwarm.DbCacheTry(func() { ch = DbCacheTTLWasteCached(c, 30, false) }) {
		ch = pyx.Dict{{K: "available", V: false}, {K: "tier", V: "opportunity"}}
	}
	// keepwarm_cache_health_block and health_block never raise (both fail open inside).
	dbcore.PricingSetKey(&ch, "keepwarm", keepwarm.DbCacheKeepwarmBlock())
	dbcore.PricingSetKey(&ch, "keepwarm_auto", keepwarm.DbCacheKeepwarmAuto(c))
	return pyx.Dict{{K: "cache_health", V: ch}}, nil
}

// dbCacheDrop is the memoized result of dbCacheDropCall.
type dbCacheDrop struct {
	out    pyx.Dict
	raised bool
}

// dbCacheDropCall is the _cache_ttl_waste_cached(days) call of savings._estimate_cache_drop_savings
// (merged savings), made once per build: the result (a private copy), and ok=false when it raised
// (the estimator then reports its zero block).
func dbCacheDropCall(c *dbcore.Ctx, days int64) (pyx.Dict, bool) {
	d := c.Memo("db_cache.drop:"+strconv.FormatInt(days, 10), func() any {
		var out pyx.Dict
		if keepwarm.DbCacheTry(func() { out = DbCacheTTLWasteCached(c, days, false) }) {
			return dbCacheDrop{raised: true}
		}
		return dbCacheDrop{out: out}
	}).(dbCacheDrop)
	if d.raised {
		return nil, false
	}
	return dbcore.Copy(d.out).(pyx.Dict), true
}

// DbCacheTTLWasteCached mirrors ttl_period.cache_health(f, days, fresh) for the claude runtime:
// a fresh-enough entry of cache_health.json, else _get_cache_ttl_waste(days) stored back.
// The process memo (_cache_health_memo) is left out: it only spares re-reading the file this
// build wrote, whose content it equals.
func DbCacheTTLWasteCached(c *dbcore.Ctx, days int64, fresh bool) pyx.Dict {
	path := filepath.Join(c.SnapshotDir, "cache_health.json")
	key := strconv.FormatInt(days, 10) + ":claude"
	payload := dbCacheReadSidecar(path)

	entries := pyx.Dict{}
	if stored, ok := pyx.DictGetOr(payload, "entries", nil).(pyx.Dict); ok {
		entries = append(entries, stored...)
	}
	pd, hasPD := pyx.DictGet(payload, "period_days")
	pl, hasPL := pyx.DictGet(payload, "platform")
	if hasPD && hasPL {
		legacy := dbCacheFStr(pd) + ":" + dbCacheFStr(pl)
		if _, exists := pyx.DictGet(entries, legacy); !exists {
			rec := pyx.Dict{}
			for _, kv := range payload {
				if kv.K != "entries" {
					rec = append(rec, kv)
				}
			}
			entries = append(entries, pyx.DictItem{K: legacy, V: rec})
		}
	}
	cand, _ := pyx.DictGet(entries, key)
	if d, ok := cand.(pyx.Dict); ok && !fresh && dbCacheEntryFresh(c, d, days) {
		return dbcore.Copy(d).(pyx.Dict)
	}
	result := dbCacheTTLWaste(c, days)
	dbCacheWriteSidecar(c, path, key, entries, result)
	return result
}

// dbCacheEntryFresh is the candidate test of ttl_period.cache_health; a TypeError or ValueError
// inside it is `pass` (not fresh).
func dbCacheEntryFresh(c *dbcore.Ctx, cand pyx.Dict, days int64) bool {
	pd, ok := dbcore.PricingIntStrict(pyx.DictGetOr(cand, "period_days", int64(-1)))
	if !ok || pd != days {
		return false
	}
	if p, isStr := pyx.DictGetOr(cand, "platform", nil).(string); !isStr || p != "claude" {
		return false
	}
	eng, isNum := pyx.NumOf(pyx.DictGetOr(cand, "engine", nil))
	if _, isBool := pyx.DictGetOr(cand, "engine", nil).(bool); isBool || !isNum || eng.Float() != 2 {
		return false
	}
	ts, code := pyx.FloatAny(pyx.DictGetOr(cand, "_cached_ts", int64(0)))
	if code != pyx.FloatOK {
		return false
	}
	return float64(dbcore.Epoch(c.Now())-ts) < dbCacheSidecarTTL
}

// dbCacheFStr is f"{v}" for a decoded JSON scalar.
func dbCacheFStr(v any) string {
	if f, ok := v.(float64); ok {
		return pyx.FloatStr(f)
	}
	s, ok := pyx.StrScalar(v)
	if !ok {
		pyx.Fail("db_cache_sidecar_legacy_key_container")
	}
	return s
}

// dbCacheReadSidecar is the payload read of ttl_period.cache_health: the decoded dict, or {} on
// OSError, a decode error or a non-dict.
func dbCacheReadSidecar(path string) pyx.Dict {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return pyx.Dict{}
	}
	v, err := pyx.Loads(keepwarm.DbCacheUniversalNewlines(string(data)))
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_cache_sidecar_json_unsure")
	}
	d, ok := v.(pyx.Dict)
	if err != nil || !ok {
		return pyx.Dict{}
	}
	return d
}

// dbCacheWriteSidecar is the store half of ttl_period.cache_health: the record (the result plus
// "_cached_ts") replaces its entry, and the file becomes {**record, "entries": entries}, written
// through mkstemp + os.replace. Any failure is swallowed.
func dbCacheWriteSidecar(c *dbcore.Ctx, path, key string, entries, result pyx.Dict) {
	record := append(append(pyx.Dict{}, result...), pyx.DictItem{K: "_cached_ts", V: dbcore.Epoch(c.Now())})
	dbcore.PricingSetKey(&entries, key, record)
	sidecar := append(append(pyx.Dict{}, record...), pyx.DictItem{K: "entries", V: entries})
	if os.MkdirAll(c.SnapshotDir, 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, pyx.Dumps(sidecar, true, false), 0o600)
}
