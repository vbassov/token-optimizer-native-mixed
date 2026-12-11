//go:build windows

package main

// db_sv_est_cold_windows.go: the merged view's cold_guard_estimated line,
// cold_guard.estimate(facade, days, since, handover=handover_rerun, mod_fresh=...), see
// db_sv_est_windows.go. estimate sits outside every try of _merged_savings_uncached: what it
// raises (beyond the except of its overlap check) hands off.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	dbSvEstColdLabel        = "Cold-session guard" // cold_guard.LABEL
	dbSvEstColdChoiceWindow = 600                  // cold_guard._CHOICE_WINDOW
)

var (
	dbSvEstColdMarkerRe      = lazyRe(`^[0-9a-f]{64}\.json$`)
	dbSvEstColdFingerprintRe = lazyRe(`^[0-9a-f]{32}:[0-9a-f]{64}$`)
)

// dbSvEstColdBlock is one block of cold_guard._blocks(marker) with its numeric told_at.
type dbSvEstColdBlock struct {
	o      jsonObj
	toldAt pyNum
}

// dbSvEstColdMarkers is cold_guard._markers(facade): the dict markers of
// SNAPSHOT_DIR/cold-guard in scandir order (NTFS: by name), unreadable ones skipped.
func dbSvEstColdMarkers(c *dbCtx) []jsonObj {
	dir := filepath.Join(c.SnapshotDir, "cold-guard")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []jsonObj
	for _, e := range entries {
		if !dbSvEstColdMarkerRe().MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || !utf8.Valid(raw) {
			continue // OSError / UnicodeDecodeError
		}
		text := string(raw)
		if strings.HasPrefix(text, "\xef\xbb\xbf") {
			continue // json.loads: "Unexpected UTF-8 BOM"
		}
		v, jerr := jsonLoads(text)
		if jerr == errPyJSONUnsure {
			ptQFail("db_sv_est_cold_marker_json_unsure")
		}
		if o, isObj := v.(jsonObj); jerr == nil && isObj {
			out = append(out, o)
		}
	}
	return out
}

// dbSvEstColdBlocks is cold_guard._blocks(marker).
func dbSvEstColdBlocks(marker jsonObj) []dbSvEstColdBlock {
	var out []dbSvEstColdBlock
	if prior, isList := ptQGet(marker, "previous_blocks", []any{}).([]any); isList {
		for _, b := range prior {
			if o, isObj := b.(jsonObj); isObj {
				if n, isNum := ptQNumOf(ptQGet(o, "told_at", nil)); isNum {
					out = append(out, dbSvEstColdBlock{o, n})
				}
			}
		}
	}
	if ptQGet(marker, "kind", nil) == "block" {
		if n, isNum := ptQNumOf(ptQGet(marker, "told_at", nil)); isNum {
			out = append(out, dbSvEstColdBlock{marker, n})
		}
	}
	return out
}

// dbSvEstColdGuard mirrors cold_guard.estimate(facade, days, since, handover=, mod_fresh=).
func dbSvEstColdGuard(c *dbCtx, days int64, since string, handover jsonObj, modFresh any) jsonObj {
	now := dbEpoch(c.Now())
	if days == 0 {
		days = 30
	}
	var cutoff pyNum
	haveCutoff := false
	if since != "" {
		if ep := dbKeepwarmEpoch(c, since); ep != nil {
			cutoff, haveCutoff = pyFl(*ep), true
		}
	}
	if !haveCutoff {
		cutoff = pyFl(float64(now - float64(days*86400)))
	}
	var fresh []dbSvEstColdBlock
	for _, m := range dbSvEstColdMarkers(c) {
		for _, b := range dbSvEstColdBlocks(m) {
			fp, isStr := ptQGet(b.o, "prompt_fingerprint", nil).(string)
			if ptQGet(b.o, "choice", nil) == "fresh" && ptQTruthy(ptQGet(b.o, "fresh_session_id", nil)) &&
				ptQTruthy(ptQGet(b.o, "session_id", nil)) && isStr && dbSvEstColdFingerprintRe().MatchString(fp) {
				fresh = append(fresh, b)
			}
		}
	}
	for _, b := range fresh {
		if b.toldAt.isF && b.toldAt.f != b.toldAt.f {
			ptQFail("db_sv_est_cold_nan_told_at") // sorted() with NaN keys
		}
	}
	sort.SliceStable(fresh, func(i, j int) bool {
		a, b := fresh[i], fresh[j]
		if pyLT(a.toldAt, b.toldAt) {
			return true
		}
		if pyLT(b.toldAt, a.toldAt) {
			return false
		}
		sa, okA := ptQGet(a.o, "session_id", nil).(string)
		sb, okB := ptQGet(b.o, "session_id", nil).(string)
		if !okA || !okB {
			ptQFail("db_sv_est_cold_sort_session_id") // a tuple tie on a non-str session_id
		}
		return sa < sb
	})

	restores := map[string]bool{}
	modStarts := map[string]float64{}
	if len(fresh) > 0 {
		var ok bool
		restores, modStarts, ok = dbSvEstColdOverlap(c, days, since, handover, modFresh)
		if !ok {
			fresh = nil // except (OSError, sqlite3.Error, ValueError)
		}
	}
	gross, cost, units := 0.0, 0.0, 0.0
	var priced, unpriced int64
	seen := map[string]bool{}
	for _, b := range fresh {
		target := dbCacheHashKey(ptQGet(b.o, "fresh_session_id", nil))
		if seen[target] {
			continue
		}
		seen[target] = true
		if !(pyLE(cutoff, b.toldAt) && pyLE(b.toldAt, pyFl(now))) {
			continue
		}
		sid := ptQGet(b.o, "session_id", nil)
		modAt, hasMod := modStarts[dbCacheHashKey(sid)]
		if restores[target] || (hasMod && pyLE(b.toldAt, pyFl(modAt)) &&
			pyLE(pyFl(modAt), pyAddN(b.toldAt, pyI(dbSvEstColdChoiceWindow)))) {
			continue
		}
		if dbSvEstResumeLeanCredited(c, sid) {
			continue
		}
		g, k, u, ok := dbSvEstColdNet(c, b.o)
		if !ok {
			unpriced++
			continue
		}
		gross = float64(gross + g)
		cost = float64(cost + k)
		units = float64(units + u)
		priced++
	}
	for _, f := range []float64{gross, cost, units} {
		if f != f || f-f != 0 {
			ptQFail("db_sv_est_cold_not_finite") // json.dumps would write Infinity / NaN
		}
	}
	return jsonObj{
		{"label", dbSvEstColdLabel},
		{"events", priced},
		{"unpriced_events", unpriced},
		{"gross_usd", pyRoundN(pyFl(gross), 4).f},
		{"handover_cost_usd", pyRoundN(pyFl(cost), 4).f},
		{"cost_saved_usd", pyRoundN(pyFl(float64(gross-cost)), 4).f},
		{"limit_units_saved", pyRoundN(pyFl(units), 2).f},
	}
}

// dbSvEstColdOverlap is cold_guard._overlapping_credits: the restored targets and the
// mod_fresh start epochs (both keyed by dbCacheHashKey); ok=false where it raises OSError,
// sqlite3.Error or ValueError.
func dbSvEstColdOverlap(c *dbCtx, days int64, since string, handover jsonObj, modFresh any) (map[string]bool, map[string]float64, bool) {
	restores := map[string]bool{}
	modStarts := map[string]float64{}
	hc, okH := dbSvCoreFloatOrSkip(ptQGet(handover, "cost_saved_usd", nil))
	if !okH {
		ptQFail("db_sv_est_cold_handover_cost")
	}
	handoverCounted := hc > 0
	modCounted := dbSvEstModFreshAdditive(modFresh, handover) > 0
	if !handoverCounted && !modCounted {
		return restores, modStarts, true
	}
	cutoffISO := dbSvCoreCutoffISO(c, days)
	db, err := c.DB()
	if err != nil {
		return nil, nil, false
	}
	if handoverCounted {
		var restored, paths [][]any
		if dbSvCoreTry(func() {
			restored, err = db.query("SELECT DISTINCT session_id FROM "+colCountedTable(db, "savings_events")+
				" WHERE event_type='checkpoint_restore' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
			if err != nil {
				dbSvCoreThrow("sqlite3.Error")
			}
			paths, err = db.query("SELECT jsonl_path FROM session_log WHERE date >= ?", dbSvCoreCutoffDate(c, days))
			if err != nil {
				dbSvCoreThrow("sqlite3.Error")
			}
		}) {
			return nil, nil, false
		}
		ids := map[string]bool{}
		for _, r := range restored {
			ids[dbSvEstKey(r[0])] = true
		}
		for _, r := range paths {
			if !dbPricingSQLTruthy(r[0]) {
				continue
			}
			p, isStr := r[0].(string)
			if !isStr {
				ptQFail("db_sv_est_cold_path_type") // Path(non-str): TypeError, not caught
			}
			if k := "s" + ptQStemOf(p); ids[k] {
				restores[k] = true
			}
		}
	}
	if modCounted {
		bound := since
		if bound == "" {
			bound = cutoffISO
		}
		rows, err := db.query("SELECT session_uuid, timestamp FROM mod_fresh_receipts "+
			"WHERE timestamp >= ? AND estimated_usd > 0", bound)
		if err != nil {
			return nil, nil, false
		}
		for _, r := range rows {
			stamp, isStr := r[1].(string)
			if !isStr {
				ptQFail("db_sv_est_cold_mod_stamp_type") // fromisoformat(non-str): TypeError
			}
			ep, st := isoEpoch(c.Env, stamp, true)
			switch st {
			case ptQISOInvalid:
				return nil, nil, false // ValueError
			case ptQISOUnsure:
				ptQFail("db_sv_est_cold_mod_stamp_unsure")
			}
			modStarts[dbSvEstKey(r[0])] = ep
		}
	}
	return restores, modStarts, true
}

// dbSvEstResumeLeanCredited is continuity._resume_lean_already_credited(target).
func dbSvEstResumeLeanCredited(c *dbCtx, target any) bool {
	if !ptQTruthy(target) || !ssStructExists(c.TrendsDB) {
		return false
	}
	var arg any
	switch x := target.(type) {
	case string:
		arg = x
	case bool:
		arg = int64(1) // truthy
	case json.Number:
		n, _ := ptQNumOf(x)
		arg = n.value()
	default:
		return false // a list or dict does not bind: sqlite3.Error
	}
	db := dbSvCoreDB(c)
	found := false
	if dbSvCoreTry(func() {
		row, err := db.queryRow("SELECT 1 FROM savings_events WHERE event_type='resume_lean' "+
			"AND (session_id = ? OR session_uuid = ?) LIMIT 1", arg, arg)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		found = row != nil
	}) {
		return false
	}
	return found
}

// dbSvEstColdNet is cold_guard._net_estimate(facade, block): ok=false for None and for the
// KeyError / TypeError / ValueError estimate catches.
func dbSvEstColdNet(c *dbCtx, block jsonObj) (gross, cost, units float64, ok bool) {
	handover, isObj := ptQGet(block, "handover", nil).(jsonObj)
	if !isObj {
		return 0, 0, 0, false // None, or a subscript TypeError
	}
	wu, has := jsonObjGet(handover, "write_unknown")
	if !has || ptQTruthy(wu) {
		return 0, 0, 0, false
	}
	model, hasM := jsonObjGet(block, "model")
	ctx, hasC := jsonObjGet(block, "context")
	if !hasM || !hasC {
		return 0, 0, 0, false
	}
	old, okOld := dbSvEstColdCard(c, model, ctx)
	ttl, hasT := jsonObjGet(block, "ttl")
	if !okOld || !hasT {
		return 0, 0, 0, false
	}
	oldWrite, okW := dbSvEstColdRate(old, dbSvEstColdWriteKey(ttl))
	oldRead, okR := dbSvEstColdRate(old, "cache_read")
	if !okW || !okR {
		return 0, 0, 0, false
	}
	ctxN, isNum := ptQNumOf(ctx)
	if !isNum {
		return 0, 0, 0, false // str * float: TypeError
	}
	g := pyMulN(ctxN, pySubN(pyFl(oldWrite), pyFl(oldRead)))
	hm, hasHM := jsonObjGet(handover, "model")
	hc, hasHC := jsonObjGet(handover, "context")
	if !hasHM || !hasHC {
		return 0, 0, 0, false
	}
	recipient, okRec := dbSvEstColdCard(c, hm, hc)
	if !okRec {
		return 0, 0, 0, false
	}
	k := pyFl(0.0)
	for _, t := range []string{"1h", "5m"} {
		tokens, hasTok := jsonObjGet(handover, "write_"+t)
		if !hasTok {
			return 0, 0, 0, false
		}
		if !ptQTruthy(tokens) {
			continue
		}
		write, okWr := dbSvEstColdRate(recipient, dbSvEstColdWriteKey(t))
		if !okWr {
			return 0, 0, 0, false
		}
		n, isNum := ptQNumOf(tokens)
		if !isNum {
			return 0, 0, 0, false // TypeError
		}
		k = pyAddN(k, pyMulN(n, pyFl(write)))
	}
	oldInput, okOI := dbSvEstColdRate(old, "input")
	newInput, okNI := dbSvEstColdRate(recipient, "input")
	u := pyFl(0.0)
	if okOI && oldInput != 0 {
		u = pyDivN(g, pyFl(oldInput))
	}
	if k.truthy() && okNI && newInput != 0 {
		u = pySubN(u, pyDivN(k, pyFl(newInput)))
	}
	return pyDivN(g, pyI(1_000_000)).float(), pyDivN(k, pyI(1_000_000)).float(), u.float(), true
}

// dbSvEstColdWriteKey is cold_guard._write_key(ttl).
func dbSvEstColdWriteKey(ttl any) string {
	if ttl == "1h" {
		return "cache_write_1h"
	}
	return "cache_write"
}

// dbSvEstColdRate is cold_guard._rate(card, key): ok=false for None.
func dbSvEstColdRate(card map[string]float64, key string) (float64, bool) {
	r, has := card[key]
	if !has || r != r || r-r != 0 || r < 0 {
		return 0, false
	}
	return r, true
}

// dbSvEstColdCard is cold_guard._price_card(facade, model, context) (nil = {}); ok=false where
// _counted_exact_card raises (a context that does not compare with the threshold).
func dbSvEstColdCard(c *dbCtx, model, context any) (map[string]float64, bool) {
	m, isStr := model.(string)
	if !isStr || m == "" {
		return nil, true
	}
	var prompt *int64
	switch x := context.(type) {
	case nil:
	case json.Number:
		if !pyNumberIsInt(x) {
			ptQFail("db_sv_est_cold_float_context")
		}
		n, _ := ptQNumOf(x)
		prompt = &n.i
	case int64:
		prompt = &x
	default:
		ptQFail("db_sv_est_cold_context_type")
	}
	return dbPricingExactCard(c, m, "", prompt), true
}
