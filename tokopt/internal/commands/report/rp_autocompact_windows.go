//go:build windows

package report

// rp_autocompact_windows.go: autocompact_advice.refresh_if_allowed(explicit=True) as
// savings.savings_report runs it: the automatic compactions that happened under an applied
// auto-compact window are booked as autocompact_window_estimated savings rows, one
// autocompact_receipts row each.
//
// Mirrors (skills/token-optimizer/scripts/_measure/autocompact_advice.py):
//
//	refresh_if_allowed(explicit=True)          rpSvAutocompactRefresh (first call of the process:
//	                                           the 60-second throttle never holds)
//	refresh_bookings                           rpAcPlan (reads) + rpAcWrite (trends.db)
//	_applications / apply_safe._receipts       rpAcApplications / advice.Receipts
//	_recent_sessions(include_paths=True)       analytics.AvRecentSessions (the apply-safe port)
//	_utc_naive, datetime.fromisoformat         rpAcISO
//	_automatic_boundaries                      rpAcAutoBoundaries
//	_manual_overlap                            rpAcManualOverlap
//	estimate_compaction                        rpAcEstimate (limit_units._resolve_card: analytics.AvCard)
//
// Python reads and writes in one loop. Its reads never depend on its own writes (the
// overlap query reads compression_events and mod_compaction_cost rows only), so this port
// reads everything first and only then writes: whatever it cannot judge hands off before
// the first write. An exception Python raises part-way (refresh_if_allowed swallows it)
// stops the writes at the same point; the commits before it stay, as in Python.
//
// Hand-offs (before any write): what the reused readers refuse (parse_session_turns not
// answered natively, what the transcript index reader refuses, an unusual timestamp or JSON), an
// applied window older than 100,000 days, a boundary timestamp that is a JSON number, a
// boundary uuid that is a container, token counts beyond 2**53.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/advice"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	rpAcEventType   = "autocompact_window_estimated"
	rpAcCreateSQL   = "CREATE TABLE IF NOT EXISTS autocompact_receipts (session_uuid TEXT NOT NULL, boundary_id TEXT NOT NULL, event_id INTEGER NOT NULL, PRIMARY KEY(session_uuid,boundary_id))"
	rpAcReceiptSQL  = "SELECT event_id FROM autocompact_receipts WHERE session_uuid=? AND boundary_id=?"
	rpAcOverlapSQL  = "SELECT detail FROM compression_events WHERE (session_id=? OR session_uuid=?) AND feature IN ('mod_clean','mod_clean_first') UNION ALL SELECT detail FROM savings_events WHERE (session_id=? OR session_uuid=?) AND event_type='mod_compaction_cost'"
	rpAcVoidSQL     = "UPDATE savings_events SET tokens_saved=0,cost_saved_usd=0,detail=? WHERE id=? AND event_type='autocompact_window_estimated' AND (tokens_saved<>0 OR cost_saved_usd<>0)"
	rpAcVoidDetail  = `{"basis": "voided: manual compaction receipt", "net_limit_units": 0}`
	rpAcReestSQL    = "UPDATE savings_events SET tokens_saved=?,cost_saved_usd=?,detail=? WHERE id=? AND event_type='autocompact_window_estimated' AND (tokens_saved<>? OR cost_saved_usd<>? OR detail<>?)"
	rpAcInsertSQL   = "INSERT INTO savings_events(timestamp,event_type,tokens_saved,cost_saved_usd,session_id,session_uuid,detail,model,unjoinable) VALUES(?,?,?,?,?,?,?,?,?)"
	rpAcInsertRcSQL = "INSERT INTO autocompact_receipts VALUES(?,?,?)"
	rpAcMaxDays     = 100_000        // time.Duration overflows past ~106,751 days (analytics.AvRecentSessions)
	rpAcMaxExact    = int64(1) << 53 // int/float comparisons below are exact up to here
)

var rpAcCompactionRe = pyx.LazyRe(`compaction_id=([A-Za-z0-9._-]+)`)

// rpAcApp is one _applications entry (times are naive UTC in microseconds).
type rpAcApp struct {
	start, end       int64
	hasEnd           bool
	window, previous int64
	receiptID, model any
}

// rpAcBoundary is one _automatic_boundaries entry.
type rpAcBoundary struct {
	stamp, before, after int64
	hasAfter             bool
	id                   string
}

// rpAcEst is estimate_compaction's dict.
type rpAcEst struct {
	tokens           int64
	cost, units, own float64
	turns            int64
}

// rpAcStep is one boundary that reached the overlap check, with everything the writes need.
type rpAcStep struct {
	sid, uuid  string
	rawID      string // event['boundary_id'] (what _manual_overlap compares)
	boundaryID string // the receipt key
	est        *rpAcEst
	raised     bool // estimate_compaction raised past its except (stops the refresh)
	stamp      string
	detail     string
	model      any
}

// rpSvAutocompactRefresh is autocompact_advice.refresh_if_allowed(facade, explicit=True):
// refresh_bookings with every exception swallowed.
func rpSvAutocompactRefresh(c *dbcore.Ctx) {
	x := analytics.DbGapRfAvCtx(c)
	var steps []rpAcStep
	run := false
	if analytics.AvCatch(func() { steps, run = rpAcPlan(c, x) }) != "" || !run {
		return
	}
	analytics.DbCountedInitDB(c) // conn = facade._init_trends_db()
	rpAcWrite(c, steps)
}

// ---- reads ---------------------------------------------------------------------------------

// rpAcPlan is refresh_bookings up to its writes: run=false where it returns or raises
// before _init_trends_db.
func rpAcPlan(c *dbcore.Ctx, x *analytics.AvCtx) (steps []rpAcStep, run bool) {
	apps := rpAcApplications(x)
	if len(apps) == 0 {
		return nil, false
	}
	first := apps[0].start
	for _, a := range apps[1:] {
		first = min(first, a.start)
	}
	// max(30, (now - min(start)).days + 1): timedelta.days floors.
	span := c.Now().UnixMicro() - first
	days := span / 86_400_000_000
	if span%86_400_000_000 != 0 && span < 0 {
		days--
	}
	days = max(30, days+1)
	if days > rpAcMaxDays {
		pyx.Fail("autocompact_window_applied_too_long_ago")
	}
	sessions := analytics.AvRecentSessions(x, int(days))
	// From here on Python has run _init_trends_db and created autocompact_receipts: an
	// exception only stops the loop.
	analytics.AvCatch(func() { rpAcPlanSessions(x, apps, sessions, &steps) })
	return steps, true
}

// rpAcPlanSessions is refresh_bookings' loop over the sessions, without the writes. Steps
// are appended as they are reached, so an exception keeps the ones before it.
func rpAcPlanSessions(x *analytics.AvCtx, apps []rpAcApp, sessions []analytics.AvSession, steps *[]rpAcStep) {
	for _, s := range sessions {
		sid := quality.PtQStemOf(s.Path)
		uuid := pyx.ExtractSessionUUID(sid) // (None, True) and (None, False) both skip
		if uuid == "" {
			continue
		}
		bounds, ok := rpAcAutoBoundaries(x, s.Path)
		if !ok {
			continue // OSError
		}
		for _, ev := range bounds {
			var app *rpAcApp
			for i := range apps {
				a := &apps[i]
				if a.start <= ev.stamp && (!a.hasEnd || ev.stamp < a.end) && (app == nil || a.start > app.start) {
					app = a
				}
			}
			if app == nil {
				continue
			}
			var earlier, later []analytics.AvTurn
			for _, t := range s.Turns {
				if t.Us <= ev.stamp {
					earlier = append(earlier, t)
				} else {
					later = append(later, t)
				}
			}
			for _, b := range s.Bounds {
				if b > ev.stamp {
					var kept []analytics.AvTurn
					for _, t := range later {
						if t.Us < b {
							kept = append(kept, t)
						}
					}
					later = kept
					break
				}
			}
			if len(earlier) == 0 || len(later) == 0 {
				continue
			}
			prior := earlier[len(earlier)-1]
			if pyx.PtQTruthy(app.model) && !settingspkg.SsPyEqual(pyx.DictGetOr(prior.T, "model", nil), app.model) {
				continue
			}
			after := ev.after
			if !ev.hasAfter {
				after = later[0].Context // int(later[0].get('context') or 0)
			}
			position := len(earlier)
			var cohort []int64
			for _, o := range sessions {
				if o.Path != s.Path && len(o.Turns) >= position {
					cohort = append(cohort, int64(max(0, len(o.Turns)-position)))
				}
			}
			if len(cohort) < 5 {
				continue
			}
			sort.Slice(cohort, func(i, j int) bool { return cohort[i] < cohort[j] })
			// statistics.median(cohort) doubled (an int, also for an even count).
			med2 := 2 * cohort[len(cohort)/2]
			if len(cohort)%2 == 0 {
				med2 = cohort[len(cohort)/2-1] + cohort[len(cohort)/2]
			}
			stamp := time.UnixMicro(ev.stamp).UTC()
			boundaryID := ev.id
			if boundaryID == "" {
				sum := sha256.Sum256([]byte(sid + dbcore.ISOFormat(stamp, time.UTC) + strconv.FormatInt(ev.before, 10)))
				boundaryID = hex.EncodeToString(sum[:])
			}
			step := rpAcStep{sid: sid, uuid: uuid, rawID: ev.id, boundaryID: boundaryID,
				stamp: dbcore.ISOFormat(stamp, x.Db.Loc), model: analytics.DbSvEstSQLArg(pyx.DictGetOr(prior.T, "model", nil))}
			est, raised := rpAcEstimate(x, ev, after, app.window, app.previous, prior, later, med2)
			step.est, step.raised = est, raised
			if est != nil {
				step.detail = pyx.Dumps(pyx.Dict{
					{K: "basis", V: "pessimistic estimate"}, {K: "compaction_id", V: boundaryID},
					{K: "net_limit_units", V: est.units}, {K: "own_cost_usd", V: est.own},
					{K: "continuation_turns", V: est.turns}, {K: "receipt_id", V: app.receiptID},
				}, true, true)
			}
			*steps = append(*steps, step)
		}
	}
}

// rpAcApplications is _applications(facade). An exception outside its per-item try raises.
func rpAcApplications(x *analytics.AvCtx) []rpAcApp {
	// os.environ.get(...) is not None: the settings.json and receipt reads before it only
	// matter when they raise, and then nothing is booked either.
	if _, has := os.LookupEnv(analytics.AvEnvWindow); has {
		return nil
	}
	if _, has := os.LookupEnv(analytics.AvEnvPct); has {
		return nil
	}
	if raw, err := os.ReadFile(advice.ReceiptsPath(x)); err == nil && !utf8.Valid(raw) {
		analytics.AvRaise("UnicodeDecodeError") // read_text(encoding='utf-8')
	}
	rows := advice.Receipts(x)
	if !rpAcAnyApplied(rows) {
		return nil // [] or an exception: nothing is booked either way (settings.json unread)
	}
	settings := quality.ReadSettingsJSON(x.C.Env)
	if pyx.DictGetOr(rpAcOrDict(pyx.DictGetOr(settings, "env", nil)), analytics.AvEnvPct, nil) != nil {
		return nil
	}
	var apps []rpAcApp
	for _, receipt := range rows {
		if st, _ := pyx.DictGet(receipt, "status"); st != "complete" {
			continue
		}
		for _, it := range rpAcIter(pyx.DictGetOr(receipt, "items", []any{})) {
			item, isObj := it.(pyx.Dict)
			if !isObj {
				analytics.AvRaise("AttributeError")
			}
			if k, _ := pyx.DictGet(item, "kind"); k != "autocompact_window" || !pyx.PtQTruthy(pyx.DictGetOr(item, "ok", nil)) {
				continue
			}
			var app rpAcApp
			keep := false
			switch name := analytics.AvCatch(func() { app, keep = rpAcApplication(x, settings, rows, receipt, item) }); name {
			case "":
			case "ValueError", "TypeError", "KeyError", "AttributeError":
				keep = false
			default:
				analytics.AvRaise(name)
			}
			if keep {
				apps = append(apps, app)
			}
		}
	}
	return apps
}

// rpAcAnyApplied reports a complete receipt with an ok autocompact_window item (in a list).
func rpAcAnyApplied(rows []pyx.Dict) bool {
	for _, r := range rows {
		if st, _ := pyx.DictGet(r, "status"); st != "complete" {
			continue
		}
		items, _ := pyx.DictGet(r, "items")
		list, _ := items.([]any)
		for _, it := range list {
			if item, isObj := it.(pyx.Dict); isObj {
				if k, _ := pyx.DictGet(item, "kind"); k == "autocompact_window" && pyx.PtQTruthy(pyx.DictGetOr(item, "ok", nil)) {
					return true
				}
			}
		}
	}
	return false
}

// rpAcApplication is the body of _applications' per-item try: keep=false is its `continue`.
func rpAcApplication(x *analytics.AvCtx, settings pyx.Dict, rows []pyx.Dict, receipt, item pyx.Dict) (rpAcApp, bool) {
	startV := pyx.DictGetOr(item, "applied_at", nil)
	if !pyx.PtQTruthy(startV) {
		startV = rpAcKey(receipt, "ts")
	}
	app := rpAcApp{start: rpAcLocalISO(x, startV)}
	app.window = analytics.AvIntOf(rpAcKey(item, "after"))
	app.previous = analytics.AvIntOf(rpAcKey(item, "previous_window"))
	// A receipt from before Claude Code 2.1.334 names its old default. Today it
	// compacts at the new one by itself, so a window at or above that saves nothing.
	if app.previous == quality.PtQCompactWindow1MFull {
		app.previous = quality.PtQCompactWindow1MDefault
		if app.window >= app.previous {
			return app, false
		}
	}
	setting := rpAcOrDict(pyx.DictGetOr(item, "setting", nil))
	settingModel := pyx.DictGetOr(setting, "model", nil)
	app.model = pyx.DictGetOr(item, "main_model", nil)
	var current any
	if pyx.PtQTruthy(settingModel) {
		models := rpAcOrDict(pyx.DictGetOr(settings, "modelSettings", nil))
		var entry any
		switch m := settingModel.(type) {
		case string:
			entry = pyx.DictGetOr(models, m, nil)
		case []any, pyx.Dict:
			analytics.AvRaise("TypeError") // unhashable key
		default:
			// a number or bool never equals a JSON object key (always a str)
		}
		current = pyx.DictGetOr(rpAcOrDict(entry), "autoCompactWindow", nil)
	} else {
		current = pyx.DictGetOr(settings, "autoCompactWindow", nil)
	}
	rid := pyx.DictGetOr(receipt, "receipt_id", nil)
	var itemID any
	haveID := false
	for _, r := range rows {
		if !settingspkg.SsPyEqual(pyx.DictGetOr(r, "undo_of", nil), rid) {
			continue
		}
		undone := false
		for _, it := range rpAcIter(pyx.DictGetOr(r, "items", []any{})) {
			i, isObj := it.(pyx.Dict)
			if !isObj {
				analytics.AvRaise("AttributeError")
			}
			id := pyx.DictGetOr(i, "id", nil)
			if !haveID {
				itemID, haveID = rpAcKey(item, "id"), true
			}
			if settingspkg.SsPyEqual(id, itemID) && pyx.PtQTruthy(pyx.DictGetOr(i, "ok", nil)) {
				undone = true
				break
			}
		}
		if !undone {
			continue
		}
		t := rpAcLocalISO(x, rpAcKey(r, "ts"))
		if !app.hasEnd || t < app.end {
			app.end, app.hasEnd = t, true
		}
	}
	if !app.hasEnd && !settingspkg.SsPyEqual(current, json.Number(strconv.FormatInt(app.window, 10))) {
		return app, false
	}
	app.receiptID = rpAcKey(receipt, "receipt_id")
	return app, true
}

// rpAcKey is d[k] (KeyError when missing).
func rpAcKey(d pyx.Dict, k string) any {
	v, has := pyx.DictGet(d, k)
	if !has {
		analytics.AvRaise("KeyError")
	}
	return v
}

// rpAcOrDict is (v or {}) for a value .get is called on (AttributeError otherwise).
func rpAcOrDict(v any) pyx.Dict {
	if !pyx.PtQTruthy(v) {
		return pyx.Dict{}
	}
	o, isObj := v.(pyx.Dict)
	if !isObj {
		analytics.AvRaise("AttributeError")
	}
	return o
}

// rpAcIter is `for e in v` where every element must then be a dict: a non-empty str or
// dict yields a str (whose .get raises AttributeError), anything else is not iterable.
func rpAcIter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case string:
		if x == "" {
			return nil
		}
		return []any{x[:1]}
	case pyx.Dict:
		if len(x) == 0 {
			return nil
		}
		return []any{x[0].K}
	}
	analytics.AvRaise("TypeError")
	return nil
}

// rpAcLocalISO is datetime.fromisoformat(v).astimezone(timezone.utc).replace(tzinfo=None):
// a naive value is local time.
func rpAcLocalISO(x *analytics.AvCtx, v any) int64 {
	s, isStr := v.(string)
	if !isStr {
		analytics.AvRaise("TypeError")
	}
	return rpAcISO(x, s, x.Db.Loc)
}

// rpAcISO is datetime.fromisoformat(s) as naive UTC microseconds, a naive value read in loc.
// ValueError raises; a shape quality.IsoEpoch does not judge hands off.
func rpAcISO(x *analytics.AvCtx, s string, loc *time.Location) int64 {
	switch _, st := quality.IsoEpoch(x.C.Env, s, false); st {
	case quality.PtQISOInvalid:
		analytics.AvRaise("ValueError")
	case quality.PtQISOOK:
	default:
		pyx.Fail("autocompact timestamp this port does not judge")
	}
	if analytics.AvISOAwareRe().MatchString(s) {
		if t, ok := analytics.AvParseAware(s); ok {
			return t.UnixMicro()
		}
	} else if analytics.AvISONaiveRe().MatchString(s) {
		if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", strings.Replace(s, " ", "T", 1), loc); err == nil {
			return t.UnixMicro()
		}
	}
	pyx.Fail("autocompact timestamp this port does not parse")
	return 0
}

// rpAcAutoBoundaries is _automatic_boundaries(path): ok=false is the OSError the caller
// skips (stat, open or a read error part-way).
func rpAcAutoBoundaries(x *analytics.AvCtx, path string) ([]rpAcBoundary, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	var f io.ReadCloser
	each := collect.EachRawLine
	if st.Size() > transcript.LargeBytes {
		// open_transcript reads it through the transcript index: every indexed record.
		f, err = quality.ColTSOpenIndexed(path)
		each = keepwarm.ColTSEachLine
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var found []rpAcBoundary
	err = each(f, func(line []byte) {
		// errors='replace' only touches invalid bytes: the ASCII needle is found either way.
		if !bytes.Contains(line, []byte("compact_boundary")) {
			return
		}
		var b rpAcBoundary
		keep := false
		switch name := analytics.AvCatch(func() { b, keep = rpAcBoundaryOf(x, pyx.CmDecodeUTF8Replace(line)) }); name {
		case "":
		case "ValueError", "TypeError", "AttributeError", "KeyError":
			keep = false
		default:
			analytics.AvRaise(name)
		}
		if keep {
			found = append(found, b)
		}
	})
	if err != nil {
		return nil, false
	}
	return found, true
}

// rpAcBoundaryOf is one line of _automatic_boundaries' loop (keep=false: `continue`).
func rpAcBoundaryOf(x *analytics.AvCtx, line string) (rpAcBoundary, bool) {
	v, err := pyx.Loads(line)
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("autocompact_boundary_json")
	}
	if err != nil {
		analytics.AvRaise("ValueError")
	}
	row, isObj := v.(pyx.Dict)
	if !isObj {
		analytics.AvRaise("AttributeError")
	}
	if pyx.DictGetOr(row, "type", nil) != "system" || pyx.DictGetOr(row, "subtype", nil) != "compact_boundary" ||
		pyx.PtQTruthy(pyx.DictGetOr(row, "isSidechain", nil)) {
		return rpAcBoundary{}, false
	}
	meta := rpAcOrDict(pyx.DictGetOr(row, "compactMetadata", nil))
	if pyx.DictGetOr(meta, "trigger", nil) != "auto" {
		return rpAcBoundary{}, false
	}
	// _utc_naive(row['timestamp']): str(value), 'Z' -> '+00:00'; a naive value stays as is.
	var s string
	switch ts := rpAcKey(row, "timestamp").(type) {
	case string:
		s = ts
	case nil, bool, []any, pyx.Dict:
		analytics.AvRaise("ValueError") // "None", "True", a repr
	default:
		pyx.Fail("autocompact_boundary_numeric_timestamp") // str() of a number may parse
	}
	b := rpAcBoundary{stamp: rpAcISO(x, strings.ReplaceAll(s, "Z", "+00:00"), time.UTC)}
	b.before = analytics.AvIntOf(rpAcKey(meta, "preTokens"))
	if post := pyx.DictGetOr(meta, "postTokens", nil); post != nil {
		b.after, b.hasAfter = analytics.AvIntOf(post), true
	}
	if u := pyx.DictGetOr(row, "uuid", nil); pyx.PtQTruthy(u) {
		str, ok := pyx.StrScalar(u)
		if !ok {
			pyx.Fail("autocompact_boundary_uuid_container")
		}
		b.id = str
	}
	return b, true
}

// rpAcEstimate is estimate_compaction(facade, event, prior, later, median/2): nil is None,
// raised=true where it raises past its except (IndexError: a median below 1 leaves no turn).
func rpAcEstimate(x *analytics.AvCtx, ev rpAcBoundary, after, window, previous int64, prior analytics.AvTurn, later []analytics.AvTurn, med2 int64) (*rpAcEst, bool) {
	before := ev.before
	if before <= 0 || after <= 0 || window <= 0 || previous <= 0 || after >= before || before >= previous {
		return nil, false
	}
	diff := before - window
	if diff < 0 {
		diff = -diff
	}
	if diff >= rpAcMaxExact || window >= rpAcMaxExact || before >= rpAcMaxExact {
		pyx.Fail("autocompact_tokens_beyond_float")
	}
	if float64(diff) > float64(float64(window)*.1) {
		return nil, false
	}
	if med2 <= 0 { // cohort_turns <= 0
		return nil, false
	}
	turns := later[:min(int64(len(later)), 10, med2/2)]
	var est *rpAcEst
	switch name := analytics.AvCatch(func() { est = rpAcEstimateBody(x, ev.stamp, before, after, prior, turns) }); name {
	case "":
		return est, false
	case "TypeError", "ValueError", "KeyError", "ZeroDivisionError", "AttributeError":
		return nil, false
	}
	return nil, true
}

// rpAcEstimateBody is estimate_compaction's try block (KeyError and friends raise).
func rpAcEstimateBody(x *analytics.AvCtx, stamp, before, after int64, prior analytics.AvTurn, turns []analytics.AvTurn) *rpAcEst {
	card := analytics.AvCard(x, rpAcKey(prior.T, "model"), true, float64(before))
	if len(turns) == 0 {
		analytics.AvRaise("IndexError")
	}
	next := analytics.AvCard(x, rpAcKey(turns[0].T, "model"), true, float64(after))
	if len(card) == 0 || len(next) == 0 {
		return nil
	}
	lifetime := 300.0
	if analytics.AvIntOr0(pyx.DictGetOr(prior.T, "cache_creation_1h", nil)) != 0 {
		lifetime = 3600
	}
	gap := float64(stamp-prior.Us) / 1e6 // timedelta.total_seconds()
	if gap < 0 {
		return nil
	}
	cardIn := rpAcRate(card, "input")
	priorWrite, has := card["cache_write"]
	if !has {
		priorWrite = float64(cardIn * 1.25)
	}
	rate := priorWrite
	if gap <= lifetime {
		rate = rpAcRate(card, "cache_read")
	}
	var nextWrite float64
	if analytics.AvIntOr0(pyx.DictGetOr(turns[0].T, "cache_creation_1h", nil)) != 0 {
		nextIn := rpAcRate(next, "input")
		if nextWrite, has = next["cache_write_1h"]; !has {
			nextWrite = float64(nextIn * 2)
		}
	} else {
		nextIn := rpAcRate(next, "input")
		if nextWrite, has = next["cache_write"]; !has {
			nextWrite = float64(nextIn * 1.25)
		}
	}
	requestCost := float64(float64(before)*rate) / 1000000
	outputCost := float64(float64(after)*rpAcRate(card, "output")) / 1000000
	rebuildCost := float64(float64(after)*nextWrite) / 1000000
	net := float64(-requestCost-outputCost) - rebuildCost
	nextIn := rpAcRate(next, "input")
	if cardIn == 0 || nextIn == 0 {
		analytics.AvRaise("ZeroDivisionError")
	}
	units := float64(float64(-(requestCost+outputCost))*1000000)/cardIn - float64(rebuildCost*1000000)/nextIn
	var tokens int64
	for _, t := range turns {
		actual := min(before-after, max(0, analytics.AvIntOr0(pyx.DictGetOr(t.T, "cache_read", nil))))
		full := t.Context
		if full == 0 {
			full = before // int(turn.get('context') or before)
		}
		tc := analytics.AvCard(x, rpAcKey(t.T, "model"), true, float64(full))
		in, hasIn := tc["input"]
		cr, hasCR := tc["cache_read"]
		if len(tc) == 0 || !hasIn || in == 0 || !hasCR {
			return nil
		}
		value := float64(float64(actual)*cr) / 1000000
		tokens += actual
		net += value
		units += float64(value*1000000) / in
	}
	return &rpAcEst{tokens: tokens, cost: net, units: units,
		own: float64(requestCost+outputCost) + rebuildCost, turns: int64(len(turns))}
}

// rpAcRate is card[key] (KeyError when missing).
func rpAcRate(card map[string]float64, key string) float64 {
	v, has := card[key]
	if !has {
		analytics.AvRaise("KeyError")
	}
	return v
}

// ---- writes --------------------------------------------------------------------------------

// rpAcWrite is refresh_bookings from its CREATE TABLE on, on the _init_trends_db connection.
// A database error, a failed verification or an exception the planner recorded stops it
// (refresh_if_allowed swallows them); closing the connection rolls back an open transaction.
func rpAcWrite(c *dbcore.Ctx, steps []rpAcStep) {
	conn, err := store.ColConnectTrendsErr(c.TrendsDB)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := conn.Exec(rpAcCreateSQL); err != nil || conn.Commit() != nil {
		return
	}
	for i := range steps {
		if !rpAcStepRun(conn, &steps[i]) {
			return
		}
	}
}

// rpAcStepRun is one boundary from the overlap check on: false stops the refresh.
func rpAcStepRun(conn *platform.SQLDB, st *rpAcStep) bool {
	overlap, ok := rpAcManualOverlap(conn, st.sid, st.uuid, st.rawID)
	if !ok {
		return false
	}
	if overlap {
		existing, err := conn.QueryRow(rpAcReceiptSQL, st.uuid, st.boundaryID)
		if err != nil {
			return false
		}
		if existing == nil {
			return true
		}
		// A legacy-mode UPDATE opens a transaction; with no row changed it stays open, as in
		// Python (a later BEGIN IMMEDIATE then fails and ends the refresh).
		n, err := conn.Exec(rpAcVoidSQL, rpAcVoidDetail, existing[0])
		if err != nil {
			return false
		}
		if n != 0 {
			row, err := conn.QueryRow("SELECT tokens_saved,cost_saved_usd FROM savings_events WHERE id=?", existing[0])
			if err != nil {
				return false
			}
			if !rpAcRowEq(row, int64(0), 0.0) {
				_ = conn.Rollback()
				return false // ValueError('reversal not verified')
			}
			if conn.Commit() != nil {
				return false
			}
		}
		return true
	}
	if st.raised {
		return false
	}
	if st.est == nil {
		return true
	}
	if conn.Begin("BEGIN IMMEDIATE") != nil {
		return false
	}
	if !rpAcBook(conn, st) {
		_ = conn.Rollback() // except Exception: conn.rollback(); raise
		return false
	}
	return true
}

// rpAcBook is the BEGIN IMMEDIATE try block: false is a raise (the caller rolls back).
func rpAcBook(conn *platform.SQLDB, st *rpAcStep) bool {
	e := st.est
	old, err := conn.QueryRow(rpAcReceiptSQL, st.uuid, st.boundaryID)
	if err != nil {
		return false
	}
	if old != nil {
		n, err := conn.Exec(rpAcReestSQL, e.tokens, e.cost, st.detail, old[0], e.tokens, e.cost, st.detail)
		if err != nil {
			return false
		}
		if n == 0 {
			return conn.Rollback() == nil
		}
		row, err := conn.QueryRow("SELECT tokens_saved,cost_saved_usd,detail FROM savings_events WHERE id=?", old[0])
		if err != nil || !rpAcRowEq(row, e.tokens, e.cost, st.detail) {
			return false // ValueError('re-estimate not verified')
		}
		return conn.Commit() == nil
	}
	n, err := conn.Exec(rpAcInsertSQL, st.stamp, rpAcEventType, e.tokens, e.cost, st.sid, st.uuid, st.detail, st.model, int64(0))
	if err != nil || n != 1 {
		return false
	}
	idRow, err := conn.QueryRow("SELECT last_insert_rowid()") // cur.lastrowid
	if err != nil || idRow == nil {
		return false
	}
	eventID := idRow[0]
	n, err = conn.Exec(rpAcInsertRcSQL, st.uuid, st.boundaryID, eventID)
	if err != nil || n != 1 {
		return false
	}
	check, err := conn.QueryRow(rpAcReceiptSQL, st.uuid, st.boundaryID)
	if err != nil || !rpAcRowEq(check, eventID) {
		return false // ValueError('receipt not written')
	}
	return conn.Commit() == nil
}

// rpAcManualOverlap is _manual_overlap(conn, sid, session_uuid, boundary_id): ok=false where
// it raises (a database error, or re.search on a truthy detail that is not a str).
func rpAcManualOverlap(conn *platform.SQLDB, sid, uuid, boundaryID string) (overlap, ok bool) {
	rows, err := conn.Query(rpAcOverlapSQL, sid, uuid, sid, uuid)
	if err != nil {
		return false, false
	}
	for _, r := range rows {
		detail := ""
		if dbcore.PricingSQLTruthy(r[0]) {
			s, isStr := r[0].(string)
			if !isStr {
				return false, false // TypeError
			}
			detail = s
		}
		m := rpAcCompactionRe().FindStringSubmatch(detail)
		if m == nil || boundaryID == "" || m[1] == boundaryID {
			return true, true
		}
	}
	return false, true
}

// rpAcRowEq is `row == (want...)` for a fetched row (None never equals a tuple).
func rpAcRowEq(row []any, want ...any) bool {
	if row == nil || len(row) != len(want) {
		return false
	}
	for i := range row {
		if !rpAcSQLEq(row[i], want[i]) {
			return false
		}
	}
	return true
}

// rpAcSQLEq is a == b for a column value against an int, float or str this port wrote.
func rpAcSQLEq(a, b any) bool {
	num := func(v any) (float64, int64, bool, bool) {
		switch x := v.(type) {
		case int64:
			return 0, x, true, true
		case float64:
			return x, 0, false, true
		}
		return 0, 0, false, false
	}
	af, ai, aInt, aNum := num(a)
	bf, bi, bInt, bNum := num(b)
	switch {
	case aNum && bNum:
		switch {
		case aInt && bInt:
			return ai == bi
		case aInt:
			return ai > -rpAcMaxExact && ai < rpAcMaxExact && float64(ai) == bf
		case bInt:
			return bi > -rpAcMaxExact && bi < rpAcMaxExact && af == float64(bi)
		}
		return af == bf
	case aNum || bNum:
		return false
	}
	as, aStr := a.(string)
	bs, bStr := b.(string)
	return aStr && bStr && as == bs
}
