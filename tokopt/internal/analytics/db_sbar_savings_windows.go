//go:build windows

package analytics

// db_sbar_savings_windows.go: the savings object of the status bar and the extras its
// cache carries (unit "statusbar-compute"; it has no data-model key, so nothing is
// registered with dbcore.Register: the `status-bar` subcommand in db_sbar_payload_windows.go
// calls these directly).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/dashboard._realized_savings_buckets                 dbSbarBuckets
//	_measure/dashboard._status_bar_savings_or_reason             dbSbarSavingsOrReason
//	_measure/dashboard._dashboard_saved_tokens /
//	  _measure/savings_story.story_token_total                   dbSbarSavedTokens
//	_measure/keepwarm_auto.status_headline                       dbSbarKeepwarmNote
//	_measure/poc_commands.status_extras with
//	  counted_headline.cache_value / next_actions.status_action  dbSbarStatusExtras
//	_measure/status_bar_refresh.for_session (its query)          dbSbarSessionBucket
//
// The 30-day headline is _get_merged_savings(days=30) outside any build memo, inside
// config_cache.skip_cache_scan() (the cache-drop estimator then sees no cache health):
// the merged-savings units' code is reused as it is, with the cache-drop call seeded
// empty. The cold-guard estimate is the one before any refresh, as Python's first merged
// call computes it.
//
// Hand-offs (pyx.Fail): a value Python would raise on outside its sqlite3 except clause
// (status_bar_refresh.sync would then log str(exc), which is not reproduced), and the
// reused code's own hand-offs.

import (
	"errors"
	"math"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	keepwarmpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbSbarDays       = 30
	DbSbarNoSavings  = "no savings recorded yet"
	dbSbarBusy       = "savings database busy"
	dbSbarUnreadable = "savings database unreadable"
	dbSbarROTimeout  = 2 * time.Second // _open_trends_db_readonly's default
)

// dbSbarNextIDs is next_actions.IDS.
var dbSbarNextIDs = map[string]bool{
	"apply_safe": true, "cold_fresh": true, "skill_list": true, "writes": true, "stale_reads": true, "routing": true,
}

// dbSbarBucket is one bucket of _realized_savings_buckets.
type dbSbarBucket struct {
	tokens int64
	usd    float64
	events int64
}

// ---- sqlite3 errors of the bucket queries ---------------------------------------------------

// dbSbarSQL is a sqlite3.Error the bucket queries raised.
type dbSbarSQL struct{ err *platform.SQLError }

func dbSbarMust(err error) {
	if err == nil {
		return
	}
	if pe := store.ColDBErr(err); pe != nil {
		panic(dbSbarSQL{pe})
	}
	pyx.Fail("db_sbar_query_error_not_sqlite")
}

// dbSbarCatchSQL runs fn; the sqlite3.Error it raised, or nil.
func dbSbarCatchSQL(fn func()) *platform.SQLError {
	exc, _ := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbSbarSQL, store.ColDBError:
			return true
		}
		return false
	})
	switch r := exc.(type) {
	case dbSbarSQL:
		return r.err
	case store.ColDBError:
		pe := store.ColDBErr(r.Err)
		if pe == nil {
			pyx.Fail("db_sbar_db_error_not_sqlite")
		}
		return pe
	}
	return nil
}

// ---- _realized_savings_buckets ---------------------------------------------------------------

// dbSbarBucketKey is `bucket or ""` of a bucket cell (a local day, or the empty string).
func dbSbarBucketKey(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	pyx.Fail("db_sbar_bucket_not_text")
	return ""
}

// dbSbarSERow is one (event_type, cnt, tok, cost) savings_events aggregate with `tok or 0`
// and `cost or 0.0` applied.
func dbSbarSERow(r []any) dbSvCoreRow {
	et, ok := r[1].(string)
	if !ok {
		pyx.Fail("db_sbar_event_type_not_text") // a None (or other) dict key: not reproduced
	}
	cnt, isInt := r[2].(int64)
	if !isInt {
		pyx.Fail("db_sbar_event_count_type")
	}
	row := dbSvCoreRow{EventType: et, Events: cnt, Cost: pyx.Fl(0.0)}
	switch x := r[3].(type) {
	case nil:
	case int64:
		row.Tokens = x
	default:
		pyx.Fail("db_sbar_tokens_not_int")
	}
	switch x := r[4].(type) {
	case nil:
	case int64:
		if x != 0 {
			row.Cost = pyx.I(x)
		}
	case float64:
		if x != 0 {
			row.Cost = pyx.Fl(x)
		}
	default:
		pyx.Fail("db_sbar_cost_type")
	}
	return row
}

// dbSbarFeat is one feature entry of a compression bucket.
type dbSbarFeat struct {
	events, saved int64
	cost          pyx.Num
}

type dbSbarFeats struct {
	order []string
	by    map[string]*dbSbarFeat
}

// dbSbarBuckets mirrors _realized_savings_buckets(conn, cutoff, session_uuid=sid,
// by_day=byDay). A sqlite3.Error is raised as dbSbarSQL.
func dbSbarBuckets(c *dbcore.Ctx, db *platform.SQLDB, cutoff string, sid *string, byDay bool) map[string]dbSbarBucket {
	params := []any{cutoff}
	scope := ""
	if sid != nil {
		// Other runtimes' ids are not UUIDs: their rows keep the id in session_id.
		params = append(params, *sid, *sid)
		scope = "AND (session_uuid = ? OR (session_uuid IS NULL AND session_id = ?)) "
	}
	day := "''"
	if byDay {
		day = "substr(timestamp, 1, 10)"
	}
	seTable := store.ColCountedTable(db, "savings_events")
	cols, err := dbcore.PricingColumns(db, store.ColCountedTable(db, "savings_events"))
	dbSbarMust(err)
	kind := dbcore.PricingReexpandType("")
	if !cols["detail"] {
		kind = "event_type"
	}
	seSQL := "SELECT " + day + ", " + kind + ", COUNT(*), SUM(tokens_saved), " +
		"SUM(cost_saved_usd) FROM " + seTable + " WHERE timestamp >= ? " + scope +
		"GROUP BY 1, 2 ORDER BY 4 DESC"
	ceSQL := "SELECT " + day + ", feature, COUNT(*), SUM(original_tokens), " +
		"SUM(compressed_tokens), model, session_uuid, session_id FROM " + store.ColCountedTable(db, "compression_events") + " " +
		"WHERE timestamp >= ? " + scope +
		"AND (tier IS NULL OR tier = 'measured') " +
		"GROUP BY 1, feature, model, session_uuid, session_id"
	seRows, err := db.Query(seSQL, params...)
	dbSbarMust(err)
	ceRows, err := db.Query(ceSQL, params...)
	dbSbarMust(err)
	var uuids []any
	for _, r := range ceRows {
		if !dbSvCoreKnownModel(c, r[5]) {
			uuids = append(uuids, r[6])
		}
	}
	// _compression_session_rates ignores its session_ids argument.
	rates := dbSvCoreSessionRates(c, db, uuids)
	rep := dbcore.PricingSessionModelReprice(c, db, cutoff, sid, true)

	se := map[string][]dbSvCoreRow{}
	var keys []string
	seen := map[string]bool{}
	note := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, r := range seRows {
		k := dbSbarBucketKey(r[0])
		se[k] = append(se[k], dbSbarSERow(r))
		note(k)
	}
	deltas := map[string][]dbcore.PricingRepriceDelta{}
	for _, d := range rep.Deltas {
		k := ""
		if byDay {
			k = d.Day
		}
		list := deltas[k]
		found := false
		for i := range list {
			if list[i].EventType == d.EventType {
				list[i].USD = float64(list[i].USD + d.USD)
				found = true
				break
			}
		}
		if !found {
			list = append(list, dbcore.PricingRepriceDelta{EventType: d.EventType, USD: float64(0.0 + d.USD)})
		}
		deltas[k] = list
	}

	ce := map[string]*dbSbarFeats{}
	for _, r := range ceRows {
		k := dbSbarBucketKey(r[0])
		feature, isStr := r[1].(string)
		if !isStr {
			// A non-text feature never merges (only known v5 names do), and an empty
			// bucket reads as the zero bucket.
			continue
		}
		cnt := dbSvCoreSQLIntOr0(r[2])
		saved := pyx.SubN(pyx.I(dbSvCoreSQLIntOr0(r[3])), pyx.I(dbSvCoreSQLIntOr0(r[4]))).I
		rate, _ := dbSvCoreRateCoverage(c, r[5], r[6], rates)
		fs, ok := ce[k]
		if !ok {
			fs = &dbSbarFeats{by: map[string]*dbSbarFeat{}}
			ce[k] = fs
			note(k)
		}
		e, ok := fs.by[feature]
		if !ok {
			e = &dbSbarFeat{cost: pyx.Fl(0.0)}
			fs.by[feature] = e
			fs.order = append(fs.order, feature)
		}
		e.events = pyx.AddN(pyx.I(e.events), pyx.I(cnt)).I
		e.saved = pyx.AddN(pyx.I(e.saved), pyx.I(saved)).I
		piece := pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(saved), rate), pyx.I(1_000_000)), 6)
		e.cost = pyx.RoundN(pyx.AddN(e.cost, piece), 6)
	}

	out := map[string]dbSbarBucket{}
	for _, k := range keys {
		net := dbSvCoreNetRealized(se[k], deltas[k])
		byCat := net.ByCategory
		feats := pyx.Dict{}
		if fs := ce[k]; fs != nil {
			for _, f := range fs.order {
				e := fs.by[f]
				feats = append(feats, pyx.DictItem{K: f, V: pyx.Dict{
					{K: "events", V: e.events}, {K: "tokens_saved", V: e.saved}, {K: "cost_saved_usd", V: e.cost.Value()},
				}})
			}
		}
		aTok, aCost, aEvents := dbSvCoreMergeV5(&byCat, feats)
		out[k] = dbSbarBucket{
			tokens: pyx.AddN(pyx.I(net.TotalTokens), pyx.I(aTok)).I,
			usd:    pyx.RoundN(pyx.Fl(float64(net.TotalCost+aCost)), 4).F,
			events: pyx.AddN(pyx.I(net.TotalEvents), pyx.I(aEvents)).I,
		}
	}
	return out
}

// ---- _status_bar_savings_or_reason -----------------------------------------------------------

// dbSbarRead is what the read transaction of _status_bar_savings_or_reason collects.
type dbSbarRead struct {
	hasCounted   bool
	days         map[string]dbSbarBucket
	window, sess dbSbarBucket
}

// dbSbarReadBuckets is the BEGIN ... COMMIT block on a read-only connection.
func dbSbarReadBuckets(c *dbcore.Ctx, cutoff, sid string) (r dbSbarRead, pe *platform.SQLError) {
	db, ok := platform.SQLConnectRO(c.TrendsDB, dbSbarROTimeout)
	if !ok {
		return r, &platform.SQLError{Class: "OperationalError", Msg: "unable to open database file"}
	}
	defer db.Close()
	pe = dbSbarCatchSQL(func() {
		dbSbarMust(db.Begin("BEGIN"))
		rows, err := db.Query("SELECT 1 FROM counted_reread LIMIT 1")
		dbSbarMust(err)
		r.hasCounted = len(rows) > 0
		r.days = dbSbarBuckets(c, db, cutoff, nil, true)
		r.window = dbSbarBuckets(c, db, cutoff, nil, false)[""]
		r.sess = dbSbarBuckets(c, db, "", &sid, false)[""]
		dbSbarMust(db.Commit())
	})
	return r, pe
}

// dbSbarSavingsOrReason mirrors _status_bar_savings_or_reason(session_id): the savings
// object, or nil and the reason.
func dbSbarSavingsOrReason(c *dbcore.Ctx, sid string) (pyx.Dict, string) {
	defer dbcore.Guard(dbcore.DbSbarGuard)
	return dbSbarSavingsAttempt(c, sid, false)
}

func dbSbarSavingsAttempt(c *dbcore.Ctx, sid string, retried bool) (pyx.Dict, string) {
	if !quality.PtQExists(c.TrendsDB) {
		return nil, DbSbarNoSavings
	}
	now := c.Now().In(c.Loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	first := today.AddDate(0, 0, -(dbSbarDays - 1))
	cutoff := first.Format("2006-01-02T15:04:05")
	r, pe := dbSbarReadBuckets(c, cutoff, sid)
	if pe != nil {
		if pe.Class != "OperationalError" {
			return nil, dbSbarUnreadable
		}
		msg := strings.ToLower(pe.Msg)
		switch {
		case strings.Contains(msg, "locked") || strings.Contains(msg, "busy"):
			return nil, dbSbarBusy
		case strings.Contains(msg, "no such column") || strings.Contains(msg, "no such table"):
			// A database from before these columns: the normal writer migrates it once.
			DbCountedInitDB(c)
			if retried {
				return nil, dbSbarUnreadable
			}
			return dbSbarSavingsAttempt(c, sid, true)
		}
		return nil, dbSbarUnreadable
	}
	daily := make([]any, dbSbarDays)
	for i := range daily {
		d := first.AddDate(0, 0, i).Format("2006-01-02")
		b := r.days[d]
		daily[i] = pyx.Dict{{K: "date", V: d}, {K: "tokens", V: b.tokens}, {K: "usd", V: b.usd}}
	}
	headline := dbSbarMerged(c)
	counted := pyx.Dict{{K: "available", V: false}}
	if r.hasCounted {
		counted = DbCountedSummary(c, dbSbarDays, true)
	}
	headline = quality.JsonObjSet(headline, "counted_period", counted)
	headline = quality.JsonObjSet(headline, "token_headline", DbSvStoryTokenHeadline(headline))
	headline = DbCountedApplyOneshotPricing(headline, counted)
	headline = quality.JsonObjSet(headline, "action_savings", DbSvStoryAction(headline, counted))
	status := dbSvStoryHeadline(headline)
	kw, _ := pyx.DictGet(headline, "keepwarm_estimated")
	status, note := dbSbarKeepwarmNote(c, status, kw)
	shown, measured := dbSbarSavedTokens(headline)
	if measured == 0 && r.window.tokens > 0 {
		return nil, dbSbarBusy
	}
	total, _ := pyx.DictGet(headline, "total_cost_usd")
	return pyx.Dict{
		{K: "unit", V: "tokens"},
		{K: "session_tokens", V: r.sess.tokens},
		{K: "session_usd", V: r.sess.usd},
		{K: "daily", V: daily},
		{K: "total_30d_usd", V: total},
		{K: "total_30d_tokens", V: shown},
		{K: "total_30d_measured_tokens", V: measured},
		{K: "savings_headline", V: status},
		{K: "keepwarm_note", V: note},
		{K: "computed_at", V: dbcore.Epoch(c.Now())},
	}, ""
}

// dbSbarMerged is _get_merged_savings(days=30) inside skip_cache_scan(), in the savings
// payload's key order (only the values are read).
func dbSbarMerged(c *dbcore.Ctx) pyx.Dict {
	// skip_cache_scan: _estimate_cache_drop_savings sees health = {} (its zero block).
	c.Memo("db_cache.drop:"+strconv.Itoa(dbSbarDays), func() any { return dbCacheDrop{out: pyx.Dict{}} })
	parts := map[string]any{}
	for _, kv := range DbSvCoreMerged(c, dbSbarDays, "") {
		parts[kv.K] = kv.V
	}
	res, err := c.Result("savings-structural")
	if err != nil {
		pyx.Fail("db_sbar_structural_unit_failed")
	}
	structural, _ := res.(pyx.Dict)
	for _, kv := range structural {
		parts[strings.TrimPrefix(kv.K, "savings.")] = kv.V
	}
	for _, kv := range DbSvEstMerged(c, dbSbarDays, "") {
		parts[kv.K] = kv.V
	}
	for _, kv := range DbSvRouteMerged(c, dbSbarDays, "") {
		parts[kv.K] = kv.V
	}
	parts["session_effect"] = DbEffectAttach(c, dbSbarDays) // the cost of the plugin's own notes
	var s pyx.Dict
	for _, k := range dbcore.SavingsKeys {
		if v, ok := parts[k]; ok {
			s = append(s, pyx.DictItem{K: k, V: v})
		}
	}
	return s
}

// ---- keepwarm_auto.status_headline -----------------------------------------------------------

// dbSbarKeepwarmNote mirrors keepwarm_auto.status_headline(facade, headline, keepwarm): the
// headline with its display extended, and the note (nil is None).
func dbSbarKeepwarmNote(c *dbcore.Ctx, headline pyx.Dict, keepwarm any) (pyx.Dict, any) {
	stopped := keepwarmpkg.DbCacheHeadlessDisabled(c) == "headless-proof"
	var kw pyx.Dict
	activity := false
	if pyx.PtQTruthy(keepwarm) {
		d, isDict := keepwarm.(pyx.Dict)
		if !isDict {
			pyx.Fail("db_sbar_keepwarm_not_a_dict") // .get: AttributeError
		}
		kw = d
		activity = pyx.PtQTruthy(pyx.DictGetOr(kw, "events", nil))
	}
	if !stopped && !activity {
		return headline, nil
	}
	money := ""
	if activity {
		v, ok := pyx.DictGet(kw, "cost_saved_usd")
		if !ok {
			pyx.Fail("db_sbar_keepwarm_cost_missing") // KeyError
		}
		net, st := pyx.FloatAny(v)
		if st != pyx.FloatOK {
			pyx.Fail("db_sbar_keepwarm_cost_type")
		}
		if math.IsNaN(net) || math.IsInf(net, 0) {
			pyx.Fail("db_sbar_keepwarm_cost_not_finite") // f"{nan:.2f}" spelling
		}
		sign := "+"
		if net < 0 {
			sign = "-"
		}
		money = sign + "$" + strconv.FormatFloat(math.Abs(net), 'f', 2, 64) + " est."
	}
	short := "Keep-warm " + money
	if stopped {
		short = "Keep-warm stopped"
		if activity {
			short += " " + money
		}
	}
	var note any
	if stopped {
		note = keepwarmpkg.DkKwHeadlessStop
	}
	if display, _ := pyx.DictGet(headline, "display"); pyx.PtQTruthy(display) {
		d, isDict := display.(pyx.Dict)
		if !isDict {
			pyx.Fail("db_sbar_display_not_a_dict")
		}
		dShort, ok1 := pyx.DictGetOr(d, "short", nil).(string)
		dLong, ok2 := pyx.DictGetOr(d, "long", nil).(string)
		_, has1 := pyx.DictGet(d, "short")
		_, has2 := pyx.DictGet(d, "long")
		if !ok1 || !ok2 || !has1 || !has2 {
			pyx.Fail("db_sbar_display_text") // KeyError or str + non-str
		}
		nd := dbcore.Copy(d).(pyx.Dict)
		nd = quality.JsonObjSet(nd, "short", dShort+" · "+short)
		nd = quality.JsonObjSet(nd, "long", dLong+" · "+short)
		return quality.JsonObjSet(headline, "display", nd), note
	}
	return quality.JsonObjSet(headline, "display", pyx.Dict{{K: "kind", V: nil}, {K: "short", V: short}, {K: "long", V: short}, {K: "url", V: nil}}), note
}

// ---- _dashboard_saved_tokens / story_token_total ---------------------------------------------

// dbSbarSavedTokens mirrors _dashboard_saved_tokens(summary): (shown, measured).
func dbSbarSavedTokens(s pyx.Dict) (int64, int64) {
	_, aOK := DbSvStoryGet(s, "action_savings").(pyx.Dict)
	_, hOK := DbSvStoryGet(s, "token_headline").(pyx.Dict)
	if !aOK || !hOK {
		pyx.Fail("db_sbar_saved_tokens_fallback") // never reached: both are always dicts here
	}
	return dbSbarStoryTokenTotal(s), max(0, dbSvStoryInt(DbSvStoryGet(s, "total_tokens")))
}

// dbSbarStoryTokenTotal mirrors savings_story.story_token_total(s).
func dbSbarStoryTokenTotal(s pyx.Dict) int64 {
	a := dbSvStoryDict(DbSvStoryGet(s, "action_savings"))
	h := dbSvStoryDict(DbSvStoryGet(s, "token_headline"))
	d := dbSvStoryDict(DbSvStoryGet(s, "structural_detail"))
	o := dbSvStoryDict(DbSvStoryGet(s, "output_reread"))
	ledger := keepwarmpkg.DkModStrIs(DbSvStoryGet(d, "method"), "trim_ledger")
	var mt int64
	mu := 0.0
	if ledger {
		mt = dbSvStoryNumber(DbSvStoryGet(d, "tokens_saved"))
		mu = dbSvStoryFloat(DbSvStoryGet(d, "cost_saved_usd"))
	}
	var removed int64
	if DbSvStoryGet(h, "context_removed_tokens") != nil {
		removed = pyx.AddN(pyx.I(dbSvStoryNumber(DbSvStoryGet(h, "context_removed_tokens"))),
			pyx.I(dbSvStoryNumber(DbSvStoryGet(h, "output_not_generated_tokens")))).I
	} else {
		removed = pyx.SubN(pyx.I(dbSvStoryNumber(DbSvStoryGet(h, "removed_tokens"))),
			pyx.I(dbSvStoryNumber(DbSvStoryGet(h, "reload_avoided_tokens")))).I
	}
	// Unpriced rows add no saving, but the plugin's own notes, already inside both counts,
	// still come off.
	total := pyx.SubN(pyx.I(removed), pyx.I(mt)).I
	if float64(dbSvStoryFloat(DbSvStoryGet(a, "logged_usd"))-mu) == 0 {
		total = min(0, total)
	}
	reread := dbSvStoryNumber(DbSvStoryGet(h, "reread_tokens"))
	if ra := DbSvStoryGet(a, "reread_available"); ra == false || dbSvStoryFloat(DbSvStoryGet(a, "reread_usd")) == 0 {
		reread = min(0, reread)
	}
	total = pyx.AddN(pyx.I(total), pyx.I(reread)).I
	if ledger && mu > 0 {
		total = pyx.AddN(pyx.I(total), pyx.I(mt)).I
	}
	if ledger {
		estimate := dbSvStoryDict(DbSvStoryGet(d, "estimated"))
		if dbSvStoryFloat(DbSvStoryGet(estimate, "cost_saved_usd")) > 0 {
			total = pyx.AddN(pyx.I(total), pyx.I(dbSvStoryNumber(DbSvStoryGet(estimate, "tokens_saved")))).I
		}
	}
	if dbSvStoryFloat(DbSvStoryGet(o, "cost_saved_usd")) > 0 {
		total = pyx.AddN(pyx.I(total), pyx.I(dbSvStoryNumber(DbSvStoryGet(o, "tokens_saved")))).I
	}
	ests := dbSvStoryDict(DbSvStoryGet(a, "estimates_usd"))
	if float64(dbSvStoryFloat(DbSvStoryGet(a, "estimated_usd"))-dbSvStoryFloat(DbSvStoryGet(ests, "output_reread"))) >= 0.5 {
		total = pyx.AddN(pyx.I(total), pyx.I(dbSvStoryNumber(DbSvStoryGet(h, "reload_avoided_tokens")))).I
	}
	return total
}

// ---- poc_commands.status_extras --------------------------------------------------------------

// dbSbarStatusExtras mirrors poc_commands.status_extras(facade, session_id).
func dbSbarStatusExtras(c *dbcore.Ctx) pyx.Dict {
	return pyx.Dict{{K: "counted_headline", V: dbSbarCountedHeadline(c)}, {K: "next_action", V: dbSbarNextAction(c)}}
}

// dbSbarCountedHeadline mirrors counted_headline.cache_value: the since-install headline on a
// 0.1 s read-only connection (any exception gives None).
func dbSbarCountedHeadline(c *dbcore.Ctx) (out any) {
	db, ok := platform.SQLConnectRO(c.TrendsDB, 100*time.Millisecond)
	if !ok {
		return nil
	}
	defer db.Close()
	if _, raised := platform.CatchWhere(func() {
		if overall := DbSvCloseTotalOverall(db); overall != nil {
			out = DbSvCloseHeadlineOf(c, overall, true)
		} else {
			out = DbSvCloseHeadlineOf(c, DbSvCloseTotal(db, true), false)
		}
	}, func(p any) bool {
		switch p.(type) {
		case runtime.Error: // a fault of the port goes on
			return false
		case error, dbcore.SvStoryExc, store.ColDBError:
			return true
		}
		return false
	}); raised {
		return nil
	}
	return out
}

// dbSbarNextAction mirrors next_actions.status_action.
func dbSbarNextAction(c *dbcore.Ctx) any {
	v, ok := dbSBLoad(filepath.Join(c.SnapshotDir, "next_action.json"))
	data, isObj := v.(pyx.Dict)
	if !ok || !isObj {
		return nil
	}
	id, _ := pyx.DictGetOr(data, "id", nil).(string)
	short, isStr := pyx.DictGetOr(data, "short", nil).(string)
	if !dbSbarNextIDs[id] || !isStr {
		return nil
	}
	return pyx.Dict{{K: "id", V: id}, {K: "short", V: pyx.RuneHead(short, 40)}}
}

// ---- status_bar_refresh.for_session's query --------------------------------------------------

// dbSbarSessionBucket is the session figure for_session queries: a fresh read-only
// connection, no transaction, every row of the session.
func dbSbarSessionBucket(c *dbcore.Ctx, sid string) dbSBBucket {
	return func() (int64, float64, error) {
		db, ok := platform.SQLConnectRO(c.TrendsDB, dbSbarROTimeout)
		if !ok {
			return 0, 0, errors.New("unable to open database file")
		}
		defer db.Close()
		var b dbSbarBucket
		if pe := dbSbarCatchSQL(func() { b = dbSbarBuckets(c, db, "", &sid, false)[""] }); pe != nil {
			return 0, 0, pe
		}
		return b.tokens, b.usd, nil
	}
}
