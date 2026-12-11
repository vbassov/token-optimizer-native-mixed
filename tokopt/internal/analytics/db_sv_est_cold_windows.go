//go:build windows

package analytics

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	DbSvEstColdLabel        = "Cold-session guard" // cold_guard.LABEL
	dbSvEstColdChoiceWindow = 600                  // cold_guard._CHOICE_WINDOW
)

var (
	dbSvEstColdMarkerRe      = pyx.LazyRe(`^[0-9a-f]{64}\.json$`)
	dbSvEstColdFingerprintRe = pyx.LazyRe(`^[0-9a-f]{32}:[0-9a-f]{64}$`)
)

// dbSvEstColdBlock is one block of cold_guard._blocks(marker) with its numeric told_at.
type dbSvEstColdBlock struct {
	O      pyx.JsonObj
	toldAt pyx.Num
}

// DbSvEstColdMarkers is cold_guard._markers(facade): the dict markers of
// SNAPSHOT_DIR/cold-guard in scandir order (NTFS: by name), unreadable ones skipped.
func DbSvEstColdMarkers(c *dbcore.DbCtx) []pyx.JsonObj {
	dir := filepath.Join(c.SnapshotDir, "cold-guard")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []pyx.JsonObj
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
		v, jerr := pyx.JsonLoads(text)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("db_sv_est_cold_marker_json_unsure")
		}
		if o, isObj := v.(pyx.JsonObj); jerr == nil && isObj {
			out = append(out, o)
		}
	}
	return out
}

// DbSvEstColdBlocks is cold_guard._blocks(marker).
func DbSvEstColdBlocks(marker pyx.JsonObj) []dbSvEstColdBlock {
	var out []dbSvEstColdBlock
	if prior, isList := pyx.PtQGet(marker, "previous_blocks", []any{}).([]any); isList {
		for _, b := range prior {
			if o, isObj := b.(pyx.JsonObj); isObj {
				if n, isNum := pyx.PtQNumOf(pyx.PtQGet(o, "told_at", nil)); isNum {
					out = append(out, dbSvEstColdBlock{o, n})
				}
			}
		}
	}
	if pyx.PtQGet(marker, "kind", nil) == "block" {
		if n, isNum := pyx.PtQNumOf(pyx.PtQGet(marker, "told_at", nil)); isNum {
			out = append(out, dbSvEstColdBlock{marker, n})
		}
	}
	return out
}

// dbSvEstColdGuard mirrors cold_guard.estimate(facade, days, since, handover=, mod_fresh=).
func dbSvEstColdGuard(c *dbcore.DbCtx, days int64, since string, handover pyx.JsonObj, modFresh any) pyx.JsonObj {
	now := dbcore.DbEpoch(c.Now())
	if days == 0 {
		days = 30
	}
	var cutoff pyx.Num
	haveCutoff := false
	if since != "" {
		if ep := dbcore.DbKeepwarmEpoch(c, since); ep != nil {
			cutoff, haveCutoff = pyx.Fl(*ep), true
		}
	}
	if !haveCutoff {
		cutoff = pyx.Fl(float64(now - float64(days*86400)))
	}
	var fresh []dbSvEstColdBlock
	for _, m := range DbSvEstColdMarkers(c) {
		for _, b := range DbSvEstColdBlocks(m) {
			fp, isStr := pyx.PtQGet(b.O, "prompt_fingerprint", nil).(string)
			if pyx.PtQGet(b.O, "choice", nil) == "fresh" && pyx.PtQTruthy(pyx.PtQGet(b.O, "fresh_session_id", nil)) &&
				pyx.PtQTruthy(pyx.PtQGet(b.O, "session_id", nil)) && isStr && dbSvEstColdFingerprintRe().MatchString(fp) {
				fresh = append(fresh, b)
			}
		}
	}
	for _, b := range fresh {
		if b.toldAt.IsF && b.toldAt.F != b.toldAt.F {
			pyx.PtQFail("db_sv_est_cold_nan_told_at") // sorted() with NaN keys
		}
	}
	sort.SliceStable(fresh, func(i, j int) bool {
		a, b := fresh[i], fresh[j]
		if pyx.LT(a.toldAt, b.toldAt) {
			return true
		}
		if pyx.LT(b.toldAt, a.toldAt) {
			return false
		}
		sa, okA := pyx.PtQGet(a.O, "session_id", nil).(string)
		sb, okB := pyx.PtQGet(b.O, "session_id", nil).(string)
		if !okA || !okB {
			pyx.PtQFail("db_sv_est_cold_sort_session_id") // a tuple tie on a non-str session_id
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
		target := keepwarm.DbCacheHashKey(pyx.PtQGet(b.O, "fresh_session_id", nil))
		if seen[target] {
			continue
		}
		seen[target] = true
		if !(pyx.LE(cutoff, b.toldAt) && pyx.LE(b.toldAt, pyx.Fl(now))) {
			continue
		}
		sid := pyx.PtQGet(b.O, "session_id", nil)
		modAt, hasMod := modStarts[keepwarm.DbCacheHashKey(sid)]
		if restores[target] || (hasMod && pyx.LE(b.toldAt, pyx.Fl(modAt)) &&
			pyx.LE(pyx.Fl(modAt), pyx.AddN(b.toldAt, pyx.I(dbSvEstColdChoiceWindow)))) {
			continue
		}
		if dbSvEstResumeLeanCredited(c, sid) {
			continue
		}
		g, k, u, ok := dbSvEstColdNet(c, b.O)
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
			pyx.PtQFail("db_sv_est_cold_not_finite") // json.dumps would write Infinity / NaN
		}
	}
	return pyx.JsonObj{
		{K: "label", V: DbSvEstColdLabel},
		{K: "events", V: priced},
		{K: "unpriced_events", V: unpriced},
		{K: "gross_usd", V: pyx.RoundN(pyx.Fl(gross), 4).F},
		{K: "handover_cost_usd", V: pyx.RoundN(pyx.Fl(cost), 4).F},
		{K: "cost_saved_usd", V: pyx.RoundN(pyx.Fl(float64(gross-cost)), 4).F},
		{K: "limit_units_saved", V: pyx.RoundN(pyx.Fl(units), 2).F},
	}
}

// dbSvEstColdOverlap is cold_guard._overlapping_credits: the restored targets and the
// mod_fresh start epochs (both keyed by keepwarm.DbCacheHashKey); ok=false where it raises OSError,
// sqlite3.Error or ValueError.
func dbSvEstColdOverlap(c *dbcore.DbCtx, days int64, since string, handover pyx.JsonObj, modFresh any) (map[string]bool, map[string]float64, bool) {
	restores := map[string]bool{}
	modStarts := map[string]float64{}
	hc, okH := dbSvCoreFloatOrSkip(pyx.PtQGet(handover, "cost_saved_usd", nil))
	if !okH {
		pyx.PtQFail("db_sv_est_cold_handover_cost")
	}
	handoverCounted := hc > 0
	modCounted := dbSvEstModFreshAdditive(modFresh, handover) > 0
	if !handoverCounted && !modCounted {
		return restores, modStarts, true
	}
	cutoffISO := DbSvCoreCutoffISO(c, days)
	db, err := c.DB()
	if err != nil {
		return nil, nil, false
	}
	if handoverCounted {
		var restored, paths [][]any
		if dbSvCoreTry(func() {
			restored, err = db.Query("SELECT DISTINCT session_id FROM "+store.ColCountedTable(db, "savings_events")+
				" WHERE event_type='checkpoint_restore' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
			if err != nil {
				dbSvCoreThrow("sqlite3.Error")
			}
			paths, err = db.Query("SELECT jsonl_path FROM session_log WHERE date >= ?", dbSvCoreCutoffDate(c, days))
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
			if !dbcore.DbPricingSQLTruthy(r[0]) {
				continue
			}
			p, isStr := r[0].(string)
			if !isStr {
				pyx.PtQFail("db_sv_est_cold_path_type") // Path(non-str): TypeError, not caught
			}
			if k := "s" + quality.PtQStemOf(p); ids[k] {
				restores[k] = true
			}
		}
	}
	if modCounted {
		bound := since
		if bound == "" {
			bound = cutoffISO
		}
		rows, err := db.Query("SELECT session_uuid, timestamp FROM mod_fresh_receipts "+
			"WHERE timestamp >= ? AND estimated_usd > 0", bound)
		if err != nil {
			return nil, nil, false
		}
		for _, r := range rows {
			stamp, isStr := r[1].(string)
			if !isStr {
				pyx.PtQFail("db_sv_est_cold_mod_stamp_type") // fromisoformat(non-str): TypeError
			}
			ep, st := quality.IsoEpoch(c.Env, stamp, true)
			switch st {
			case quality.PtQISOInvalid:
				return nil, nil, false // ValueError
			case quality.PtQISOUnsure:
				pyx.PtQFail("db_sv_est_cold_mod_stamp_unsure")
			}
			modStarts[dbSvEstKey(r[0])] = ep
		}
	}
	return restores, modStarts, true
}

// dbSvEstResumeLeanCredited is continuity._resume_lean_already_credited(target).
func dbSvEstResumeLeanCredited(c *dbcore.DbCtx, target any) bool {
	if !pyx.PtQTruthy(target) || !settings.SsStructExists(c.TrendsDB) {
		return false
	}
	var arg any
	switch x := target.(type) {
	case string:
		arg = x
	case bool:
		arg = int64(1) // truthy
	case json.Number:
		n, _ := pyx.PtQNumOf(x)
		arg = n.Value()
	default:
		return false // a list or dict does not bind: sqlite3.Error
	}
	db := dbSvCoreDB(c)
	found := false
	if dbSvCoreTry(func() {
		row, err := db.QueryRow("SELECT 1 FROM savings_events WHERE event_type='resume_lean' "+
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
func dbSvEstColdNet(c *dbcore.DbCtx, block pyx.JsonObj) (gross, cost, units float64, ok bool) {
	handover, isObj := pyx.PtQGet(block, "handover", nil).(pyx.JsonObj)
	if !isObj {
		return 0, 0, 0, false // None, or a subscript TypeError
	}
	wu, has := pyx.JsonObjGet(handover, "write_unknown")
	if !has || pyx.PtQTruthy(wu) {
		return 0, 0, 0, false
	}
	model, hasM := pyx.JsonObjGet(block, "model")
	ctx, hasC := pyx.JsonObjGet(block, "context")
	if !hasM || !hasC {
		return 0, 0, 0, false
	}
	old, okOld := dbSvEstColdCard(c, model, ctx)
	ttl, hasT := pyx.JsonObjGet(block, "ttl")
	if !okOld || !hasT {
		return 0, 0, 0, false
	}
	oldWrite, okW := dbSvEstColdRate(old, dbSvEstColdWriteKey(ttl))
	oldRead, okR := dbSvEstColdRate(old, "cache_read")
	if !okW || !okR {
		return 0, 0, 0, false
	}
	ctxN, isNum := pyx.PtQNumOf(ctx)
	if !isNum {
		return 0, 0, 0, false // str * float: TypeError
	}
	g := pyx.MulN(ctxN, pyx.SubN(pyx.Fl(oldWrite), pyx.Fl(oldRead)))
	hm, hasHM := pyx.JsonObjGet(handover, "model")
	hc, hasHC := pyx.JsonObjGet(handover, "context")
	if !hasHM || !hasHC {
		return 0, 0, 0, false
	}
	recipient, okRec := dbSvEstColdCard(c, hm, hc)
	if !okRec {
		return 0, 0, 0, false
	}
	k := pyx.Fl(0.0)
	for _, t := range []string{"1h", "5m"} {
		tokens, hasTok := pyx.JsonObjGet(handover, "write_"+t)
		if !hasTok {
			return 0, 0, 0, false
		}
		if !pyx.PtQTruthy(tokens) {
			continue
		}
		write, okWr := dbSvEstColdRate(recipient, dbSvEstColdWriteKey(t))
		if !okWr {
			return 0, 0, 0, false
		}
		n, isNum := pyx.PtQNumOf(tokens)
		if !isNum {
			return 0, 0, 0, false // TypeError
		}
		k = pyx.AddN(k, pyx.MulN(n, pyx.Fl(write)))
	}
	oldInput, okOI := dbSvEstColdRate(old, "input")
	newInput, okNI := dbSvEstColdRate(recipient, "input")
	u := pyx.Fl(0.0)
	if okOI && oldInput != 0 {
		u = pyx.DivN(g, pyx.Fl(oldInput))
	}
	if k.Truthy() && okNI && newInput != 0 {
		u = pyx.SubN(u, pyx.DivN(k, pyx.Fl(newInput)))
	}
	return pyx.DivN(g, pyx.I(1_000_000)).Float(), pyx.DivN(k, pyx.I(1_000_000)).Float(), u.Float(), true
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
func dbSvEstColdCard(c *dbcore.DbCtx, model, context any) (map[string]float64, bool) {
	m, isStr := model.(string)
	if !isStr || m == "" {
		return nil, true
	}
	var prompt *int64
	switch x := context.(type) {
	case nil:
	case json.Number:
		if !pyx.NumberIsInt(x) {
			pyx.PtQFail("db_sv_est_cold_float_context")
		}
		n, _ := pyx.PtQNumOf(x)
		prompt = &n.I
	case int64:
		prompt = &x
	default:
		pyx.PtQFail("db_sv_est_cold_context_type")
	}
	return dbcore.DbPricingExactCard(c, m, "", prompt), true
}
