//go:build windows

package main

// db_sv_story_close_windows.go: savings.since_install, savings.counted_headline and
// savings.overall_headline (unit "savings-closes"), with the day closes
// _dashboard_savings_data writes on its way: poc_commands.on_savings_refresh runs
// counted_closes (closes the counted days and the since-install balance in trends.db,
// then reads both headlines back) and cold_guard (resolves the held prompts; when the
// 30-day estimate moved, since_install is taken again).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	counted_closes.on_savings_refresh / refresh / _transaction / _refresh_counted /
//	  _per_day / _removal_day / _create_counted / _held / _decrease / _write_correction /
//	  _refresh_overall / _overall_evidence / _recorded_costs / _historical_sources /
//	  total / total_overall / _correction                                 below
//	counted_headline.build / build_overall / _headline / _money / _signed_money
//	                                                                      dbSvCloseHeadline
//	cold_guard.on_savings_refresh (the since_install half)                dbSvCloseBuild
//	savings._counted_rollup_rows (for_close=True)                         dbSvCloseDayAmount
//
// Order. The closes read the cold-guard markers, the pre-refresh action_savings and
// since_install; cold_guard's refresh comes after them and rewrites the markers. The
// savings-estimators unit runs that refresh (dbSvEstColdRefresh) when it is built, so this
// unit is named to be built before it, reads the 30-day payload through the entry points
// (dbSvEstMerged / dbSvRouteMerged, never their units' Results) and runs the refresh itself
// once the closes are written. If the refresh already ran, the unit hands off.
//
// Writes, as Python does: counted_day_close, counted_corrections, overall_day_close,
// overall_corrections and the token_optimizer_meta keys counted_held_since and
// overall_close_evidence, in one transaction on a read-write connection (timeout 0.25 s);
// any exception inside rolls the transaction back (refresh's `except Exception`). The two
// hooks after cold_guard (keepwarm_auto, next_actions) write files outside the data model:
// dbGapRfWriters (db_gap_refresh_*_windows.go).
//
// Hand-offs (ptQFail) beyond odd value types: keep-warm ledger rows while the since-install
// balance is closed (keepwarm_spend_summary's spend is not exposed by the port), a
// headline whose stored date does not parse (Python's build raises and leaves both keys
// unset), and the cold-guard refresh found already done.

import (
	"bytes"
	"math"
	"math/big"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func init() {
	dbRegister(dbUnit{
		ID:    "savings-closes",
		Keys:  []string{"savings.since_install", "savings.routing_window_note", "savings.counted_headline", "savings.overall_headline"},
		Deps:  []string{"savings-core", "savings-structural", "savings-counted", "savings-effect"},
		Build: dbSvCloseBuild,
	})
}

const (
	dbSvCloseHeldKey     = "counted_held_since"
	dbSvCloseEvidenceKey = "overall_close_evidence"
	dbSvCloseRecount     = "A recount could not reproduce the earlier figure for this day."
)

func dbSvCloseBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbGuard(dbSvStoryGuard)
	if _, done := c.memo["db_sv_est.cold_refresh"]; done {
		ptQFail("db_sv_story_cold_resolved_first") // the markers the closes read are gone
	}
	s, err := dbSvClosePreSummary(c)
	if err != nil {
		return nil, err
	}
	since := dbSvStorySinceInstall(c, false)
	period, _ := jsonObjGet(s, "counted_period")
	action := dbSvStoryAction(s, period)

	// counted_closes.on_savings_refresh
	sinceObj, _ := since.(jsonObj)
	allIn := dbSvStoryOrDictSafe(dbSvStoryGet(sinceObj, "all_in"))
	var windowUSD any // counted_closes: only a 30-day summary closes the window figure
	if c.savDays() == 30 {
		windowUSD = dbSvStoryGet(action, "total_usd")
	}
	dbSvCloseRefresh(c, sinceObj, dbSvStoryGet(allIn, "estimated_usd"), windowUSD)
	counted := dbSvCloseHeadline(c, false)
	overall := dbSvCloseHeadline(c, true)

	// cold_guard.on_savings_refresh
	pre, _ := jsonObjGet(dbSvEstMerged(c, c.savDays(), ""), "cold_guard_estimated")
	post := dbSvEstColdRefresh(c)
	if !dbSvCloseEq(pre, post) && since != nil {
		since = dbSvStorySinceInstall(c, true)
	}

	// keepwarm_auto.on_savings_refresh, next_actions.on_savings_refresh: they read none of the
	// keys the two refreshes above change, so the pre-refresh payload is their summary.
	dbGapRfWriters(c, s)
	sinceFinal, _ := since.(jsonObj)
	note := dbSvRouteSinceInstallNote(avDictOr(ptQGet(s, "model_routing", nil)), c.savDays(), sinceFinal)
	return jsonObj{
		{"savings.since_install", since},
		{"savings.routing_window_note", note},
		{"savings.counted_headline", counted},
		{"savings.overall_headline", overall},
	}, nil
}

// dbSvStoryOrDictSafe is `v or {}` for a value this unit built itself.
func dbSvStoryOrDictSafe(v any) jsonObj {
	d, _ := v.(jsonObj)
	return d
}

// dbSvClosePreSummary is the 30-day savings payload as it stands when on_savings_refresh
// runs (cold_guard_estimated still the merged view's), in Python's key order.
func dbSvClosePreSummary(c *dbCtx) (jsonObj, error) {
	parts := map[string]any{}
	for _, dep := range []string{"savings-core", "savings-structural", "savings-counted", "savings-effect"} {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(jsonObj)
		for _, kv := range o {
			parts[kv.k] = kv.v
		}
	}
	for _, kv := range dbSvEstMerged(c, c.savDays(), "") {
		parts["savings."+kv.k] = kv.v
	}
	for _, kv := range dbSvRouteMerged(c, c.savDays(), "") {
		parts["savings."+kv.k] = kv.v
	}
	var s jsonObj
	for _, k := range dbSavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			s = append(s, jsonKV{k, v})
		}
	}
	return s, nil
}

// ---- Python value semantics --------------------------------------------------------------------

// dbSvCloseAbort is an exception inside refresh's try: the transaction rolls back.
type dbSvCloseAbort struct{}

func dbSvCloseRaise() { panic(dbSvCloseAbort{}) }

// dbSvCloseEq is a == b for sqlite and json.loads values.
func dbSvCloseEq(a, b any) bool {
	if _, isBlob := a.([]byte); !isBlob {
		if _, isBlob := b.([]byte); !isBlob {
			na, aNum := ptQNumOf(a)
			nb, bNum := ptQNumOf(b)
			if aNum || bNum {
				if !aNum || !bNum {
					return false
				}
				switch {
				case !na.isF && !nb.isF:
					return na.i == nb.i
				case !na.isF:
					return colCtdIntEqFloat(na.i, nb.f)
				case !nb.isF:
					return colCtdIntEqFloat(nb.i, na.f)
				}
				return na.f == nb.f
			}
		}
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !dbSvCloseEq(x[i], y[i]) {
				return false
			}
		}
		return true
	case jsonObj:
		y, ok := b.(jsonObj)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			w, has := jsonObjGet(y, kv.k)
			if !has || !dbSvCloseEq(kv.v, w) {
				return false
			}
		}
		return true
	}
	ptQFail("db_sv_story_close_eq_type")
	return false
}

// dbSvCloseNum is a stored number Python compares and subtracts (TypeError otherwise).
func dbSvCloseNum(v any) pyNum {
	if _, isBlob := v.([]byte); isBlob {
		dbSvCloseRaise()
	}
	n, ok := ptQNumOf(v)
	if !ok {
		dbSvCloseRaise()
	}
	return n
}

// dbSvCloseISODate is date.fromisoformat(s).isoformat(): ok=false for a ValueError; the
// other spellings fromisoformat accepts (basic, ISO week, non-ASCII digits) hand off.
func dbSvCloseISODate(s string) (string, bool) {
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		t, err := time.Parse("2006-01-02", s)
		if err == nil && t.Year() >= 1 {
			return s, true
		}
		if ptQASCII(s) {
			return "", false
		}
	}
	if !ptQASCII(s) || strings.ContainsAny(s, "Ww") {
		ptQFail("db_sv_story_close_iso_date")
	}
	if len(s) == 8 && strings.Trim(s, "0123456789") == "" {
		ptQFail("db_sv_story_close_iso_date")
	}
	return "", false
}

// dbSvCloseDate is date.fromisoformat(v) for a value Python passes it (TypeError /
// ValueError raised).
func dbSvCloseDate(v any) time.Time {
	s, ok := v.(string)
	if !ok {
		dbSvCloseRaise()
	}
	d, ok := dbSvCloseISODate(s)
	if !ok {
		dbSvCloseRaise()
	}
	t, _ := time.Parse("2006-01-02", d)
	return t
}

// dbSvCloseDays is (a - b).days for two dates.
func dbSvCloseDays(a, b time.Time) int64 { return dbSvRouteDaysBetween(b, a) }

// dbSvCloseExec is conn.execute for a statement on the refresh connection.
func dbSvCloseExec(db *sqlDB, sql string, args ...any) {
	if _, err := db.exec(sql, args...); err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		dbSvCloseRaise()
	}
}

func dbSvCloseQuery(db *sqlDB, sql string, args ...any) [][]any {
	rows, err := db.query(sql, args...)
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		dbSvCloseRaise()
	}
	return rows
}

// dbSvCloseDecodeHeld is _decode_held(value): json.loads(value or "{}"), a dict.
func dbSvCloseDecodeHeld(v any) jsonObj {
	text := "{}"
	switch x := v.(type) {
	case nil:
	case string:
		if x != "" {
			text = x
		}
	case []byte:
		if len(x) > 0 {
			ptQFail("db_sv_story_close_meta_bytes") // json.loads decodes bytes
		}
	default:
		if dbPricingSQLTruthy(x) {
			dbSvCloseRaise() // json.loads(<number>): TypeError
		}
	}
	held, err := jsonLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("db_sv_story_close_meta_json")
	}
	d, isDict := held.(jsonObj)
	if err != nil || !isDict {
		dbSvCloseRaise() // ValueError
	}
	return d
}

// ---- counted_closes.refresh --------------------------------------------------------------------

// dbSvCloseRefresh mirrors counted_closes.on_savings_refresh's refresh call (the headlines
// are read afterwards): since is the since_install dict (nil for None), estimate and window
// the two monthly figures.
func dbSvCloseRefresh(c *dbCtx, since jsonObj, estimate, window any) {
	if _, err := os.Stat(c.TrendsDB); err != nil {
		return // not TRENDS_DB.exists()
	}
	db, err := sqlConnect(c.TrendsDB, 250*time.Millisecond, false)
	if err != nil {
		return // sqlite3.Error
	}
	defer db.close()
	nowUS := c.Now().UnixMicro()
	committed := false
	func() {
		defer func() {
			if committed {
				return
			}
			_ = db.rollback()
			switch r := recover().(type) {
			case nil, dbSvCloseAbort, colCtdAbort, dbSvStoryExc:
			case colDBError:
			default:
				panic(r)
			}
		}()
		if err := db.begin("BEGIN"); err != nil {
			dbSvCloseRaise()
		}
		version := colCtdPricingVersion
		pending, missing := dbSvCloseCounted(c, db, nowUS, version)
		if since != nil {
			dbSvCloseOverall(c, db, since, estimate, window, nowUS, version, pending, missing)
		}
		if err := db.commit(); err != nil {
			dbSvCloseRaise()
		}
		committed = true
	}()
}

// dbSvCloseRemovalDay mirrors counted_closes._removal_day(row).
func dbSvCloseRemovalDay(row colCtdRow) string {
	head := ""
	switch x := row["event_ts"].(type) {
	case nil:
	case string:
		head = runeHead(x, 10)
	default:
		if dbPricingSQLTruthy(x) {
			ptQFail("db_sv_story_close_event_ts_type") // str() of a number
		}
	}
	if d, ok := dbSvCloseISODate(head); ok {
		return d
	}
	month := ""
	switch x := row["event_month"].(type) {
	case nil:
		month = "None"
	case string:
		month = x
	default:
		ptQFail("db_sv_story_close_event_month_type")
	}
	if d, ok := dbSvCloseISODate(month + "-01"); ok {
		return d
	}
	return ""
}

// dbSvCloseDayAmount is _counted_rollup_rows(rows, conn, memo, for_close=True): the
// unrounded total_usd and removed + reread tokens of one day's rows.
func dbSvCloseDayAmount(c *dbCtx, db *sqlDB, rows []colCtdRow, memo dbCountedMixMemo) (float64, int64) {
	oneshot, reread := 0.0, 0.0
	var removed, rereadTokens int64
	for _, row := range rows {
		tokens, rereads := dbPricingPyInt(row["tokens"]), dbPricingPyInt(row["reread_tokens"])
		dbCountedAdd(&removed, tokens)
		dbCountedAdd(&rereadTokens, rereads)
		detail := colCtdRowDetail(row)
		if _, current := dbCountedCurrent(detail); current {
			oneshot += dbCountedFloatOr0(row["oneshot_usd"])
			reread += dbCountedFloatOr0(row["reread_usd"])
			dbCountedFloatOr0(colCtdGet(detail, "oneshot_class_premium_usd"))
			dbPricingPyInt(colCtdGet(detail, "reread_miss_turns"))
			dbCountedFloatOr0(colCtdGet(detail, "reread_miss_premium_usd"))
			continue
		}
		var mix, inputMix []dbCountedTerm
		if rereads != 0 {
			mix = memo.terms(c, db, row["session_uuid"], "cache_read")
		}
		if tokens != 0 {
			inputMix = memo.terms(c, db, row["session_uuid"], "input")
		}
		if inputMix != nil {
			usd, _, _ := dbCountedMixPrice(tokens, inputMix)
			oneshot += usd
		}
		if mix != nil {
			usd, _, _ := dbCountedMixPrice(rereads, mix)
			reread += usd
			dbPricingPyInt(row["turns_counted"])
		}
	}
	return float64(oneshot + reread), pyAddN(pyI(removed), pyI(rereadTokens)).i
}

// dbSvCloseDecrease mirrors _decrease(previous, current, old_version, version, pending,
// held_since, today, recount): the hold date ("" = None) and the correction (nil = None).
func dbSvCloseDecrease(previous, current pyNum, oldVersion any, version string, pending bool,
	heldSince any, today time.Time, recount string) (any, []string) {
	if pyGE(current, pySubN(previous, pyFl(0.005))) {
		return nil, nil
	}
	if !dbSvCloseEq(oldVersion, version) && !pending {
		return nil, []string{"repricing", "Prices were updated (version " + dbSvCloseStr(oldVersion) +
			" to " + version + "). Earlier days were re-priced."}
	}
	first := heldSince
	if !dbPricingSQLTruthy(heldSince) {
		first = dbSvRouteISO(today)
	}
	if dbSvCloseDays(today, dbSvCloseDate(first)) >= 7 {
		return nil, []string{"recount", recount}
	}
	return first, nil
}

// dbSvCloseStr is f"{v}" of a stored pricing version.
func dbSvCloseStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyFloatStr(x)
	}
	ptQFail("db_sv_story_close_version_type")
	return ""
}

func dbSvCloseCorrection(db *sqlDB, tier, day, stamp string, before, after any, reason []string) {
	dbSvCloseExec(db, "INSERT INTO "+tier+`_corrections
        (day, applied_at, from_usd, to_usd, reason_code, reason_text)
        VALUES (?, ?, ?, ?, ?, ?)`, day, stamp, before, after, reason[0], reason[1])
}

// dbSvCloseCounted mirrors _refresh_counted(facade, conn, today, stamp, version): pending and
// the stored days whose source rows are gone.
func dbSvCloseCounted(c *dbCtx, db *sqlDB, nowUS int64, version string) (bool, []string) {
	today, _ := time.Parse("2006-01-02", colCtdISO(nowUS)[:10])
	stamp := dbCountedISOUTC(nowUS)
	sel := dbCountedSelectedRows(db)
	pending := false
	for _, row := range sel.rows {
		if dbPricingSQLTruthy(row["session_uuid"]) && dbCountedAwaitsRescore(row) {
			pending = true
		}
	}
	// _per_day
	groups := map[string][]colCtdRow{}
	var groupOrder []string
	for _, row := range sel.rows {
		day := dbSvCloseRemovalDay(row)
		if _, seen := groups[day]; !seen {
			groupOrder = append(groupOrder, day)
		}
		groups[day] = append(groups[day], row)
	}
	memo := dbCountedMixMemo{}
	type amount struct {
		usd    float64
		tokens int64
	}
	amounts := map[string]amount{}
	for _, day := range groupOrder {
		usd, tokens := dbSvCloseDayAmount(c, db, groups[day], memo)
		if math.IsNaN(usd) || math.IsInf(usd, 0) {
			dbSvCloseRaise() // ValueError("invalid counted amount")
		}
		amounts[day] = amount{usd, tokens}
	}

	for _, sql := range []string{`CREATE TABLE IF NOT EXISTS counted_day_close (
        day TEXT PRIMARY KEY, usd REAL NOT NULL, tokens INTEGER NOT NULL,
        pricing_version TEXT, updated_at TEXT NOT NULL)`, `CREATE TABLE IF NOT EXISTS counted_corrections (
        id INTEGER PRIMARY KEY AUTOINCREMENT, day TEXT NOT NULL, applied_at TEXT NOT NULL,
        from_usd REAL NOT NULL, to_usd REAL NOT NULL, reason_code TEXT NOT NULL, reason_text TEXT NOT NULL)`,
		"CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)"} {
		dbSvCloseExec(db, sql)
	}
	type closed struct{ usd, tokens, pricing any }
	stored := map[string]closed{}
	for _, r := range dbSvCloseQuery(db, "SELECT day, usd, tokens, pricing_version FROM counted_day_close") {
		day, isStr := r[0].(string)
		if !isStr {
			ptQFail("db_sv_story_close_day_type")
		}
		stored[day] = closed{r[1], r[2], r[3]}
	}
	held := jsonObj{}
	if row := dbSvCloseQuery(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", dbSvCloseHeldKey); len(row) > 0 {
		held = dbSvCloseDecodeHeld(row[0][0])
	}
	for _, kv := range held {
		if _, isStr := kv.v.(string); !isStr {
			ptQFail("db_sv_story_close_held_value") // compared and dumped below
		}
	}
	priorHeld := dbCopy(held).(jsonObj)
	sourceDays := map[string]bool{}
	for _, row := range sel.stored {
		sourceDays[dbSvCloseRemovalDay(row)] = true
	}
	var missing []string
	for day := range stored {
		if !sourceDays[day] {
			missing = append(missing, day)
			held = dbSvCloseDel(held, day)
		}
	}
	sort.Strings(missing)
	dayset := map[string]bool{}
	for day := range amounts {
		dayset[day] = true
	}
	for day := range stored {
		if sourceDays[day] {
			dayset[day] = true
		}
	}
	days := make([]string, 0, len(dayset))
	for day := range dayset {
		days = append(days, day)
	}
	sort.Strings(days)
	for _, day := range days {
		a, has := amounts[day]
		var current any = 0.0
		var tokens any = int64(0)
		if has {
			current, tokens = a.usd, a.tokens
		}
		var savedVersion any = version
		if st, in := stored[day]; in {
			previous := dbSvCloseNum(st.usd)
			cur := dbSvCloseNum(current)
			first, correction := dbSvCloseDecrease(previous, cur, st.pricing, version, pending,
				ptQGet(held, day, nil), today, dbSvCloseRecount)
			if first != nil {
				held = jsonObjSet(held, day, first)
			} else {
				held = dbSvCloseDel(held, day)
			}
			if correction != nil {
				dbSvCloseCorrection(db, "counted", day, stamp, previous.value(), cur.value(), correction)
			} else if pyLE(cur, previous) {
				if dbSvCloseEq(cur.value(), previous.value()) {
					pt := dbSvCloseNum(st.tokens)
					if pyGT(pt, dbSvCloseNum(tokens)) {
						tokens = st.tokens
					}
				} else {
					tokens = st.tokens
				}
				current = st.usd
			}
			if pending && correction == nil {
				savedVersion = st.pricing
			}
			if dbSvCloseEq(current, st.usd) && dbSvCloseEq(tokens, st.tokens) && dbSvCloseEq(savedVersion, st.pricing) {
				continue
			}
		} else if pyLT(dbSvCloseNum(current), pyI(0)) {
			dbSvCloseCorrection(db, "counted", day, stamp, 0.0, current,
				[]string{"net_debit", "Recorded costs exceeded the savings for this day."})
		}
		dbSvCloseExec(db, `INSERT INTO counted_day_close (day, usd, tokens, pricing_version, updated_at)
            VALUES (?, ?, ?, ?, ?) ON CONFLICT(day) DO UPDATE SET
            usd=excluded.usd, tokens=excluded.tokens, pricing_version=excluded.pricing_version,
            updated_at=excluded.updated_at`, day, current, tokens, savedVersion, stamp)
	}
	if !dbSvCloseEq(held, priorHeld) {
		dbSvCloseExec(db, "INSERT OR REPLACE INTO token_optimizer_meta(key, value) VALUES (?, ?)",
			dbSvCloseHeldKey, jsonDumps(held, true, true))
	}
	return pending, missing
}

// dbSvCloseDel is d.pop(key, None) on an ordered dict.
func dbSvCloseDel(d jsonObj, key string) jsonObj {
	for i := range d {
		if d[i].k == key {
			out := append(jsonObj{}, d[:i]...)
			return append(out, d[i+1:]...)
		}
	}
	return d
}

// dbSvCloseOverall mirrors _refresh_overall(facade, conn, since_install, monthly, now,
// version, pending, missing).
func dbSvCloseOverall(c *dbCtx, db *sqlDB, since jsonObj, estimate, rolling any, nowUS int64,
	version string, pending bool, missing []string) {
	allIn := dbSvStoryOrDictSafe(dbSvStoryGet(since, "all_in"))
	total := dbSvStoryGet(allIn, "total_usd")
	installDate := dbSvStoryGet(since, "install_date")
	if total == nil || !ptQTruthy(installDate) {
		return
	}
	current, isFloat := total.(float64)
	sinceDay, isStr := installDate.(string)
	if !isFloat || !isStr {
		ptQFail("db_sv_story_close_since_types")
	}
	sinceDay, ok := dbSvCloseISODate(sinceDay)
	if !ok || math.IsNaN(current) || math.IsInf(current, 0) {
		return
	}
	dbSvCloseExec(db, `CREATE TABLE IF NOT EXISTS overall_day_close (
        day TEXT PRIMARY KEY, usd REAL NOT NULL, since TEXT NOT NULL, pricing_version TEXT,
        held_since TEXT, estimated_usd REAL, last_30d_usd REAL)`)
	dbSvCloseExec(db, `CREATE TABLE IF NOT EXISTS overall_corrections (
        id INTEGER PRIMARY KEY AUTOINCREMENT, day TEXT NOT NULL, applied_at TEXT NOT NULL,
        from_usd REAL NOT NULL, to_usd REAL NOT NULL, reason_code TEXT NOT NULL, reason_text TEXT NOT NULL)`)
	var prior []any
	if rows := dbSvCloseQuery(db, `SELECT day, usd, since, pricing_version, held_since, estimated_usd, last_30d_usd
        FROM overall_day_close ORDER BY day DESC LIMIT 1`); len(rows) > 0 {
		prior = rows[0]
	}
	today, _ := time.Parse("2006-01-02", colCtdISO(nowUS)[:10])
	stamp := dbCountedISOUTC(nowUS)
	var day any = dbSvRouteISO(today)
	var heldSince any
	pending = pending || ptQTruthy(dbSvStoryGet(allIn, "remeasuring")) || ptQTruthy(dbSvStoryGet(allIn, "routing_pending"))
	var savedVersion any = version
	cur := pyFl(current)
	prevEvidence := cur
	if prior != nil {
		prevEvidence = dbSvCloseNum(prior[1])
	}
	debit, missingSources := dbSvCloseEvidence(c, db, sinceDay, float64(nowUS)/1e6, current, prevEvidence)
	var sinceOut any = sinceDay
	if prior != nil {
		oldDay, previous, oldSince, oldVersion, first, oldEstimate, oldRolling :=
			prior[0], dbSvCloseNum(prior[1]), prior[2], prior[3], prior[4], prior[5], prior[6]
		if estimate == nil {
			estimate = oldEstimate
		}
		if rolling == nil {
			rolling = oldRolling
		}
		od, isStr := oldDay.(string)
		oldSinceStr, isStr2 := oldSince.(string)
		if !isStr || !isStr2 {
			dbSvCloseRaise() // str vs non-str comparison: TypeError
		}
		dayStr := day.(string)
		if od > dayStr {
			dayStr = od
		}
		day = dayStr
		sinceStr := sinceDay
		if oldSinceStr < sinceStr {
			sinceStr = oldSinceStr
		}
		sinceOut = sinceStr
		if debit != 0 {
			after := pyRoundN(pySubN(previous, pyFl(debit)), 2)
			dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.value(), after.value(),
				[]string{"net_debit", "New recorded costs reduced since-install savings."})
			previous = after
		}
		anyMissing := false
		for _, m := range missing {
			if m >= sinceStr {
				anyMissing = true
			}
		}
		if missingSources || anyMissing {
			cur = pyMaxN(previous, cur)
			savedVersion = oldVersion
		} else {
			var correction []string
			heldSince, correction = dbSvCloseDecrease(previous, cur, oldVersion, version, pending, first, today,
				"A recount could not reproduce the earlier since-install savings total.")
			if correction != nil {
				dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.value(), cur.value(), correction)
			} else {
				cur = pyMaxN(previous, cur)
				if pending {
					savedVersion = oldVersion
				}
			}
		}
	}
	dbSvCloseExec(db, `INSERT OR REPLACE INTO overall_day_close
        (day, usd, since, pricing_version, held_since, estimated_usd, last_30d_usd)
        VALUES (?, ?, ?, ?, ?, ?, ?)`, day, cur.value(), sinceOut, savedVersion, heldSince,
		dbSvCloseBind(estimate), dbSvCloseBind(rolling))
}

// dbSvCloseBind is a payload or stored value as sqlite3 binds it.
func dbSvCloseBind(v any) any {
	switch x := v.(type) {
	case nil, string, int64, float64, []byte:
		return x
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	}
	ptQFail("db_sv_story_close_bind_type")
	return nil
}

// dbSvCloseEvidence mirrors _overall_evidence(facade, conn, since, now, current, previous):
// the debit and whether a source seen before is gone.
func dbSvCloseEvidence(c *dbCtx, db *sqlDB, since string, now, current float64, previous pyNum) (float64, bool) {
	prior := jsonObj{}
	if rows := dbSvCloseQuery(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", dbSvCloseEvidenceKey); len(rows) > 0 {
		prior = dbSvCloseDecodeHeld(rows[0][0])
	}
	costs := dbSvCloseRecordedCosts(c, db, since, now)
	debit := 0.0
	if dbSvCloseEq(ptQGet(prior, "since", nil), since) {
		costsPrior, has := jsonObjGet(prior, "costs")
		pc, isDict := costsPrior.(jsonObj)
		usdPrior, hasUSD := jsonObjGet(prior, "usd")
		if !has || !isDict || !hasUSD {
			dbSvCloseRaise() // KeyError / AttributeError
		}
		var cur, old []pyNum
		for _, kv := range costs {
			cur = append(cur, dbSvCloseNum(kv.v))
		}
		for _, kv := range pc {
			old = append(old, dbSvCloseNum(kv.v))
		}
		newCosts := pySubN(pySumN(cur...), pySumN(old...))
		scaled := pyMulN(newCosts, pyI(100))
		if scaled.isF && (math.IsNaN(scaled.f) || math.IsInf(scaled.f, 0)) {
			dbSvCloseRaise() // math.ceil of a non-finite float
		}
		limit := pyFl(float64(math.Ceil(pyRoundN(scaled, 6).float())) / 100)
		if !scaled.isF {
			limit = pyDivN(pyI(scaled.i), pyI(100))
		}
		m := pyMinN(pyMinN(limit, pySubN(dbSvCloseNum(usdPrior), pyFl(current))), pySubN(previous, pyFl(current)))
		debit = pyRoundN(pyMaxN(pyFl(0.0), m), 2).float()
	}
	seen := map[string]bool{}
	if v, has := jsonObjGet(prior, "sources"); has {
		list, isList := v.([]any)
		if !isList {
			ptQFail("db_sv_story_close_sources_type")
		}
		for _, e := range list {
			s, isStr := e.(string)
			if !isStr {
				ptQFail("db_sv_story_close_source_type")
			}
			seen[s] = true
		}
	}
	sources := dbSvCloseSources(c, db, since, seen, pyLT(pyFl(current), previous))
	all := map[string]bool{}
	for s := range seen {
		all[s] = true
	}
	for s := range sources {
		all[s] = true
	}
	sorted := make([]string, 0, len(all))
	for s := range all {
		sorted = append(sorted, s)
	}
	sort.Strings(sorted)
	list := make([]any, len(sorted))
	for i, s := range sorted {
		list[i] = s
	}
	snapshot := jsonObj{{"since", since}, {"costs", costs}, {"usd", current}, {"sources", list}}
	if !dbSvCloseEq(snapshot, prior) {
		dbSvCloseExec(db, "INSERT OR REPLACE INTO token_optimizer_meta(key, value) VALUES (?, ?)",
			dbSvCloseEvidenceKey, colTailDumpsCompact(snapshot))
	}
	gone := false
	for s := range seen {
		if !sources[s] {
			gone = true
		}
	}
	return debit, gone
}

// dbSvCloseRecordedCosts mirrors _recorded_costs(facade, conn, since, now).
func dbSvCloseRecordedCosts(c *dbCtx, db *sqlDB, since string, now float64) jsonObj {
	table := colCountedTable(db, "savings_events")
	rows := dbSvCloseQuery(db, `SELECT COALESCE(-SUM(cost_saved_usd), 0)
        FROM `+table+` WHERE event_type = 'autocompact_window_estimated'
        AND timestamp >= ? AND cost_saved_usd < 0`, since)
	compaction := rows[0][0]
	start := dbKeepwarmEpoch(c, since)
	if start == nil {
		dbSvCloseRaise() // now - None: TypeError
	}
	days := max(0, float64(now-*start)) / 86400
	warm := 0.0
	if dbCacheTry(func() { _, _, _, warm = dbSvEstKeepwarmSpend(c, dbCacheLedgerRows(c), days, now) }) {
		dbSvCloseRaise()
	}
	return jsonObj{{"keepwarm", warm}, {"autocompact", compaction}}
}

// dbSvCloseSources mirrors _historical_sources(facade, conn, since, seen, recheck=).
func dbSvCloseSources(c *dbCtx, db *sqlDB, since string, seen map[string]bool, recheck bool) map[string]bool {
	sources := map[string]bool{}
	for _, r := range dbSvCloseQuery(db, `SELECT 'session:' || COALESCE(NULLIF(session_uuid, ''), id), jsonl_path
        FROM session_log WHERE date >= ? AND jsonl_path IS NOT NULL`, since) {
		key, isStr := r[0].(string)
		path, isPath := r[1].(string)
		if !isStr || !isPath {
			ptQFail("db_sv_story_close_session_source_type")
		}
		if sources[key] {
			continue
		}
		if seen[key] && !recheck {
			sources[key] = true
			continue
		}
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			sources[key] = true
		}
	}
	startP := dbKeepwarmEpoch(c, since)
	if startP == nil {
		dbSvCloseRaise()
	}
	start := *startP
	for _, marker := range dbSvEstColdMarkers(c) {
		for _, b := range dbSvEstColdBlocks(marker) {
			fresh := ptQGet(b.o, "fresh_session_id", nil)
			if ptQGet(b.o, "choice", nil) != "fresh" || !ptQTruthy(fresh) || !pyGE(b.toldAt, pyFl(start)) {
				continue
			}
			id, ok := pyStrScalar(fresh)
			told, ok2 := pyStrScalar(ptQGet(b.o, "told_at", nil))
			if !ok || !ok2 {
				ptQFail("db_sv_story_close_cold_source_type")
			}
			sources["cold_guard:"+id+":"+told] = true
		}
	}
	return sources
}

// ---- counted_headline ----------------------------------------------------------------------------

// dbSvCloseHeadline mirrors counted_headline.build(facade) (overall=false) and
// build_overall(facade): a fresh read-only connection; nil is None.
func dbSvCloseHeadline(c *dbCtx, overall bool) any {
	db, ok := sqlConnectRO(c.TrendsDB, 100*time.Millisecond)
	if ok {
		defer db.close()
	}
	var balance jsonObj
	if overall {
		if !ok {
			return nil
		}
		balance = dbSvCloseTotalOverall(db)
		if balance == nil {
			return nil
		}
	} else {
		balance = dbSvCloseTotal(db, ok)
	}
	return dbSvCloseHeadlineOf(c, balance, overall)
}

// dbSvCloseCorrectionOf is counted_closes._correction(date_applied, before, after, reason, day).
// day is the one day corrected; nil when there are several or none, and then the reason
// claims no day ("for this day" is dropped).
func dbSvCloseCorrectionOf(stamp, before, after, reason, day any) any {
	if !dbPricingSQLTruthy(stamp) {
		return nil
	}
	s, isStr := stamp.(string)
	if !isStr {
		ptQFail("db_sv_story_close_stamp_type") // TypeError escapes the reader
	}
	b, okB := ptQNumOf(before)
	a, okA := ptQNumOf(after)
	if !okA || !okB {
		ptQFail("db_sv_story_close_correction_type")
	}
	named := ""
	if d, ok := day.(string); ok {
		if t, err := time.Parse("2006-01-02", d); err == nil {
			named = " for " + t.Format("Jan") + " " + strconv.Itoa(t.Day()) + ", " + strconv.Itoa(t.Year())
		}
	}
	text, _ := reason.(string)
	text = strings.ReplaceAll(text, " for this day", named)
	return jsonObj{{"date", runeHead(s, 10)}, {"delta_usd", pyRoundN(pySubN(a, b), 6).value()}, {"reason", text}}
}

// dbSvCloseCorrections mirrors counted_closes.corrections(conn, today): the
// counted corrections of the last 90 days, newest first; empty on an SQL error.
func dbSvCloseCorrections(db *sqlDB, today string) []any {
	out := []any{}
	rows, err := db.query(`SELECT applied_at, from_usd, to_usd, reason_text, day FROM counted_corrections
            WHERE substr(applied_at, 1, 10) BETWEEN date(?, '-90 days') AND ?
            ORDER BY applied_at DESC, id DESC`, today, today)
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		return out
	}
	for _, r := range rows {
		out = append(out, dbSvCloseCorrectionOf(r[0], r[1], r[2], r[3], r[4]))
	}
	return out
}

// dbSvCloseTotal mirrors counted_closes.total(conn) (ok=false: conn is None).
func dbSvCloseTotal(db *sqlDB, ok bool) jsonObj {
	empty := jsonObj{{"usd", 0.0}, {"tokens", int64(0)}, {"since", nil}, {"held_days", int64(0)}, {"last_correction", nil}}
	if !ok {
		return empty
	}
	rows, err := db.query(`
            WITH totals AS (
                SELECT SUM(usd) AS usd, SUM(tokens) AS tokens, MIN(NULLIF(day, '')) AS since
                FROM counted_day_close
            )
            SELECT usd, tokens, since, (SELECT value FROM token_optimizer_meta WHERE key = ?),
                   applied_at, from_usd, to_usd, reason_text, day
            FROM totals LEFT JOIN (
                SELECT applied_at, from_usd, to_usd, reason_text, day
                FROM counted_corrections ORDER BY applied_at DESC, id DESC LIMIT 1
            ) ON 1 = 1`, dbSvCloseHeldKey)
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		return empty
	}
	r := rows[0]
	held := int64(0)
	if !dbSvCloseCatch(func() { held = int64(len(dbSvCloseDecodeHeld(r[3]))) }) {
		// counted below
	} else if _, isNum := ptQNumOf(r[3]); isNum && dbPricingSQLTruthy(r[3]) {
		ptQFail("db_sv_story_close_held_type") // json.loads(<number>): TypeError escapes total
	}
	var usd any = 0.0
	if dbPricingSQLTruthy(r[0]) {
		n, isNum := ptQNumOf(r[0])
		if !isNum {
			ptQFail("db_sv_story_close_usd_type")
		}
		usd = pyRoundN(n, 6).value()
	}
	var tokens any = int64(0)
	if dbPricingSQLTruthy(r[1]) {
		tokens = r[1]
	}
	return jsonObj{{"usd", usd}, {"tokens", tokens}, {"since", r[2]}, {"held_days", held},
		{"last_correction", dbSvCloseCorrectionOf(r[4], r[5], r[6], r[7], r[8])}}
}

// dbSvCloseCatch runs fn; caught=true when it raised dbSvCloseAbort.
func dbSvCloseCatch(fn func()) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbSvCloseAbort); ok {
				caught = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// dbSvCloseTotalOverall mirrors counted_closes.total_overall(conn): nil is None.
func dbSvCloseTotalOverall(db *sqlDB) jsonObj {
	rows, err := db.query(`
            SELECT usd, since, held_since, estimated_usd, last_30d_usd, applied_at, from_usd, to_usd, reason_text
            FROM (SELECT * FROM overall_day_close ORDER BY day DESC LIMIT 1)
            LEFT JOIN (SELECT applied_at, from_usd, to_usd, reason_text
                       FROM overall_corrections ORDER BY applied_at DESC, id DESC LIMIT 1) ON 1 = 1`)
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		return nil
	}
	if len(rows) == 0 {
		return nil
	}
	r := rows[0]
	held := int64(0)
	if dbPricingSQLTruthy(r[2]) {
		held = 1
	}
	return jsonObj{{"usd", r[0]}, {"tokens", int64(0)}, {"since", r[1]}, {"held_days", held},
		{"last_correction", dbSvCloseCorrectionOf(r[5], r[6], r[7], r[8], nil)},
		{"estimated_usd", r[3]}, {"last_30d_usd", r[4]}}
}

// dbSvCloseHeadlineDate is date.fromisoformat(v) where a raise escapes the headline build
// (both keys would stay unset): a hand-off.
func dbSvCloseHeadlineDate(v any) time.Time {
	var t time.Time
	if dbSvCloseCatch(func() { t = dbSvCloseDate(v) }) {
		ptQFail("db_sv_story_close_headline_date")
	}
	return t
}

// dbSvCloseMoney is counted_headline._money(value).
func dbSvCloseMoney(v any) string {
	var r *big.Rat
	neg := false
	switch x := v.(type) {
	case int64:
		r = new(big.Rat).SetInt64(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			ptQFail("db_sv_story_close_money_non_finite") // Decimal quantize: InvalidOperation
		}
		var ok bool
		r, ok = new(big.Rat).SetString(pyRepr(x))
		if !ok {
			ptQFail("db_sv_story_decimal_repr")
		}
		neg = math.Signbit(x)
	default:
		ptQFail("db_sv_story_close_money_type")
	}
	n := dbSvStoryHalfUp(r)
	s := n.String()
	if n.Sign() == 0 && neg {
		s = "-0" // Decimal keeps the sign of a negative amount rounded to zero
	}
	digits := strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, ch := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	if strings.HasPrefix(s, "-") {
		return "$-" + b.String()
	}
	return "$" + b.String()
}

// dbSvCloseHeadlineOf mirrors counted_headline._headline(balance, url, overall=).
func dbSvCloseHeadlineOf(c *dbCtx, balance jsonObj, overall bool) jsonObj {
	usdV, tokensV, since := dbSvStoryGet(balance, "usd"), dbSvStoryGet(balance, "tokens"), dbSvStoryGet(balance, "since")
	var day *time.Time
	if dbPricingSQLTruthy(since) {
		t := dbSvCloseHeadlineDate(since)
		day = &t
	}
	correction := dbSvStoryGet(balance, "last_correction")
	today, _ := time.Parse("2006-01-02", c.Now().UTC().Format("2006-01-02"))
	if corr, isObj := correction.(jsonObj); isObj && len(corr) > 0 {
		age := dbSvCloseDays(today, dbSvCloseHeadlineDate(dbSvStoryGet(corr, "date")))
		if !(0 <= age && age <= 14) {
			correction = nil
		}
	}
	usd, isNum := ptQNumOf(usdV)
	if !isNum {
		ptQFail("db_sv_story_close_usd_type")
	}
	var display any
	if pyGE(usd, pyI(1)) || overall {
		amount := ""
		if pyLT(pyI(0), usd) && pyLT(usd, pyI(1)) {
			amount = "under $1"
		} else {
			amount = dbSvCloseMoney(usd.value())
		}
		shortSince, longSince := "install", "install"
		if day != nil {
			if day.Year() < 1000 {
				ptQFail("db_sv_story_close_short_year")
			}
			if !overall {
				shortSince = day.Format("Jan 2006")
			}
			longSince = day.Format("Jan") + " " + strconv.Itoa(day.Day()) + ", " + strconv.Itoa(day.Year())
		}
		verb := "counted"
		if overall {
			verb = "saved"
		}
		display = jsonObj{{"kind", "since"}, {"short", "Saved " + amount + " since " + shortSince},
			{"long", amount + " " + verb + " since " + longSince}, {"url", dbSvStoryDashboardURL}}
	} else {
		tokens, isInt := tokensV.(int64)
		if !isInt {
			ptQFail("db_sv_story_close_tokens_type")
		}
		if d := dbSvStoryHeadlineDisplay(0, tokens, dbSvStoryDashboardURL); d != nil {
			display = d
		}
	}
	if d, isObj := display.(jsonObj); isObj && correction != nil {
		corr := correction.(jsonObj)
		delta, isNum := ptQNumOf(dbSvStoryGet(corr, "delta_usd"))
		if !isNum {
			ptQFail("db_sv_story_close_delta_type")
		}
		sign := "+"
		if pyLT(delta, pyI(0)) {
			sign = "-"
		}
		reason, isStr := dbSvStoryGet(corr, "reason").(string)
		if !isStr {
			ptQFail("db_sv_story_close_reason_type")
		}
		short, _ := dbSvStoryGet(d, "short").(string)
		long, _ := dbSvStoryGet(d, "long").(string)
		d = jsonObjSet(d, "short", short+" (corrected "+sign+dbSvCloseMoney(pyAbsN(delta).value())+")")
		d = jsonObjSet(d, "long", long+". "+reason)
		display = d
	}
	held := dbSvStoryGet(balance, "held_days").(int64)
	return jsonObj{{"schema", int64(1)}, {"usd", usdV}, {"tokens", tokensV}, {"since", since},
		{"rechecking", held > 0}, {"held_days", held}, {"last_correction", correction}, {"display", display}}
}
