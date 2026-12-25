//go:build windows

package analytics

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
//	                                                                      DbSvCloseHeadline
//	cold_guard.on_savings_refresh (the since_install half)                dbSvCloseBuild
//	savings._counted_rollup_rows (for_close=True)                         dbSvCloseDayAmount
//
// Order. The closes read the cold-guard markers, the pre-refresh action_savings and
// since_install; cold_guard's refresh comes after them and rewrites the markers. The
// savings-estimators unit runs that refresh (DbSvEstColdRefresh) when it is built, so this
// unit is named to be built before it, reads the 30-day payload through the entry points
// (DbSvEstMerged / DbSvRouteMerged, never their units' Results) and runs the refresh itself
// once the closes are written. If the refresh already ran, the unit hands off.
//
// Writes, as Python does: counted_day_close, counted_corrections, overall_day_close,
// overall_corrections and the token_optimizer_meta keys counted_held_since and
// overall_close_evidence, in one transaction on a read-write connection (timeout 0.25 s);
// any exception inside rolls the transaction back (refresh's `except Exception`). The two
// hooks after cold_guard (keepwarm_auto, next_actions) write files outside the data model:
// dbGapRfWriters (db_gap_refresh_*_windows.go).
//
// Hand-offs (pyx.Fail) beyond odd value types: keep-warm ledger rows while the since-install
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.Register(dbcore.Unit{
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

	// dbSvCloseNetTag ends the pricing_version of an overall balance that is net of the
	// plugin's own notes. A balance stored without it is not shown: the next refresh
	// restates it once.
	dbSvCloseNetTag   = "/net"
	dbSvCloseRestated = "The total now subtracts what Token Optimizer's own notes cost and leaves out " +
		"two estimates that proved no saving."
)

// dbSvCloseIsNet reports whether a stored overall balance already has the notes taken off.
func dbSvCloseIsNet(version any) bool {
	s, _ := version.(string)
	return strings.HasSuffix(s, dbSvCloseNetTag)
}

func dbSvCloseBuild(c *dbcore.Ctx) (out pyx.Dict, err error) {
	defer dbcore.Guard(dbcore.DbSvStoryGuard)
	if _, done := c.MemoStore["db_sv_est.cold_refresh"]; done {
		pyx.Fail("db_sv_story_cold_resolved_first") // the markers the closes read are gone
	}
	s, err := dbSvClosePreSummary(c)
	if err != nil {
		return nil, err
	}
	since := DbSvStorySinceInstall(c, false)
	period, _ := pyx.DictGet(s, "counted_period")
	action := DbSvStoryAction(s, period)

	// counted_closes.on_savings_refresh
	sinceObj, _ := since.(pyx.Dict)
	allIn := dbSvStoryOrDictSafe(DbSvStoryGet(sinceObj, "all_in"))
	var windowUSD any // counted_closes: only a 30-day summary closes the window figure
	if c.SavingsDays() == 30 {
		windowUSD = DbSvStoryPeriodUSD(s, action)
	}
	DbSvCloseRefresh(c, sinceObj, DbSvStoryGet(allIn, "estimated_usd"), windowUSD)
	counted := DbSvCloseHeadline(c, false)
	overall := DbSvCloseHeadline(c, true)

	// cold_guard.on_savings_refresh
	pre, _ := pyx.DictGet(DbSvEstMerged(c, c.SavingsDays(), ""), "cold_guard_estimated")
	post := DbSvEstColdRefresh(c)
	if !dbSvCloseEq(pre, post) && since != nil {
		since = DbSvStorySinceInstall(c, true)
	}

	// keepwarm_auto.on_savings_refresh, next_actions.on_savings_refresh: they read none of the
	// keys the two refreshes above change, so the pre-refresh payload is their summary.
	dbGapRfWriters(c, s)
	sinceFinal, _ := since.(pyx.Dict)
	note := dbSvRouteSinceInstallNote(AvDictOr(pyx.DictGetOr(s, "model_routing", nil)), c.SavingsDays(), sinceFinal)
	return pyx.Dict{
		{K: "savings.since_install", V: since},
		{K: "savings.routing_window_note", V: note},
		{K: "savings.counted_headline", V: counted},
		{K: "savings.overall_headline", V: overall},
	}, nil
}

// dbSvStoryOrDictSafe is `v or {}` for a value this unit built itself.
func dbSvStoryOrDictSafe(v any) pyx.Dict {
	d, _ := v.(pyx.Dict)
	return d
}

// dbSvClosePreSummary is the 30-day savings payload as it stands when on_savings_refresh
// runs (cold_guard_estimated still the merged view's), in Python's key order.
func dbSvClosePreSummary(c *dbcore.Ctx) (pyx.Dict, error) {
	parts := map[string]any{}
	for _, dep := range []string{"savings-core", "savings-structural", "savings-counted", "savings-effect"} {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(pyx.Dict)
		for _, kv := range o {
			parts[kv.K] = kv.V
		}
	}
	for _, kv := range DbSvEstMerged(c, c.SavingsDays(), "") {
		parts["savings."+kv.K] = kv.V
	}
	for _, kv := range DbSvRouteMerged(c, c.SavingsDays(), "") {
		parts["savings."+kv.K] = kv.V
	}
	var s pyx.Dict
	for _, k := range dbcore.SavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			s = append(s, pyx.DictItem{K: k, V: v})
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
			na, aNum := pyx.NumOf(a)
			nb, bNum := pyx.NumOf(b)
			if aNum || bNum {
				if !aNum || !bNum {
					return false
				}
				switch {
				case !na.IsF && !nb.IsF:
					return na.I == nb.I
				case !na.IsF:
					return quality.ColCtdIntEqFloat(na.I, nb.F)
				case !nb.IsF:
					return quality.ColCtdIntEqFloat(nb.I, na.F)
				}
				return na.F == nb.F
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
	case pyx.Dict:
		y, ok := b.(pyx.Dict)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			w, has := pyx.DictGet(y, kv.K)
			if !has || !dbSvCloseEq(kv.V, w) {
				return false
			}
		}
		return true
	}
	pyx.Fail("db_sv_story_close_eq_type")
	return false
}

// dbSvCloseNum is a stored number Python compares and subtracts (TypeError otherwise).
func dbSvCloseNum(v any) pyx.Num {
	if _, isBlob := v.([]byte); isBlob {
		dbSvCloseRaise()
	}
	n, ok := pyx.NumOf(v)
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
		if pyx.PtQASCII(s) {
			return "", false
		}
	}
	if !pyx.PtQASCII(s) || strings.ContainsAny(s, "Ww") {
		pyx.Fail("db_sv_story_close_iso_date")
	}
	if len(s) == 8 && strings.Trim(s, "0123456789") == "" {
		pyx.Fail("db_sv_story_close_iso_date")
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
func dbSvCloseDays(a, b time.Time) int64 { return DbSvRouteDaysBetween(b, a) }

// dbSvCloseExec is conn.execute for a statement on the refresh connection.
func dbSvCloseExec(db *platform.SQLDB, sql string, args ...any) {
	if _, err := db.Exec(sql, args...); err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		dbSvCloseRaise()
	}
}

func dbSvCloseQuery(db *platform.SQLDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
	if err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		dbSvCloseRaise()
	}
	return rows
}

// dbSvCloseDecodeHeld is _decode_held(value): json.loads(value or "{}"), a dict.
func dbSvCloseDecodeHeld(v any) pyx.Dict {
	text := "{}"
	switch x := v.(type) {
	case nil:
	case string:
		if x != "" {
			text = x
		}
	case []byte:
		if len(x) > 0 {
			pyx.Fail("db_sv_story_close_meta_bytes") // json.loads decodes bytes
		}
	default:
		if dbcore.PricingSQLTruthy(x) {
			dbSvCloseRaise() // json.loads(<number>): TypeError
		}
	}
	held, err := pyx.Loads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_sv_story_close_meta_json")
	}
	d, isDict := held.(pyx.Dict)
	if err != nil || !isDict {
		dbSvCloseRaise() // ValueError
	}
	return d
}

// ---- counted_closes.refresh --------------------------------------------------------------------

// DbSvCloseRefresh mirrors counted_closes.on_savings_refresh's refresh call (the headlines
// are read afterwards): since is the since_install dict (nil for None), estimate and window
// the two monthly figures.
func DbSvCloseRefresh(c *dbcore.Ctx, since pyx.Dict, estimate, window any) {
	if _, err := os.Stat(c.TrendsDB); err != nil {
		return // not TRENDS_DB.exists()
	}
	db, err := platform.SQLConnect(c.TrendsDB, 250*time.Millisecond, false)
	if err != nil {
		return // sqlite3.Error
	}
	defer db.Close()
	nowUS := c.Now().UnixMicro()
	committed := false
	defer func() {
		if !committed {
			_ = db.Rollback()
		}
	}()
	// except (sqlite3.Error, ValueError, ...): rolled back, the closes wait for the next refresh
	_, _ = platform.CatchWhere(func() {
		if err := db.Begin("BEGIN"); err != nil {
			dbSvCloseRaise()
		}
		version := ledger.ColCtdPricingVersion
		pending, missing := dbSvCloseCounted(c, db, nowUS, version)
		if since != nil {
			dbSvCloseOverall(c, db, since, estimate, window, nowUS, version, pending, missing)
		}
		if err := db.Commit(); err != nil {
			dbSvCloseRaise()
		}
		committed = true
	}, func(p any) bool {
		switch p.(type) {
		case dbSvCloseAbort, dbcore.ColCtdAbort, dbcore.SvStoryExc, store.ColDBError:
			return true
		}
		return false
	})
}

// dbSvCloseRemovalDay mirrors counted_closes._removal_day(row).
func dbSvCloseRemovalDay(row ledger.ColCtdRow) string {
	head := ""
	switch x := row["event_ts"].(type) {
	case nil:
	case string:
		head = pyx.RuneHead(x, 10)
	default:
		if dbcore.PricingSQLTruthy(x) {
			pyx.Fail("db_sv_story_close_event_ts_type") // str() of a number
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
		pyx.Fail("db_sv_story_close_event_month_type")
	}
	if d, ok := dbSvCloseISODate(month + "-01"); ok {
		return d
	}
	return ""
}

// dbSvCloseDayAmount is _counted_rollup_rows(rows, conn, memo, for_close=True): the
// unrounded total_usd and removed + reread tokens of one day's rows.
func dbSvCloseDayAmount(c *dbcore.Ctx, db *platform.SQLDB, rows []ledger.ColCtdRow, memo dbCountedMixMemo) (float64, int64) {
	oneshot, reread := 0.0, 0.0
	var removed, rereadTokens int64
	for _, row := range rows {
		tokens, rereads := dbcore.PricingPyInt(row["tokens"]), dbcore.PricingPyInt(row["reread_tokens"])
		dbCountedAdd(&removed, tokens)
		dbCountedAdd(&rereadTokens, rereads)
		detail := ledger.ColCtdRowDetail(row)
		if _, current := dbCountedCurrent(detail); current {
			oneshot += dbCountedFloatOr0(row["oneshot_usd"])
			reread += dbCountedFloatOr0(row["reread_usd"])
			dbCountedFloatOr0(ledger.ColCtdGet(detail, "oneshot_class_premium_usd"))
			dbcore.PricingPyInt(ledger.ColCtdGet(detail, "reread_miss_turns"))
			dbCountedFloatOr0(ledger.ColCtdGet(detail, "reread_miss_premium_usd"))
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
			dbcore.PricingPyInt(row["turns_counted"])
		}
	}
	return float64(oneshot + reread), pyx.AddN(pyx.I(removed), pyx.I(rereadTokens)).I
}

// dbSvCloseDecrease mirrors _decrease(previous, current, old_version, version, pending,
// held_since, today, recount): the hold date ("" = None) and the correction (nil = None).
func dbSvCloseDecrease(previous, current pyx.Num, oldVersion any, version string, pending bool,
	heldSince any, today time.Time, recount string) (any, []string) {
	if pyx.GE(current, pyx.SubN(previous, pyx.Fl(0.005))) {
		return nil, nil
	}
	if !dbSvCloseEq(oldVersion, version) && !pending {
		return nil, []string{"repricing", "Prices were updated (version " + dbSvCloseStr(oldVersion) +
			" to " + dbSvCloseStr(version) + "). Earlier days were re-priced."}
	}
	first := heldSince
	if !dbcore.PricingSQLTruthy(heldSince) {
		first = DbSvRouteISO(today)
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
		return strings.TrimSuffix(x, dbSvCloseNetTag)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyx.FloatStr(x)
	}
	pyx.Fail("db_sv_story_close_version_type")
	return ""
}

func dbSvCloseCorrection(db *platform.SQLDB, tier, day, stamp string, before, after any, reason []string) {
	dbSvCloseExec(db, "INSERT INTO "+tier+`_corrections
        (day, applied_at, from_usd, to_usd, reason_code, reason_text)
        VALUES (?, ?, ?, ?, ?, ?)`, day, stamp, before, after, reason[0], reason[1])
}

// dbSvCloseCounted mirrors _refresh_counted(facade, conn, today, stamp, version): pending and
// the stored days whose source rows are gone.
func dbSvCloseCounted(c *dbcore.Ctx, db *platform.SQLDB, nowUS int64, version string) (bool, []string) {
	today, _ := time.Parse("2006-01-02", ledger.ColCtdISO(nowUS)[:10])
	stamp := dbCountedISOUTC(nowUS)
	sel := dbCountedSelectedRows(db)
	pending := false
	for _, row := range sel.rows {
		if dbcore.PricingSQLTruthy(row["session_uuid"]) && dbCountedAwaitsRescore(row) {
			pending = true
		}
	}
	// _per_day
	groups := map[string][]ledger.ColCtdRow{}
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
			pyx.Fail("db_sv_story_close_day_type")
		}
		stored[day] = closed{r[1], r[2], r[3]}
	}
	held := pyx.Dict{}
	if row := dbSvCloseQuery(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", dbSvCloseHeldKey); len(row) > 0 {
		held = dbSvCloseDecodeHeld(row[0][0])
	}
	for _, kv := range held {
		if _, isStr := kv.V.(string); !isStr {
			pyx.Fail("db_sv_story_close_held_value") // compared and dumped below
		}
	}
	priorHeld := dbcore.Copy(held).(pyx.Dict)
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
				pyx.DictGetOr(held, day, nil), today, dbSvCloseRecount)
			if first != nil {
				held = quality.JsonObjSet(held, day, first)
			} else {
				held = dbSvCloseDel(held, day)
			}
			if correction != nil {
				dbSvCloseCorrection(db, "counted", day, stamp, previous.Value(), cur.Value(), correction)
			} else if pyx.LE(cur, previous) {
				if dbSvCloseEq(cur.Value(), previous.Value()) {
					pt := dbSvCloseNum(st.tokens)
					if pyx.GT(pt, dbSvCloseNum(tokens)) {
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
		} else if pyx.LT(dbSvCloseNum(current), pyx.I(0)) {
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
			dbSvCloseHeldKey, pyx.Dumps(held, true, true))
	}
	return pending, missing
}

// dbSvCloseDel is d.pop(key, None) on an ordered dict.
func dbSvCloseDel(d pyx.Dict, key string) pyx.Dict {
	for i := range d {
		if d[i].K == key {
			out := append(pyx.Dict{}, d[:i]...)
			return append(out, d[i+1:]...)
		}
	}
	return d
}

// dbSvCloseOverall mirrors _refresh_overall(facade, conn, since_install, monthly, now,
// version, pending, missing). The balance can be negative. While the cost of the plugin's
// own notes could not be read nothing is closed: the ratchet would keep the gross figure.
func dbSvCloseOverall(c *dbcore.Ctx, db *platform.SQLDB, since pyx.Dict, estimate, rolling any, nowUS int64,
	version string, pending bool, missing []string) {
	version += dbSvCloseNetTag
	allIn := dbSvStoryOrDictSafe(DbSvStoryGet(since, "all_in"))
	if DbSvStoryGet(allIn, "own_notes_usd") == nil {
		return
	}
	total := DbSvStoryGet(allIn, "total_usd")
	installDate := DbSvStoryGet(since, "install_date")
	if total == nil || !pyx.PtQTruthy(installDate) {
		return
	}
	current, isFloat := total.(float64)
	sinceDay, isStr := installDate.(string)
	if !isFloat || !isStr {
		pyx.Fail("db_sv_story_close_since_types")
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
	today, _ := time.Parse("2006-01-02", ledger.ColCtdISO(nowUS)[:10])
	stamp := dbCountedISOUTC(nowUS)
	var day any = DbSvRouteISO(today)
	var heldSince any
	routingPending := pyx.PtQTruthy(DbSvStoryGet(allIn, "routing_pending"))
	pending = pending || pyx.PtQTruthy(DbSvStoryGet(allIn, "remeasuring")) || routingPending
	restate := prior != nil && !dbSvCloseIsNet(prior[3])
	if restate && routingPending {
		return // routing is missing from the total: restating now would drop it
	}
	var savedVersion any = version
	cur := pyx.Fl(current)
	prevEvidence := cur
	if prior != nil {
		prevEvidence = dbSvCloseNum(prior[1])
	}
	debit, missingSources := dbSvCloseEvidence(c, db, sinceDay, float64(nowUS)/1e6, current, prevEvidence,
		DbSvStoryGet(allIn, "own_notes_usd"))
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
		if debit != 0 && !restate {
			after := pyx.RoundN(pyx.SubN(previous, pyx.Fl(debit)), 2)
			dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.Value(), after.Value(),
				[]string{"net_debit", "New recorded costs reduced since-install savings."})
			previous = after
		}
		anyMissing := false
		for _, m := range missing {
			if m >= sinceStr {
				anyMissing = true
			}
		}
		switch {
		case restate:
			if pyx.LT(cur, pyx.SubN(previous, pyx.Fl(0.005))) {
				dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.Value(), cur.Value(),
					[]string{"net_of_notes", dbSvCloseRestated})
			}
		case !routingPending && pyx.LT(cur, pyx.I(0)) && pyx.LT(cur, pyx.SubN(previous, pyx.Fl(0.005))):
			dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.Value(), cur.Value(),
				[]string{"net_debit", "Recorded costs exceeded since-install savings."})
		case missingSources || anyMissing:
			cur = pyx.MaxN(previous, cur)
			savedVersion = oldVersion
		default:
			var correction []string
			heldSince, correction = dbSvCloseDecrease(previous, cur, oldVersion, version, pending, first, today,
				"A recount could not reproduce the earlier since-install savings total.")
			if correction != nil {
				dbSvCloseCorrection(db, "overall", dayStr, stamp, previous.Value(), cur.Value(), correction)
			} else {
				cur = pyx.MaxN(previous, cur)
				if pending {
					savedVersion = oldVersion
				}
			}
		}
	}
	dbSvCloseExec(db, `INSERT OR REPLACE INTO overall_day_close
        (day, usd, since, pricing_version, held_since, estimated_usd, last_30d_usd)
        VALUES (?, ?, ?, ?, ?, ?, ?)`, day, cur.Value(), sinceOut, savedVersion, heldSince,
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
	pyx.Fail("db_sv_story_close_bind_type")
	return nil
}

// dbSvCloseEvidence mirrors _overall_evidence(facade, conn, since, now, current, previous):
// the debit and whether a source seen before is gone. notes is what the plugin's own notes
// cost since install.
func dbSvCloseEvidence(c *dbcore.Ctx, db *platform.SQLDB, since string, now, current float64, previous pyx.Num, notes any) (float64, bool) {
	prior := pyx.Dict{}
	if rows := dbSvCloseQuery(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", dbSvCloseEvidenceKey); len(rows) > 0 {
		prior = dbSvCloseDecodeHeld(rows[0][0])
	}
	costs := append(dbSvCloseRecordedCosts(c, db, since, now), pyx.DictItem{K: "notes", V: notes})
	debit := 0.0
	if dbSvCloseEq(pyx.DictGetOr(prior, "since", nil), since) {
		costsPrior, has := pyx.DictGet(prior, "costs")
		pc, isDict := costsPrior.(pyx.Dict)
		usdPrior, hasUSD := pyx.DictGet(prior, "usd")
		if !has || !isDict || !hasUSD {
			dbSvCloseRaise() // KeyError / AttributeError
		}
		var cur, old []pyx.Num
		for _, kv := range costs {
			cur = append(cur, dbSvCloseNum(kv.V))
		}
		for _, kv := range pc {
			old = append(old, dbSvCloseNum(kv.V))
		}
		newCosts := pyx.SubN(pyx.SumN(cur...), pyx.SumN(old...))
		scaled := pyx.MulN(newCosts, pyx.I(100))
		if scaled.IsF && (math.IsNaN(scaled.F) || math.IsInf(scaled.F, 0)) {
			dbSvCloseRaise() // math.ceil of a non-finite float
		}
		limit := pyx.Fl(float64(math.Ceil(pyx.RoundN(scaled, 6).Float())) / 100)
		if !scaled.IsF {
			limit = pyx.DivN(pyx.I(scaled.I), pyx.I(100))
		}
		m := pyx.MinN(pyx.MinN(limit, pyx.SubN(dbSvCloseNum(usdPrior), pyx.Fl(current))), pyx.SubN(previous, pyx.Fl(current)))
		debit = pyx.RoundN(pyx.MaxN(pyx.Fl(0.0), m), 2).Float()
	}
	seen := map[string]bool{}
	if v, has := pyx.DictGet(prior, "sources"); has {
		list, isList := v.([]any)
		if !isList {
			pyx.Fail("db_sv_story_close_sources_type")
		}
		for _, e := range list {
			s, isStr := e.(string)
			if !isStr {
				pyx.Fail("db_sv_story_close_source_type")
			}
			seen[s] = true
		}
	}
	sources := dbSvCloseSources(c, db, since, seen, pyx.LT(pyx.Fl(current), previous))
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
	snapshot := pyx.Dict{{K: "since", V: since}, {K: "costs", V: costs}, {K: "usd", V: current}, {K: "sources", V: list}}
	if !dbSvCloseEq(snapshot, prior) {
		dbSvCloseExec(db, "INSERT OR REPLACE INTO token_optimizer_meta(key, value) VALUES (?, ?)",
			dbSvCloseEvidenceKey, collect.TailDumpsCompact(snapshot))
	}
	gone := false
	for s := range seen {
		if !sources[s] {
			gone = true
		}
	}
	return debit, gone
}

// dbSvCloseRecordedCosts mirrors _recorded_costs(facade, conn, since, now). One session's
// auto-compact rows can be above and below zero: only a loss of the whole line is a cost.
func dbSvCloseRecordedCosts(c *dbcore.Ctx, db *platform.SQLDB, since string, now float64) pyx.Dict {
	table := store.ColCountedTable(db, "savings_events")
	rows := dbSvCloseQuery(db, `SELECT MAX(0, COALESCE(-SUM(cost_saved_usd), 0))
        FROM `+table+` WHERE event_type = 'autocompact_window_estimated'
        AND timestamp >= ?`, since)
	compaction := rows[0][0]
	start := dbcore.KeepwarmEpoch(c, since)
	if start == nil {
		dbSvCloseRaise() // now - None: TypeError
	}
	days := max(0, float64(now-*start)) / 86400
	warm := 0.0
	if keepwarm.DbCacheTry(func() { _, _, _, warm = dbSvEstKeepwarmSpend(c, keepwarm.DbCacheLedgerRows(c), days, now) }) {
		dbSvCloseRaise()
	}
	return pyx.Dict{{K: "keepwarm", V: warm}, {K: "autocompact", V: compaction}}
}

// dbSvCloseSources mirrors _historical_sources(facade, conn, since, seen, recheck=).
func dbSvCloseSources(c *dbcore.Ctx, db *platform.SQLDB, since string, seen map[string]bool, recheck bool) map[string]bool {
	sources := map[string]bool{}
	for _, r := range dbSvCloseQuery(db, `SELECT 'session:' || COALESCE(NULLIF(session_uuid, ''), id), jsonl_path
        FROM session_log WHERE date >= ? AND jsonl_path IS NOT NULL`, since) {
		key, isStr := r[0].(string)
		path, isPath := r[1].(string)
		if !isStr || !isPath {
			pyx.Fail("db_sv_story_close_session_source_type")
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
	startP := dbcore.KeepwarmEpoch(c, since)
	if startP == nil {
		dbSvCloseRaise()
	}
	start := *startP
	for _, marker := range DbSvEstColdMarkers(c) {
		for _, b := range DbSvEstColdBlocks(marker) {
			fresh := pyx.DictGetOr(b.O, "fresh_session_id", nil)
			if pyx.DictGetOr(b.O, "choice", nil) != "fresh" || !pyx.PtQTruthy(fresh) || !pyx.GE(b.toldAt, pyx.Fl(start)) {
				continue
			}
			id, ok := pyx.StrScalar(fresh)
			told, ok2 := pyx.StrScalar(pyx.DictGetOr(b.O, "told_at", nil))
			if !ok || !ok2 {
				pyx.Fail("db_sv_story_close_cold_source_type")
			}
			sources["cold_guard:"+id+":"+told] = true
		}
	}
	return sources
}

// ---- counted_headline ----------------------------------------------------------------------------

// DbSvCloseHeadline mirrors counted_headline.build(facade) (overall=false) and
// build_overall(facade): a fresh read-only connection; nil is None.
func DbSvCloseHeadline(c *dbcore.Ctx, overall bool) any {
	db, ok := platform.SQLConnectRO(c.TrendsDB, 100*time.Millisecond)
	if ok {
		defer db.Close()
	}
	var balance pyx.Dict
	if overall {
		if !ok {
			return nil
		}
		balance = DbSvCloseTotalOverall(db)
		if balance == nil {
			return nil
		}
	} else {
		balance = DbSvCloseTotal(db, ok)
	}
	return DbSvCloseHeadlineOf(c, balance, overall)
}

// dbSvCloseCorrectionOf is counted_closes._correction(date_applied, before, after, reason, day).
// day is the one day corrected; nil when there are several or none, and then the reason
// claims no day ("for this day" is dropped).
func dbSvCloseCorrectionOf(stamp, before, after, reason, day any) any {
	if !dbcore.PricingSQLTruthy(stamp) {
		return nil
	}
	s, isStr := stamp.(string)
	if !isStr {
		pyx.Fail("db_sv_story_close_stamp_type") // TypeError escapes the reader
	}
	b, okB := pyx.NumOf(before)
	a, okA := pyx.NumOf(after)
	if !okA || !okB {
		pyx.Fail("db_sv_story_close_correction_type")
	}
	named := ""
	if d, ok := day.(string); ok {
		if t, err := time.Parse("2006-01-02", d); err == nil {
			named = " for " + t.Format("Jan") + " " + strconv.Itoa(t.Day()) + ", " + strconv.Itoa(t.Year())
		}
	}
	text, _ := reason.(string)
	text = strings.ReplaceAll(text, " for this day", named)
	return pyx.Dict{{K: "date", V: pyx.RuneHead(s, 10)}, {K: "delta_usd", V: pyx.RoundN(pyx.SubN(a, b), 6).Value()}, {K: "reason", V: text}}
}

// DbSvCloseCorrections mirrors counted_closes.corrections(conn, today): the
// counted corrections of the last 90 days, newest first; empty on an SQL error.
func DbSvCloseCorrections(db *platform.SQLDB, today string) []any {
	out := []any{}
	rows, err := db.Query(`SELECT applied_at, from_usd, to_usd, reason_text, day FROM counted_corrections
            WHERE substr(applied_at, 1, 10) BETWEEN date(?, '-90 days') AND ?
            ORDER BY applied_at DESC, id DESC`, today, today)
	if err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		return out
	}
	for _, r := range rows {
		out = append(out, dbSvCloseCorrectionOf(r[0], r[1], r[2], r[3], r[4]))
	}
	return out
}

// DbSvCloseTotal mirrors counted_closes.total(conn) (ok=false: conn is None).
func DbSvCloseTotal(db *platform.SQLDB, ok bool) pyx.Dict {
	empty := pyx.Dict{{K: "usd", V: 0.0}, {K: "tokens", V: int64(0)}, {K: "since", V: nil}, {K: "held_days", V: int64(0)}, {K: "last_correction", V: nil}}
	if !ok {
		return empty
	}
	rows, err := db.Query(`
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
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		return empty
	}
	r := rows[0]
	held := int64(0)
	if !dbSvCloseCatch(func() { held = int64(len(dbSvCloseDecodeHeld(r[3]))) }) {
		// counted below
	} else if _, isNum := pyx.NumOf(r[3]); isNum && dbcore.PricingSQLTruthy(r[3]) {
		pyx.Fail("db_sv_story_close_held_type") // json.loads(<number>): TypeError escapes total
	}
	var usd any = 0.0
	if dbcore.PricingSQLTruthy(r[0]) {
		n, isNum := pyx.NumOf(r[0])
		if !isNum {
			pyx.Fail("db_sv_story_close_usd_type")
		}
		usd = pyx.RoundN(n, 6).Value()
	}
	var tokens any = int64(0)
	if dbcore.PricingSQLTruthy(r[1]) {
		tokens = r[1]
	}
	return pyx.Dict{{K: "usd", V: usd}, {K: "tokens", V: tokens}, {K: "since", V: r[2]}, {K: "held_days", V: held},
		{K: "last_correction", V: dbSvCloseCorrectionOf(r[4], r[5], r[6], r[7], r[8])}}
}

// dbSvCloseCatch runs fn; caught=true when it raised dbSvCloseAbort.
func dbSvCloseCatch(fn func()) (caught bool) {
	_, caught = platform.CatchAs[dbSvCloseAbort](fn)
	return caught
}

// DbSvCloseTotalOverall mirrors counted_closes.total_overall(conn): nil is None, also for a
// balance the plugin's own notes were not taken off yet.
func DbSvCloseTotalOverall(db *platform.SQLDB) pyx.Dict {
	rows, err := db.Query(`
            SELECT usd, since, held_since, estimated_usd, last_30d_usd, applied_at, from_usd, to_usd, reason_text,
                   pricing_version
            FROM (SELECT * FROM overall_day_close ORDER BY day DESC LIMIT 1)
            LEFT JOIN (SELECT applied_at, from_usd, to_usd, reason_text
                       FROM overall_corrections ORDER BY applied_at DESC, id DESC LIMIT 1) ON 1 = 1`)
	if err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
		return nil
	}
	if len(rows) == 0 || !dbSvCloseIsNet(rows[0][9]) {
		return nil
	}
	r := rows[0]
	held := int64(0)
	if dbcore.PricingSQLTruthy(r[2]) {
		held = 1
	}
	return pyx.Dict{{K: "usd", V: r[0]}, {K: "tokens", V: int64(0)}, {K: "since", V: r[1]}, {K: "held_days", V: held},
		{K: "last_correction", V: dbSvCloseCorrectionOf(r[5], r[6], r[7], r[8], nil)},
		{K: "estimated_usd", V: r[3]}, {K: "last_30d_usd", V: r[4]}}
}

// dbSvCloseHeadlineDate is date.fromisoformat(v) where a raise escapes the headline build
// (both keys would stay unset): a hand-off.
func dbSvCloseHeadlineDate(v any) time.Time {
	var t time.Time
	if dbSvCloseCatch(func() { t = dbSvCloseDate(v) }) {
		pyx.Fail("db_sv_story_close_headline_date")
	}
	return t
}

// dbSvCloseMoney is counted_headline._money(value): whole dollars, a negative amount as "-$3".
func dbSvCloseMoney(v any) string {
	var r *big.Rat
	switch x := v.(type) {
	case int64:
		r = new(big.Rat).SetInt64(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			pyx.Fail("db_sv_story_close_money_non_finite") // Decimal quantize: InvalidOperation
		}
		var ok bool
		r, ok = new(big.Rat).SetString(pyx.Repr(x))
		if !ok {
			pyx.Fail("db_sv_story_decimal_repr")
		}
	default:
		pyx.Fail("db_sv_story_close_money_type")
	}
	s := DbSvStoryHalfUp(r).String()
	digits := strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, ch := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	if strings.HasPrefix(s, "-") {
		return "-$" + b.String()
	}
	return "$" + b.String()
}

// DbSvCloseHeadlineOf mirrors counted_headline._headline(balance, url, overall=). A net loss
// reads as a cost.
func DbSvCloseHeadlineOf(c *dbcore.Ctx, balance pyx.Dict, overall bool) pyx.Dict {
	usdV, tokensV, since := DbSvStoryGet(balance, "usd"), DbSvStoryGet(balance, "tokens"), DbSvStoryGet(balance, "since")
	var day *time.Time
	if dbcore.PricingSQLTruthy(since) {
		t := dbSvCloseHeadlineDate(since)
		day = &t
	}
	correction := DbSvStoryGet(balance, "last_correction")
	today, _ := time.Parse("2006-01-02", c.Now().UTC().Format("2006-01-02"))
	if corr, isObj := correction.(pyx.Dict); isObj && len(corr) > 0 {
		age := dbSvCloseDays(today, dbSvCloseHeadlineDate(DbSvStoryGet(corr, "date")))
		if !(0 <= age && age <= 14) {
			correction = nil
		}
	}
	usd, isNum := pyx.NumOf(usdV)
	if !isNum {
		pyx.Fail("db_sv_story_close_usd_type")
	}
	var display any
	if pyx.GE(pyx.AbsN(usd), pyx.I(1)) || overall {
		amount, loss := "", pyx.LE(usd, pyx.Fl(-0.5))
		if pyx.LT(pyx.I(0), usd) && pyx.LT(usd, pyx.I(1)) {
			amount = "under $1"
		} else {
			amount = dbSvCloseMoney(pyx.AbsN(usd).Value())
		}
		shortSince, longSince := "install", "install"
		if day != nil {
			if day.Year() < 1000 {
				pyx.Fail("db_sv_story_close_short_year")
			}
			if !overall {
				shortSince = day.Format("Jan 2006")
			}
			longSince = day.Format("Jan") + " " + strconv.Itoa(day.Day()) + ", " + strconv.Itoa(day.Year())
		}
		lead, verb := "Saved ", "counted"
		switch {
		case loss && overall:
			lead, verb = "Net cost ", "net cost"
		case loss:
			lead, verb = "Net cost ", "net cost counted"
		case overall:
			verb = "saved"
		}
		display = pyx.Dict{{K: "kind", V: "since"}, {K: "short", V: lead + amount + " since " + shortSince},
			{K: "long", V: amount + " " + verb + " since " + longSince}, {K: "url", V: dbSvStoryDashboardURL}}
	} else {
		tokens, isInt := tokensV.(int64)
		if !isInt {
			pyx.Fail("db_sv_story_close_tokens_type")
		}
		if d := dbSvStoryHeadlineDisplay(0, tokens, dbSvStoryDashboardURL); d != nil {
			display = d
		}
	}
	if d, isObj := display.(pyx.Dict); isObj && correction != nil {
		corr := correction.(pyx.Dict)
		delta, isNum := pyx.NumOf(DbSvStoryGet(corr, "delta_usd"))
		if !isNum {
			pyx.Fail("db_sv_story_close_delta_type")
		}
		sign := "+"
		if pyx.LT(delta, pyx.I(0)) {
			sign = "-"
		}
		reason, isStr := DbSvStoryGet(corr, "reason").(string)
		if !isStr {
			pyx.Fail("db_sv_story_close_reason_type")
		}
		short, _ := DbSvStoryGet(d, "short").(string)
		long, _ := DbSvStoryGet(d, "long").(string)
		d = quality.JsonObjSet(d, "short", short+" (corrected "+sign+dbSvCloseMoney(pyx.AbsN(delta).Value())+")")
		d = quality.JsonObjSet(d, "long", long+". "+reason)
		display = d
	}
	held := DbSvStoryGet(balance, "held_days").(int64)
	return pyx.Dict{{K: "schema", V: int64(1)}, {K: "usd", V: usdV}, {K: "tokens", V: tokensV}, {K: "since", V: since},
		{K: "rechecking", V: held > 0}, {K: "held_days", V: held}, {K: "last_correction", V: correction}, {K: "display", V: display}}
}
