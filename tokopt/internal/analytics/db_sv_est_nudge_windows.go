//go:build windows

package analytics

// db_sv_est_nudge_windows.go: nudge_followthrough.resolve(facade, conn) as
// savings._savings_summary_uncached runs it on its connection before reading savings_events:
// pending context nudges are classified from their transcripts (and the next session's), and
// a followed nudge books a nudge_followed savings row. Called by savings-core's summary
// (dbSvCoreSummaryCompute) in place of its hand-off.
//
// Mirrors (skills/token-optimizer/scripts/_measure/nudge_followthrough.py): resolve, _schema,
// _diagnostic, _epoch, _rows (the "nudge" projection is a faithful subset of the transcript,
// so the transcript itself is read), _context, _message, _ident, _requests, classify, _start,
// _project_index, _nudged_rows, _successor_rows, _next_session, _session_ended (the facade has
// no _session_process_alive: no probe), with pricing._is_priced_model / _get_model_cost.
//
// Python's resolve uses the summary's own connection; this port opens a writable one, commits
// on it, and closes it before the summary reads through its read-only connection.
// Hand-offs: transcripts with bytes errors='replace' would rewrite, timestamps this port cannot
// parse with certainty, a non-str transcript_path, and a non-str truthy model id.

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Fork rules on top of upstream (rule 2):
//   - A compaction Claude Code runs on its own (compactMetadata.trigger other than
//     "manual") is not the user following a nudge: the nudge is ignored. Only a manual
//     /compact, /clear or a new session counts.
//   - A followed nudge credits at most dbSvEstNudgeMaxRequests later requests, not 50.
//   - Credits booked under the old rule are checked again once (revalidate): a credit
//     whose action was an automatic compaction is deleted.
const (
	dbSvEstNudgeMaxRequests = 20
	dbSvEstNudgeRule        = 2
)

// dbSvEstNudgeAutoCompact reports whether row is a compact boundary the user did not ask
// for. A boundary without a trigger counts as automatic: it cannot show the user acted.
func dbSvEstNudgeAutoCompact(row pyx.JsonObj) bool {
	if pyx.PtQGet(row, "type", nil) != "system" || pyx.PtQGet(row, "subtype", nil) != "compact_boundary" {
		return false
	}
	meta, _ := pyx.PtQGet(row, "compactMetadata", nil).(pyx.JsonObj)
	return meta == nil || pyx.PtQGet(meta, "trigger", nil) != "manual"
}

// dbSvEstNudgeAbort is an exception that reaches resolve's outer `except Exception`.
type dbSvEstNudgeAbort struct{ class string }

func dbSvEstNudgeRaise(class string) { panic(dbSvEstNudgeAbort{class}) }

// dbSvEstNudge carries one resolve run.
type dbSvEstNudge struct {
	c   *dbcore.DbCtx
	now float64
}

type dbSvEstNudgeEvent struct {
	id       int64
	sid      any
	ts       any
	before   any
	path     string
	tsEpoch  float64
	pathKey  string // normcase(str(Path(path)))
	parent   string // str(Path(path).parent)
	parentKy string
}

type dbSvEstNudged struct {
	rows []pyx.JsonObj
	end  float64
}

type dbSvEstNudgeOutcome struct {
	status   string
	action   any
	requests []pyx.JsonObj
}

// dbSvEstNudgeResolve mirrors nudge_followthrough.resolve(facade, conn).
func dbSvEstNudgeResolve(c *dbcore.DbCtx) {
	conn, err := store.ColConnectTrendsErr(c.TrendsDB)
	if err != nil {
		pyx.PtQFail("db_sv_est_nudge_conn") // the summary's own connection is open in Python
	}
	defer conn.Close()
	n := &dbSvEstNudge{c: c, now: dbcore.DbEpoch(c.Now())}
	if a, aborted := platform.CatchAs[dbSvEstNudgeAbort](func() { n.run(conn) }); aborted {
		_ = conn.Rollback()
		n.diag(a.class)
	}
}

// dbSvEstNudgeCheck raises a failed database call as its sqlite3 exception class.
func dbSvEstNudgeCheck(err error) {
	if err != nil {
		dbSvEstNudgeRaise(dbSvEstNudgeClass(err))
	}
}

func dbSvEstNudgeClass(err error) string {
	if cls := codemap.CmDBClass(err); cls != "" {
		return cls
	}
	return platform.SsMisc2PyErrName(err)
}

func (n *dbSvEstNudge) run(conn *platform.SqlDB) {
	_, err := conn.Exec(store.TrendsNudgeEventsSQL)
	dbSvEstNudgeCheck(err)
	dbSvEstNudgeCheck(conn.Commit())
	n.revalidate(conn)
	res, err := conn.Query("SELECT id,session_uuid,ts,context_tokens,transcript_path,savings_event_id FROM nudge_events WHERE status='pending' AND savings_event_id IS NULL")
	dbSvEstNudgeCheck(err)
	var events []*dbSvEstNudgeEvent
	for _, r := range res {
		if !dbcore.DbPricingSQLTruthy(r[4]) {
			continue
		}
		ep, ok := n.epoch(r[2])
		if !ok {
			continue
		}
		path, isStr := r[4].(string)
		if !isStr {
			pyx.PtQFail("db_sv_est_nudge_path_type") // Path(non-str): TypeError
		}
		id, isInt := r[0].(int64)
		if !isInt {
			pyx.PtQFail("db_sv_est_nudge_id_type")
		}
		p := keepwarm.DkModPathOf(path).Str
		parent := filepath.Dir(p)
		events = append(events, &dbSvEstNudgeEvent{id: id, sid: r[1], ts: r[2], before: r[3], path: path,
			tsEpoch: ep, pathKey: strings.ToLower(p), parent: parent, parentKy: strings.ToLower(parent)})
	}
	if len(events) == 0 {
		return
	}
	// first_stamp, in first-seen path order.
	var paths []string
	first := map[string]float64{}
	for _, e := range events {
		v, seen := first[e.path]
		if !seen {
			paths = append(paths, e.path)
			v = math.Inf(1)
		}
		if e.tsEpoch < v { // min(first_stamp.get(path, inf), _epoch(ts))
			v = e.tsEpoch
		}
		first[e.path] = v
	}
	nudged := map[string]dbSvEstNudged{}
	for _, p := range paths {
		rows, end, err := n.nudgedRows(p, first[p])
		if err != nil {
			n.diag(dbSvEstNudgeClass(err))
			continue
		}
		if end != nil {
			nudged[p] = dbSvEstNudged{rows, *end}
		}
	}
	type project struct{ dir, key string }
	var projects []project
	seenProject := map[string]bool{}
	for _, p := range paths {
		pp := keepwarm.DkModPathOf(p).Str
		dir := filepath.Dir(pp)
		if k := strings.ToLower(dir); !seenProject[k] {
			seenProject[k] = true
			projects = append(projects, project{dir, k})
		}
	}
	indexes := map[string]map[string]dbSvEstNudgeStart{}
	for _, pr := range projects {
		since := math.Inf(1)
		for p, v := range nudged {
			if strings.ToLower(filepath.Dir(keepwarm.DkModPathOf(p).Str)) == pr.key && v.end < since {
				since = v.end
			}
		}
		starts, failures := n.projectIndex(pr.dir, since-300)
		for _, f := range failures {
			n.diag(f)
		}
		indexes[pr.key] = starts
	}
	successors := map[string][]pyx.JsonObj{}
	prepared := map[int64]dbSvEstNudgeOutcome{}
	claimedSessions := map[string]bool{}
	sort.SliceStable(events, func(i, j int) bool { // key=(epoch or 0, id), reverse=True
		a, b := events[i], events[j]
		if a.tsEpoch != b.tsEpoch {
			return a.tsEpoch > b.tsEpoch
		}
		return a.id > b.id
	})
	for _, e := range events {
		nd, has := nudged[e.path]
		if !has {
			continue
		}
		out := n.classify(nd.rows, e.ts, nil)
		if out.status == "pending" {
			next := n.nextSession(e.pathKey, e.tsEpoch, nd.end, indexes[e.parentKy])
			var nextRows []pyx.JsonObj
			if next != "" && n.now-nd.end >= 1800 { // _session_ended
				if _, cached := successors[next]; !cached {
					rows, err := n.successorRows(next)
					if err != nil {
						n.diag(dbSvEstNudgeClass(err))
						rows = nil
					}
					successors[next] = rows
				}
				nextRows = successors[next]
			}
			if len(nextRows) > 0 {
				out = n.classify(nd.rows, e.ts, nextRows)
				if out.status == "followed" {
					if claimedSessions[next] {
						out = dbSvEstNudgeOutcome{status: "ignored"}
					} else {
						claimedSessions[next] = true
					}
				}
			}
		}
		prepared[e.id] = out
	}
	dbSvEstNudgeCheck(conn.Begin("BEGIN IMMEDIATE"))
	claimed := map[string]bool{}
	for _, e := range events {
		out, has := prepared[e.id]
		if !has {
			continue
		}
		cur, err := conn.QueryRow("SELECT status,savings_event_id FROM nudge_events WHERE id=?", e.id)
		dbSvEstNudgeCheck(err)
		if cur == nil || cur[0] != "pending" || cur[1] != nil {
			continue
		}
		var eventID any = cur[1]
		cost := 0.0
		var tokens int64
		key := keepwarm.DbCacheTupleKey(e.sid, out.action)
		duplicate := claimed[key]
		if pyx.PtQTruthy(out.action) {
			claimed[key] = true
		}
		if out.status == "followed" && len(out.requests) > 0 && dbcore.DbPricingSQLTruthy(e.before) && !duplicate {
			after := dbSvEstNudgeContext(out.requests[0])
			before, ok := dbcore.DbPricingIntStrict(e.before)
			if !ok {
				dbSvEstNudgeRaise("ValueError") // int() of a str that is no int, or of NaN
			}
			delta := max(0, before-after)
			for _, m := range out.requests {
				if n.priced(pyx.PtQGet(m, "model", nil)) {
					cost += dbcore.DbPricingModelCost(n.c, pyx.PtQGet(m, "model", nil).(string), 0, 0, delta, 0, "", nil, nil, false)
					tokens += delta
				}
			}
			if cls, skip := n.oldCredit(conn, e.sid, out.action); skip {
				n.diag(cls)
				continue
			} else if cls == "credited" {
				cost, tokens = 0, 0
			}
		}
		if cost > 0 {
			ep, ok := n.epoch(out.action)
			if !ok {
				dbSvEstNudgeRaise("TypeError") // datetime.fromtimestamp(None)
			}
			_, err := conn.Exec("INSERT INTO savings_events(timestamp,event_type,tokens_saved,cost_saved_usd,session_id,session_uuid,detail,model,unjoinable) VALUES(?,?,?,?,?,?,?,?,?)",
				DbSvEstFromTimestampISO(ep, n.c.Loc), "nudge_followed", tokens, cost, DbSvEstSQLArg(e.sid),
				DbSvEstSQLArg(e.sid), "nudge_id="+pyx.I(e.id).Str(), nil, int64(0))
			dbSvEstNudgeCheck(err)
			row, err := conn.QueryRow("SELECT last_insert_rowid()")
			dbSvEstNudgeCheck(err)
			eventID = row[0]
		}
		_, err = conn.Exec("UPDATE nudge_events SET status=?,action_ts=?,savings_event_id=?,rule=? WHERE id=?",
			out.status, DbSvEstSQLArg(out.action), eventID, int64(dbSvEstNudgeRule), e.id)
		dbSvEstNudgeCheck(err)
	}
	dbSvEstNudgeCheck(conn.Commit())
}

// revalidate checks once, under the current rule, every credit booked under an older one:
// a credit whose action was an automatic compaction is deleted and its nudge marked
// ignored. A credit whose transcript cannot be read is kept (nothing proves it wrong).
func (n *dbSvEstNudge) revalidate(conn *platform.SqlDB) {
	cols, err := conn.Query("SELECT name FROM pragma_table_info('nudge_events')")
	dbSvEstNudgeCheck(err)
	hasRule := false
	for _, c := range cols {
		if c[0] == "rule" {
			hasRule = true
		}
	}
	if !hasRule {
		_, err = conn.Exec("ALTER TABLE nudge_events ADD COLUMN rule INTEGER")
		dbSvEstNudgeCheck(err)
		dbSvEstNudgeCheck(conn.Commit())
	}
	res, err := conn.Query("SELECT id,transcript_path,action_ts,savings_event_id FROM nudge_events WHERE status='followed' AND savings_event_id IS NOT NULL AND (rule IS NULL OR rule < ?)", int64(dbSvEstNudgeRule))
	dbSvEstNudgeCheck(err)
	if len(res) == 0 {
		return
	}
	auto := map[string]map[string]bool{} // transcript path -> timestamps of automatic boundaries
	for _, r := range res {
		path, isStr := r[1].(string)
		if !isStr || auto[path] != nil {
			continue
		}
		stamps := map[string]bool{}
		if rows, err := n.revalidateRows(path); err == nil {
			for _, row := range rows {
				if ts, ok := pyx.PtQGet(row, "timestamp", nil).(string); ok && dbSvEstNudgeAutoCompact(row) {
					stamps[ts] = true
				}
			}
		}
		auto[path] = stamps
	}
	dbSvEstNudgeCheck(conn.Begin("BEGIN IMMEDIATE"))
	for _, r := range res {
		path, _ := r[1].(string)
		action, _ := r[2].(string)
		if action != "" && auto[path][action] {
			_, err = conn.Exec("DELETE FROM savings_events WHERE id=? AND event_type='nudge_followed'", r[3])
			dbSvEstNudgeCheck(err)
			_, err = conn.Exec("UPDATE nudge_events SET status='ignored',savings_event_id=NULL,rule=? WHERE id=?", int64(dbSvEstNudgeRule), r[0])
		} else {
			_, err = conn.Exec("UPDATE nudge_events SET rule=? WHERE id=?", int64(dbSvEstNudgeRule), r[0])
		}
		dbSvEstNudgeCheck(err)
	}
	dbSvEstNudgeCheck(conn.Commit())
}

// revalidateRows is rows(path) for revalidate: a transcript the port cannot read exactly
// (invalid UTF-8, an unsure JSON line) counts as unreadable, so its credit is kept and its
// rule stamped, instead of failing the savings summary on every build.
func (n *dbSvEstNudge) revalidateRows(path string) (rows []pyx.JsonObj, err error) {
	why := pyx.AvWhy
	if platform.CatchSkip(func() { rows, err = n.rows(path) }) != nil {
		pyx.AvWhy = why
		return nil, errDbSvEstNudgeUnsure
	}
	return rows, err
}

var errDbSvEstNudgeUnsure = errors.New("transcript not readable exactly")

// DbSvEstSQLArg is a decoded JSON value as sqlite3 binds it (a JSON number is an int or float).
func DbSvEstSQLArg(v any) any {
	if x, isNum := v.(json.Number); isNum {
		n, _ := pyx.PtQNumOf(x)
		return n.Value()
	}
	return v
}

// priced is facade._is_priced_model(model).
func (n *dbSvEstNudge) priced(model any) bool {
	if !pyx.PtQTruthy(model) {
		return false
	}
	s, isStr := model.(string)
	if !isStr {
		pyx.PtQFail("db_sv_est_nudge_model_type")
	}
	return dbcore.DbPricingIsPriced(n.c, s, "")
}

// oldCredit runs the "existing compaction credits take precedence" check: "credited" when a
// credit lies within 120 s of the action, skip=true with the exception class when it raises.
func (n *dbSvEstNudge) oldCredit(conn *platform.SqlDB, sid, action any) (string, bool) {
	var actionEp *float64 // _epoch(action) or 0, evaluated only when a row is compared
	arg := DbSvEstSQLArg(sid)
	for _, q := range []string{
		"SELECT timestamp FROM compression_events WHERE (session_uuid=? OR session_id=?) AND (feature LIKE '%compact%' OR feature IN ('quality_nudge','mod_clean','mod_clean_first')) AND verified=1",
		"SELECT timestamp FROM savings_events WHERE (session_uuid=? OR session_id=?) AND (event_type LIKE '%compact%' OR event_type IN ('quality_nudge','mod_clean','mod_clean_first')) AND event_type != 'mod_compaction_cost'",
	} {
		rows, err := conn.Query(q, arg, arg)
		if err != nil {
			return dbSvEstNudgeClass(err), true
		}
		for _, r := range rows {
			t, ok := n.epoch(r[0])
			if !ok {
				t = 0
			}
			if actionEp == nil {
				a, ok := n.epoch(action)
				if !ok {
					a = 0
				}
				actionEp = &a
			}
			if math.Abs(float64(t-*actionEp)) <= 120 {
				return "credited", false
			}
		}
	}
	return "", false
}

// ---- time ----------------------------------------------------------------------------------

// epoch is nudge_followthrough._epoch(value): ok=false for None.
func (n *dbSvEstNudge) epoch(v any) (float64, bool) {
	switch x := v.(type) {
	case nil, bool, []any, pyx.JsonObj:
		return 0, false // "None" / "True" / a repr: ValueError
	case string:
		ep, st := quality.IsoEpoch(n.c.Env, strings.ReplaceAll(x, "Z", "+00:00"), false)
		switch st {
		case quality.PtQISOOK:
			return ep, true
		case quality.PtQISOInvalid:
			return 0, false
		}
		pyx.PtQFail("db_sv_est_nudge_timestamp_unsure")
	}
	pyx.PtQFail("db_sv_est_nudge_timestamp_type") // str() of a number may parse as a basic-format date
	return 0, false
}

// DbSvEstFromTimestampISO is datetime.fromtimestamp(ep).isoformat() in loc (microseconds
// rounded half-even, as _PyTime_ObjectToTimeval does).
func DbSvEstFromTimestampISO(ep float64, loc *time.Location) string {
	if ep != ep || math.IsInf(ep, 0) || math.Abs(ep) > 1e14 {
		pyx.PtQFail("db_sv_est_nudge_fromtimestamp_range")
	}
	intpart, frac := math.Modf(ep)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		us -= 1e6
		intpart++
	} else if us < 0 {
		us += 1e6
		intpart--
	}
	return dbcore.DbISOFormat(time.Unix(int64(intpart), int64(us)*1000), loc)
}

// ---- transcripts ---------------------------------------------------------------------------

// rows is nudge_followthrough._rows(path): dict rows whose isSidechain is falsy.
func (n *dbSvEstNudge) rows(path string) ([]pyx.JsonObj, error) {
	raw, err := os.ReadFile(keepwarm.DkModPathOf(path).Str)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		pyx.PtQFail("db_sv_est_nudge_transcript_bytes") // errors='replace' would rewrite them
	}
	var out []pyx.JsonObj
	for _, line := range keepwarm.DkModTextLines(string(raw)) {
		v, jerr := pyx.JsonLoads(line)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("db_sv_est_nudge_transcript_json")
		}
		if row, isObj := v.(pyx.JsonObj); jerr == nil && isObj && !pyx.PtQTruthy(pyx.PtQGet(row, "isSidechain", nil)) {
			out = append(out, row)
		}
	}
	return out, nil
}

// nudgedRows is _nudged_rows(path, stamp): the rows from the nudge on plus the newest row,
// and the session's last timestamp (nil for None).
func (n *dbSvEstNudge) nudgedRows(path string, stamp float64) ([]pyx.JsonObj, *float64, error) {
	rows, err := n.rows(path)
	if err != nil {
		return nil, nil, err
	}
	var kept []pyx.JsonObj
	var end *float64
	var newest pyx.JsonObj
	for _, row := range rows {
		ts, ok := n.epoch(pyx.PtQGet(row, "timestamp", nil))
		if !ok {
			continue
		}
		if end == nil || ts > *end {
			v := ts
			end, newest = &v, row
		}
		if ts >= stamp {
			kept = append(kept, row)
		}
	}
	if newest != nil {
		ts, ok := n.epoch(pyx.PtQGet(newest, "timestamp", nil))
		if !ok {
			ts = 0
		}
		if ts < stamp {
			kept = append(kept, newest)
		}
	}
	return kept, end, nil
}

// successorRows is _successor_rows(path).
func (n *dbSvEstNudge) successorRows(path string) ([]pyx.JsonObj, error) {
	rows, err := n.rows(path)
	if err != nil {
		return nil, err
	}
	r := &dbSvEstNudgeReq{seen: map[string]bool{}}
	for i, row := range rows {
		r.add(row)
		if pyx.PtQGet(row, "type", nil) == "assistant" && len(r.out) >= dbSvEstNudgeMaxRequests {
			return rows[:i+1], nil
		}
	}
	return rows, nil
}

// dbSvEstNudgeStart is one entry of _project_index's starts: str(path) and its first stamp.
type dbSvEstNudgeStart struct {
	str   string
	start float64
}

// projectIndex is _project_index(directory, since): starts keyed by normcase(str(path)), and
// the exception classes of the transcripts that failed.
func (n *dbSvEstNudge) projectIndex(dir string, since float64) (map[string]dbSvEstNudgeStart, []string) {
	starts := map[string]dbSvEstNudgeStart{}
	var failures []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		return starts, nil // pathlib's glob yields nothing for an unreadable directory
	}
	for _, e := range entries {
		name := e.Name()
		if len(name) < 6 || !strings.EqualFold(name[len(name)-6:], ".jsonl") {
			continue // glob('*.jsonl') is case-insensitive on Windows
		}
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		full := dir + `\` + name
		st, err := os.Stat(full)
		if err != nil {
			failures = append(failures, platform.SsMisc2PyErrName(err))
			continue
		}
		mt := st.ModTime()
		if float64(float64(mt.Unix())+float64(mt.Nanosecond())*1e-9) < since {
			continue
		}
		if st.IsDir() {
			failures = append(failures, "PermissionError") // open() of a directory on Windows
			continue
		}
		start, err := n.start(full)
		if err != nil {
			failures = append(failures, platform.SsMisc2PyErrName(err))
			continue
		}
		if start != nil {
			starts[strings.ToLower(full)] = dbSvEstNudgeStart{full, *start}
		}
	}
	return starts, failures
}

// start is _start(path): the first stamp of a dict, non-sidechain row.
func (n *dbSvEstNudge) start(path string) (*float64, error) {
	rows, err := n.rows(path)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if ts, ok := n.epoch(pyx.PtQGet(row, "timestamp", nil)); ok {
			return &ts, nil
		}
	}
	return nil, nil
}

// nextSession is _next_session(path, stamp, end, starts): "" for None.
func (n *dbSvEstNudge) nextSession(current string, stamp, end float64, starts map[string]dbSvEstNudgeStart) string {
	best := dbSvEstNudgeStart{}
	found := false
	for k, s := range starts {
		if k == current || !(s.start > end) || !(s.start > stamp) {
			continue
		}
		if !found || s.start < best.start || (s.start == best.start && s.str < best.str) {
			best, found = s, true
		}
	}
	if !found {
		return ""
	}
	return best.str
}

// ---- classify --------------------------------------------------------------------------------

// dbSvEstNudgeContext is _context(message).
func dbSvEstNudgeContext(message pyx.JsonObj) int64 {
	u := pyx.PtQGet(message, "usage", nil)
	if !pyx.PtQTruthy(u) {
		return 0
	}
	usage, isObj := u.(pyx.JsonObj)
	if !isObj {
		return 0 // .get: AttributeError
	}
	var sum int64
	for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		v := pyx.PtQGet(usage, k, nil)
		if !pyx.PtQTruthy(v) {
			continue
		}
		if num, isNum := pyx.PtQNumOf(v); isNum && num.IsF && (num.F != num.F || math.IsInf(num.F, 0)) {
			return 0 // ValueError / OverflowError
		}
		i, ok := dbcore.DbPricingIntStrict(v)
		if !ok {
			return 0
		}
		sum += i
	}
	return sum
}

// dbSvEstNudgeIdent is _ident(row, message): ok=false for _MISSING (unhashable).
func dbSvEstNudgeIdent(row, message pyx.JsonObj) (string, bool) {
	v := pyx.PtQGet(message, "id", nil)
	if !pyx.PtQTruthy(v) {
		v = pyx.PtQGet(row, "uuid", nil)
	}
	switch v.(type) {
	case []any, pyx.JsonObj:
		return "", false
	}
	return keepwarm.DbCacheHashKey(v), true
}

func dbSvEstNudgeMessage(row pyx.JsonObj) (pyx.JsonObj, bool) {
	m, ok := pyx.PtQGet(row, "message", nil).(pyx.JsonObj)
	return m, ok
}

// dbSvEstNudgeReq is _requests(rows) built one row at a time.
type dbSvEstNudgeReq struct {
	seen map[string]bool
	out  []pyx.JsonObj
}

func (r *dbSvEstNudgeReq) add(row pyx.JsonObj) {
	if len(r.out) >= dbSvEstNudgeMaxRequests || pyx.PtQGet(row, "type", nil) != "assistant" {
		return
	}
	message, ok := dbSvEstNudgeMessage(row)
	if !ok {
		return
	}
	ident, ok := dbSvEstNudgeIdent(row, message)
	if !ok {
		return
	}
	if !r.seen[ident] && dbSvEstNudgeContext(message) > 0 {
		r.seen[ident] = true
		r.out = append(r.out, message)
	}
}

// classify is nudge_followthrough.classify(rows, emitted, new_rows).
func (n *dbSvEstNudge) classify(rows []pyx.JsonObj, emitted any, newRows []pyx.JsonObj) dbSvEstNudgeOutcome {
	stamp, ok := n.epoch(emitted)
	if !ok {
		return dbSvEstNudgeOutcome{status: "pending"}
	}
	replies := 0
	var action any
	haveAction := false
	var following []pyx.JsonObj
	seen := map[string]bool{}
	for _, row := range rows {
		ts, ok := n.epoch(pyx.PtQGet(row, "timestamp", nil))
		if !ok || ts < stamp {
			continue
		}
		typ := pyx.PtQGet(row, "type", nil)
		boundary := typ == "system" && pyx.PtQGet(row, "subtype", nil) == "compact_boundary"
		if !haveAction {
			if boundary {
				if dbSvEstNudgeAutoCompact(row) {
					return dbSvEstNudgeOutcome{status: "ignored"} // Claude Code compacted on its own
				}
				action, haveAction = pyx.PtQGet(row, "timestamp", nil), true
				continue
			}
			message, hasMsg := dbSvEstNudgeMessage(row)
			if typ == "user" && hasMsg {
				if s, isStr := pyx.PtQGet(message, "content", nil).(string); isStr && pyx.StripSpace(s) == "/clear" {
					action, haveAction = pyx.PtQGet(row, "timestamp", nil), true
					continue
				}
			}
			if typ == "assistant" && hasMsg {
				ident, ok := dbSvEstNudgeIdent(row, message)
				if !ok {
					continue
				}
				if !seen[ident] {
					seen[ident] = true
					replies++
				}
				if replies > 20 {
					return dbSvEstNudgeOutcome{status: "ignored"}
				}
			}
		} else if boundary {
			break
		} else if typ == "assistant" {
			message, hasMsg := dbSvEstNudgeMessage(row)
			if !hasMsg {
				continue
			}
			ident, ok := dbSvEstNudgeIdent(row, message)
			if !ok {
				continue
			}
			if !seen[ident] && dbSvEstNudgeContext(message) > 0 {
				seen[ident] = true
				following = append(following, message)
				if len(following) == dbSvEstNudgeMaxRequests {
					break
				}
			}
		}
	}
	// `if action is not None`: a row's timestamp may itself be None only when it failed to
	// parse, which the row filter above excludes.
	if haveAction {
		return dbSvEstNudgeOutcome{"followed", action, following}
	}
	if len(newRows) > 0 {
		end := 0.0 // max((_epoch(ts) or 0 for r in rows), default=0)
		for i, r := range rows {
			ts, ok := n.epoch(pyx.PtQGet(r, "timestamp", nil))
			if !ok {
				ts = 0
			}
			if i == 0 || ts > end {
				end = ts
			}
		}
		start := math.Inf(1)
		for _, r := range newRows {
			ts, ok := n.epoch(pyx.PtQGet(r, "timestamp", nil))
			if !ok || ts == 0 {
				ts = math.Inf(1)
			}
			if ts < start {
				start = ts
			}
		}
		if end != 0 && float64(start-end) > 1800 {
			return dbSvEstNudgeOutcome{status: "ignored"}
		}
		req := &dbSvEstNudgeReq{seen: map[string]bool{}}
		for _, r := range newRows {
			req.add(r)
		}
		return dbSvEstNudgeOutcome{"followed", pyx.PtQGet(newRows[0], "timestamp", nil), req.out}
	}
	return dbSvEstNudgeOutcome{status: "pending"}
}

// ---- _diagnostic ---------------------------------------------------------------------------

// diag is nudge_followthrough._diagnostic(facade, exc): one {"operation", "error"} line in
// SNAPSHOT_DIR/nudge-resolve.log (text mode: "\r\n"), rotated at 64 KiB.
func (n *dbSvEstNudge) diag(class string) {
	dir := n.c.SnapshotDir
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	quality.PtNudgeResolveLog(filepath.Join(dir, "nudge-resolve.log"), class)
}
