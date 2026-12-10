//go:build windows

package main

// db_sbar_savings_windows.go: the savings object of the status bar and the extras its
// cache carries (unit "statusbar-compute"; it has no data-model key, so nothing is
// registered with dbRegister: the `status-bar` subcommand in db_sbar_payload_windows.go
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
// Hand-offs (ptQFail): a value Python would raise on outside its sqlite3 except clause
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
)

const (
	dbSbarDays       = 30
	dbSbarNoSavings  = "no savings recorded yet"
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
type dbSbarSQL struct{ err *sqlError }

func dbSbarMust(err error) {
	if err == nil {
		return
	}
	if pe := colDBErr(err); pe != nil {
		panic(dbSbarSQL{pe})
	}
	ptQFail("db_sbar_query_error_not_sqlite")
}

// dbSbarCatchSQL runs fn; the sqlite3.Error it raised, or nil.
func dbSbarCatchSQL(fn func()) (pe *sqlError) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case dbSbarSQL:
			pe = r.err
		case colDBError:
			if pe = colDBErr(r.err); pe == nil {
				ptQFail("db_sbar_db_error_not_sqlite")
			}
		default:
			panic(r)
		}
	}()
	fn()
	return nil
}

// dbSbarGuard turns a raise of the reused savings code into a hand-off: sync would catch it
// and log its text.
func dbSbarGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_sbar_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_sbar_db_error")
	case fallbackErr:
		ptQFail("db_sbar_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_sbar_uncaught_" + colReasonSlug(r.what))
	case dbCacheRaise:
		ptQFail("db_sbar_uncaught_" + colReasonSlug(r.why))
	case dbSvRouteRaise:
		ptQFail("db_sbar_uncaught_" + colReasonSlug(r.kind))
	case dbSvStoryExc:
		ptQFail("db_sbar_uncaught_" + colReasonSlug(r.what))
	case dkModExc:
		ptQFail("db_sbar_uncaught_" + colReasonSlug(r.class))
	case colCtdAbort:
		ptQFail("db_sbar_uncaught_counted")
	default:
		panic(r)
	}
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
	ptQFail("db_sbar_bucket_not_text")
	return ""
}

// dbSbarSERow is one (event_type, cnt, tok, cost) savings_events aggregate with `tok or 0`
// and `cost or 0.0` applied.
func dbSbarSERow(r []any) dbSvCoreRow {
	et, ok := r[1].(string)
	if !ok {
		ptQFail("db_sbar_event_type_not_text") // a None (or other) dict key: not reproduced
	}
	cnt, isInt := r[2].(int64)
	if !isInt {
		ptQFail("db_sbar_event_count_type")
	}
	row := dbSvCoreRow{EventType: et, Events: cnt, Cost: pyFl(0.0)}
	switch x := r[3].(type) {
	case nil:
	case int64:
		row.Tokens = x
	default:
		ptQFail("db_sbar_tokens_not_int")
	}
	switch x := r[4].(type) {
	case nil:
	case int64:
		if x != 0 {
			row.Cost = pyI(x)
		}
	case float64:
		if x != 0 {
			row.Cost = pyFl(x)
		}
	default:
		ptQFail("db_sbar_cost_type")
	}
	return row
}

// dbSbarFeat is one feature entry of a compression bucket.
type dbSbarFeat struct {
	events, saved int64
	cost          pyNum
}

type dbSbarFeats struct {
	order []string
	by    map[string]*dbSbarFeat
}

// dbSbarBuckets mirrors _realized_savings_buckets(conn, cutoff, session_uuid=sid,
// by_day=byDay). A sqlite3.Error is raised as dbSbarSQL.
func dbSbarBuckets(c *dbCtx, db *sqlDB, cutoff string, sid *string, byDay bool) map[string]dbSbarBucket {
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
	seTable := colCountedTable(db, "savings_events")
	cols, err := dbPricingColumns(db, colCountedTable(db, "savings_events"))
	dbSbarMust(err)
	kind := dbPricingReexpandType("")
	if !cols["detail"] {
		kind = "event_type"
	}
	seSQL := "SELECT " + day + ", " + kind + ", COUNT(*), SUM(tokens_saved), " +
		"SUM(cost_saved_usd) FROM " + seTable + " WHERE timestamp >= ? " + scope +
		"GROUP BY 1, 2 ORDER BY 4 DESC"
	ceSQL := "SELECT " + day + ", feature, COUNT(*), SUM(original_tokens), " +
		"SUM(compressed_tokens), model, session_uuid, session_id FROM " + colCountedTable(db, "compression_events") + " " +
		"WHERE timestamp >= ? " + scope +
		"AND (tier IS NULL OR tier = 'measured') " +
		"GROUP BY 1, feature, model, session_uuid, session_id"
	seRows, err := db.query(seSQL, params...)
	dbSbarMust(err)
	ceRows, err := db.query(ceSQL, params...)
	dbSbarMust(err)
	var uuids []any
	for _, r := range ceRows {
		if !dbSvCoreKnownModel(c, r[5]) {
			uuids = append(uuids, r[6])
		}
	}
	// _compression_session_rates ignores its session_ids argument.
	rates := dbSvCoreSessionRates(c, db, uuids)
	rep := dbPricingSessionModelReprice(c, db, cutoff, sid, true)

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
	deltas := map[string][]dbPricingRepriceDelta{}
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
			list = append(list, dbPricingRepriceDelta{EventType: d.EventType, USD: float64(0.0 + d.USD)})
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
		saved := pySubN(pyI(dbSvCoreSQLIntOr0(r[3])), pyI(dbSvCoreSQLIntOr0(r[4]))).i
		rate, _ := dbSvCoreRateCoverage(c, r[5], r[6], rates)
		fs, ok := ce[k]
		if !ok {
			fs = &dbSbarFeats{by: map[string]*dbSbarFeat{}}
			ce[k] = fs
			note(k)
		}
		e, ok := fs.by[feature]
		if !ok {
			e = &dbSbarFeat{cost: pyFl(0.0)}
			fs.by[feature] = e
			fs.order = append(fs.order, feature)
		}
		e.events = pyAddN(pyI(e.events), pyI(cnt)).i
		e.saved = pyAddN(pyI(e.saved), pyI(saved)).i
		piece := pyRoundN(pyDivN(pyMulN(pyI(saved), rate), pyI(1_000_000)), 6)
		e.cost = pyRoundN(pyAddN(e.cost, piece), 6)
	}

	out := map[string]dbSbarBucket{}
	for _, k := range keys {
		net := dbSvCoreNetRealized(se[k], deltas[k])
		byCat := net.ByCategory
		feats := jsonObj{}
		if fs := ce[k]; fs != nil {
			for _, f := range fs.order {
				e := fs.by[f]
				feats = append(feats, jsonKV{f, jsonObj{
					{"events", e.events}, {"tokens_saved", e.saved}, {"cost_saved_usd", e.cost.value()},
				}})
			}
		}
		aTok, aCost, aEvents := dbSvCoreMergeV5(&byCat, feats)
		out[k] = dbSbarBucket{
			tokens: pyAddN(pyI(net.TotalTokens), pyI(aTok)).i,
			usd:    pyRoundN(pyFl(float64(net.TotalCost+aCost)), 4).f,
			events: pyAddN(pyI(net.TotalEvents), pyI(aEvents)).i,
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
func dbSbarReadBuckets(c *dbCtx, cutoff, sid string) (r dbSbarRead, pe *sqlError) {
	db, ok := sqlConnectRO(c.TrendsDB, dbSbarROTimeout)
	if !ok {
		return r, &sqlError{class: "OperationalError", msg: "unable to open database file"}
	}
	defer db.close()
	pe = dbSbarCatchSQL(func() {
		dbSbarMust(db.begin("BEGIN"))
		rows, err := db.query("SELECT 1 FROM counted_reread LIMIT 1")
		dbSbarMust(err)
		r.hasCounted = len(rows) > 0
		r.days = dbSbarBuckets(c, db, cutoff, nil, true)
		r.window = dbSbarBuckets(c, db, cutoff, nil, false)[""]
		r.sess = dbSbarBuckets(c, db, "", &sid, false)[""]
		dbSbarMust(db.commit())
	})
	return r, pe
}

// dbSbarSavingsOrReason mirrors _status_bar_savings_or_reason(session_id): the savings
// object, or nil and the reason.
func dbSbarSavingsOrReason(c *dbCtx, sid string) (jsonObj, string) {
	defer dbSbarGuard()
	return dbSbarSavingsAttempt(c, sid, false)
}

func dbSbarSavingsAttempt(c *dbCtx, sid string, retried bool) (jsonObj, string) {
	if !ptQExists(c.TrendsDB) {
		return nil, dbSbarNoSavings
	}
	now := c.Now().In(c.Loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	first := today.AddDate(0, 0, -(dbSbarDays - 1))
	cutoff := first.Format("2006-01-02T15:04:05")
	r, pe := dbSbarReadBuckets(c, cutoff, sid)
	if pe != nil {
		if pe.class != "OperationalError" {
			return nil, dbSbarUnreadable
		}
		msg := strings.ToLower(pe.msg)
		switch {
		case strings.Contains(msg, "locked") || strings.Contains(msg, "busy"):
			return nil, dbSbarBusy
		case strings.Contains(msg, "no such column") || strings.Contains(msg, "no such table"):
			// A database from before these columns: the normal writer migrates it once.
			dbCountedInitDB(c)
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
		daily[i] = jsonObj{{"date", d}, {"tokens", b.tokens}, {"usd", b.usd}}
	}
	headline := dbSbarMerged(c)
	counted := jsonObj{{"available", false}}
	if r.hasCounted {
		counted = dbCountedSummary(c, dbSbarDays, true)
	}
	headline = jsonObjSet(headline, "counted_period", counted)
	headline = jsonObjSet(headline, "token_headline", dbSvStoryTokenHeadline(headline))
	headline = dbCountedApplyOneshotPricing(headline, counted)
	headline = jsonObjSet(headline, "action_savings", dbSvStoryAction(headline, counted))
	status := dbSvStoryHeadline(headline)
	kw, _ := jsonObjGet(headline, "keepwarm_estimated")
	status, note := dbSbarKeepwarmNote(c, status, kw)
	shown, measured := dbSbarSavedTokens(headline)
	if measured == 0 && r.window.tokens > 0 {
		return nil, dbSbarBusy
	}
	total, _ := jsonObjGet(headline, "total_cost_usd")
	return jsonObj{
		{"unit", "tokens"},
		{"session_tokens", r.sess.tokens},
		{"session_usd", r.sess.usd},
		{"daily", daily},
		{"total_30d_usd", total},
		{"total_30d_tokens", shown},
		{"total_30d_measured_tokens", measured},
		{"savings_headline", status},
		{"keepwarm_note", note},
		{"computed_at", dbEpoch(c.Now())},
	}, ""
}

// dbSbarMerged is _get_merged_savings(days=30) inside skip_cache_scan(), in the savings
// payload's key order (only the values are read).
func dbSbarMerged(c *dbCtx) jsonObj {
	// skip_cache_scan: _estimate_cache_drop_savings sees health = {} (its zero block).
	c.Memo("db_cache.drop:"+strconv.Itoa(dbSbarDays), func() any { return dbCacheDrop{out: jsonObj{}} })
	parts := map[string]any{}
	for _, kv := range dbSvCoreMerged(c, dbSbarDays, "") {
		parts[kv.k] = kv.v
	}
	res, err := c.Result("savings-structural")
	if err != nil {
		ptQFail("db_sbar_structural_unit_failed")
	}
	structural, _ := res.(jsonObj)
	for _, kv := range structural {
		parts[strings.TrimPrefix(kv.k, "savings.")] = kv.v
	}
	for _, kv := range dbSvEstMerged(c, dbSbarDays, "") {
		parts[kv.k] = kv.v
	}
	for _, kv := range dbSvRouteMerged(c, dbSbarDays, "") {
		parts[kv.k] = kv.v
	}
	var s jsonObj
	for _, k := range dbSavingsKeys {
		if v, ok := parts[k]; ok {
			s = append(s, jsonKV{k, v})
		}
	}
	return s
}

// ---- keepwarm_auto.status_headline -----------------------------------------------------------

// dbSbarKeepwarmNote mirrors keepwarm_auto.status_headline(facade, headline, keepwarm): the
// headline with its display extended, and the note (nil is None).
func dbSbarKeepwarmNote(c *dbCtx, headline jsonObj, keepwarm any) (jsonObj, any) {
	stopped := dbCacheHeadlessDisabled(c) == "headless-proof"
	var kw jsonObj
	activity := false
	if ptQTruthy(keepwarm) {
		d, isDict := keepwarm.(jsonObj)
		if !isDict {
			ptQFail("db_sbar_keepwarm_not_a_dict") // .get: AttributeError
		}
		kw = d
		activity = ptQTruthy(ptQGet(kw, "events", nil))
	}
	if !stopped && !activity {
		return headline, nil
	}
	money := ""
	if activity {
		v, ok := jsonObjGet(kw, "cost_saved_usd")
		if !ok {
			ptQFail("db_sbar_keepwarm_cost_missing") // KeyError
		}
		net, st := pyFloatAny(v)
		if st != pyFloatOK {
			ptQFail("db_sbar_keepwarm_cost_type")
		}
		if math.IsNaN(net) || math.IsInf(net, 0) {
			ptQFail("db_sbar_keepwarm_cost_not_finite") // f"{nan:.2f}" spelling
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
		note = dkKwHeadlessStop
	}
	if display, _ := jsonObjGet(headline, "display"); ptQTruthy(display) {
		d, isDict := display.(jsonObj)
		if !isDict {
			ptQFail("db_sbar_display_not_a_dict")
		}
		dShort, ok1 := ptQGet(d, "short", nil).(string)
		dLong, ok2 := ptQGet(d, "long", nil).(string)
		_, has1 := jsonObjGet(d, "short")
		_, has2 := jsonObjGet(d, "long")
		if !ok1 || !ok2 || !has1 || !has2 {
			ptQFail("db_sbar_display_text") // KeyError or str + non-str
		}
		nd := dbCopy(d).(jsonObj)
		nd = jsonObjSet(nd, "short", dShort+" · "+short)
		nd = jsonObjSet(nd, "long", dLong+" · "+short)
		return jsonObjSet(headline, "display", nd), note
	}
	return jsonObjSet(headline, "display", jsonObj{{"kind", nil}, {"short", short}, {"long", short}, {"url", nil}}), note
}

// ---- _dashboard_saved_tokens / story_token_total ---------------------------------------------

// dbSbarSavedTokens mirrors _dashboard_saved_tokens(summary): (shown, measured).
func dbSbarSavedTokens(s jsonObj) (int64, int64) {
	_, aOK := dbSvStoryGet(s, "action_savings").(jsonObj)
	_, hOK := dbSvStoryGet(s, "token_headline").(jsonObj)
	if !aOK || !hOK {
		ptQFail("db_sbar_saved_tokens_fallback") // never reached: both are always dicts here
	}
	return dbSbarStoryTokenTotal(s), max(0, dbSvStoryInt(dbSvStoryGet(s, "total_tokens")))
}

// dbSbarStoryTokenTotal mirrors savings_story.story_token_total(s).
func dbSbarStoryTokenTotal(s jsonObj) int64 {
	a := dbSvStoryDict(dbSvStoryGet(s, "action_savings"))
	h := dbSvStoryDict(dbSvStoryGet(s, "token_headline"))
	d := dbSvStoryDict(dbSvStoryGet(s, "structural_detail"))
	o := dbSvStoryDict(dbSvStoryGet(s, "output_reread"))
	ledger := dkModStrIs(dbSvStoryGet(d, "method"), "trim_ledger")
	var mt int64
	mu := 0.0
	if ledger {
		mt = dbSvStoryNumber(dbSvStoryGet(d, "tokens_saved"))
		mu = dbSvStoryFloat(dbSvStoryGet(d, "cost_saved_usd"))
	}
	var removed int64
	if dbSvStoryGet(h, "context_removed_tokens") != nil {
		removed = pyAddN(pyI(dbSvStoryNumber(dbSvStoryGet(h, "context_removed_tokens"))),
			pyI(dbSvStoryNumber(dbSvStoryGet(h, "output_not_generated_tokens")))).i
	} else {
		removed = pySubN(pyI(dbSvStoryNumber(dbSvStoryGet(h, "removed_tokens"))),
			pyI(dbSvStoryNumber(dbSvStoryGet(h, "reload_avoided_tokens")))).i
	}
	var total int64
	if float64(dbSvStoryFloat(dbSvStoryGet(a, "logged_usd"))-mu) != 0 {
		total = max(0, pySubN(pyI(removed), pyI(mt)).i)
	}
	if ra := dbSvStoryGet(a, "reread_available"); ra != false && dbSvStoryGet(a, "reread_usd") != nil &&
		dbSvStoryFloat(dbSvStoryGet(a, "reread_usd")) != 0 {
		total = pyAddN(pyI(total), pyI(dbSvStoryNumber(dbSvStoryGet(h, "reread_tokens")))).i
	}
	if ledger && mu > 0 {
		total = pyAddN(pyI(total), pyI(mt)).i
	}
	if ledger {
		estimate := dbSvStoryDict(dbSvStoryGet(d, "estimated"))
		if dbSvStoryFloat(dbSvStoryGet(estimate, "cost_saved_usd")) > 0 {
			total = pyAddN(pyI(total), pyI(dbSvStoryNumber(dbSvStoryGet(estimate, "tokens_saved")))).i
		}
	}
	if dbSvStoryFloat(dbSvStoryGet(o, "cost_saved_usd")) > 0 {
		total = pyAddN(pyI(total), pyI(dbSvStoryNumber(dbSvStoryGet(o, "tokens_saved")))).i
	}
	ests := dbSvStoryDict(dbSvStoryGet(a, "estimates_usd"))
	if float64(dbSvStoryFloat(dbSvStoryGet(a, "estimated_usd"))-dbSvStoryFloat(dbSvStoryGet(ests, "output_reread"))) >= 0.5 {
		total = pyAddN(pyI(total), pyI(dbSvStoryNumber(dbSvStoryGet(h, "reload_avoided_tokens")))).i
	}
	return total
}

// ---- poc_commands.status_extras --------------------------------------------------------------

// dbSbarStatusExtras mirrors poc_commands.status_extras(facade, session_id).
func dbSbarStatusExtras(c *dbCtx) jsonObj {
	return jsonObj{{"counted_headline", dbSbarCountedHeadline(c)}, {"next_action", dbSbarNextAction(c)}}
}

// dbSbarCountedHeadline mirrors counted_headline.cache_value: the since-install headline on a
// 0.1 s read-only connection (any exception gives None).
func dbSbarCountedHeadline(c *dbCtx) (out any) {
	db, ok := sqlConnectRO(c.TrendsDB, 100*time.Millisecond)
	if !ok {
		return nil
	}
	defer db.close()
	defer func() {
		switch r := recover().(type) {
		case nil:
		case ptQUnsure, runtime.Error:
			panic(r)
		case error, dbSvStoryExc, colDBError:
			out = nil
		default:
			panic(r)
		}
	}()
	if overall := dbSvCloseTotalOverall(db); overall != nil {
		return dbSvCloseHeadlineOf(c, overall, true)
	}
	return dbSvCloseHeadlineOf(c, dbSvCloseTotal(db, true), false)
}

// dbSbarNextAction mirrors next_actions.status_action.
func dbSbarNextAction(c *dbCtx) any {
	v, ok := dbSBLoad(filepath.Join(c.SnapshotDir, "next_action.json"))
	data, isObj := v.(jsonObj)
	if !ok || !isObj {
		return nil
	}
	id, _ := ptQGet(data, "id", nil).(string)
	short, isStr := ptQGet(data, "short", nil).(string)
	if !dbSbarNextIDs[id] || !isStr {
		return nil
	}
	return jsonObj{{"id", id}, {"short", runeHead(short, 40)}}
}

// ---- status_bar_refresh.for_session's query --------------------------------------------------

// dbSbarSessionBucket is the session figure for_session queries: a fresh read-only
// connection, no transaction, every row of the session.
func dbSbarSessionBucket(c *dbCtx, sid string) dbSBBucket {
	return func() (int64, float64, error) {
		db, ok := sqlConnectRO(c.TrendsDB, dbSbarROTimeout)
		if !ok {
			return 0, 0, errors.New("unable to open database file")
		}
		defer db.close()
		var b dbSbarBucket
		if pe := dbSbarCatchSQL(func() { b = dbSbarBuckets(c, db, "", &sid, false)[""] }); pe != nil {
			return 0, 0, pe
		}
		return b.tokens, b.usd, nil
	}
}
