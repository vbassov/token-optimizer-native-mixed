//go:build windows

package analytics

// db_sv_est_nudge_windows.go: nudge_followthrough.resolve(facade, conn) as
// savings._savings_summary_uncached runs it on its connection before reading savings_events:
// pending context nudges are classified from their transcripts (and the next session's), and
// a followed nudge books a nudge_followed savings row. Called by savings-core's summary
// (dbSvCoreSummaryCompute) in place of its hand-off.
//
// Ported from _measure/nudge_followthrough.py and since changed for large transcripts (they
// reach hundreds of MB, and the status bar's child has 90 s):
//   - A transcript is read line by line and only the fields classify looks at are kept.
//   - Each transcript's nudges are classified and committed before the next one is read, so a
//     run that is cut short keeps what it did. "One credit per action" and "one nudge per new
//     session" are therefore checked against the table, not against the run's memory.
//   - A nudge is looked at once per dbSvEstNudgeRecheck. The mark is written before the
//     transcript is read: one that never finishes in time cannot starve the others.
//   - A nudge nobody acted on is closed as ignored after dbSvEstNudgeGiveUp, also when its
//     transcript is gone.
//
// This opens a writable connection, commits on it, and closes it before the summary reads
// through its read-only connection. A line or timestamp that cannot be read is skipped.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/valyala/fastjson"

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

	dbSvEstNudgeEnded   = 1800.0  // seconds without a row: the session is over
	dbSvEstNudgeRecheck = 600.0   // seconds between two looks at a pending nudge
	dbSvEstNudgeGiveUp  = 86400.0 // seconds without activity after which a nudge is ignored
)

// dbSvEstNudgeAutoCompact reports whether row is a compact boundary the user did not ask
// for. A boundary without a trigger counts as automatic: it cannot show the user acted.
func dbSvEstNudgeAutoCompact(row pyx.Dict) bool {
	if pyx.DictGetOr(row, "type", nil) != "system" || pyx.DictGetOr(row, "subtype", nil) != "compact_boundary" {
		return false
	}
	meta, _ := pyx.DictGetOr(row, "compactMetadata", nil).(pyx.Dict)
	return meta == nil || pyx.DictGetOr(meta, "trigger", nil) != "manual"
}

// dbSvEstNudgeAbort is a failed database call: it ends the run (what is committed stays).
type dbSvEstNudgeAbort struct{ class string }

func dbSvEstNudgeRaise(class string) { panic(dbSvEstNudgeAbort{class}) }

// dbSvEstNudge carries one resolve run.
type dbSvEstNudge struct {
	c   *dbcore.Ctx
	now float64
}

type dbSvEstNudgeEvent struct {
	id      int64
	sid     any
	ts      any
	before  any
	tsEpoch float64
}

// dbSvEstNudgeFile is one transcript with its pending nudges, the newest first.
type dbSvEstNudgeFile struct {
	path   string // as opened
	events []*dbSvEstNudgeEvent
}

func (f *dbSvEstNudgeFile) firstStamp() float64 { return f.events[len(f.events)-1].tsEpoch }

type dbSvEstNudgeOutcome struct {
	status   string
	action   any
	requests []pyx.Dict
	viaNext  bool // followed by opening a new session
}

// dbSvEstNudgeResolve mirrors nudge_followthrough.resolve(facade, conn).
func dbSvEstNudgeResolve(c *dbcore.Ctx) {
	conn, err := store.ColConnectTrendsErr(c.TrendsDB)
	if err != nil {
		pyx.Fail("db_sv_est_nudge_conn") // the summary's own connection is open in Python
	}
	defer conn.Close()
	n := &dbSvEstNudge{c: c, now: dbcore.Epoch(c.Now())}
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
	if cls := codemap.DBClass(err); cls != "" {
		return cls
	}
	return platform.SsMisc2PyErrName(err)
}

func (n *dbSvEstNudge) run(conn *platform.SQLDB) {
	_, err := conn.Exec(store.TrendsNudgeEventsSQL)
	dbSvEstNudgeCheck(err)
	dbSvEstNudgeCheck(conn.Commit())
	n.addColumns(conn)
	n.revalidate(conn)
	files := n.pending(conn)
	since := map[string]float64{} // project directory -> its earliest pending nudge
	for _, f := range files {
		dir := strings.ToLower(filepath.Dir(f.path))
		if v, seen := since[dir]; !seen || f.firstStamp() < v {
			since[dir] = f.firstStamp()
		}
	}
	indexes := map[string]map[string]dbSvEstNudgeStart{}
	starts := func(dir string) map[string]dbSvEstNudgeStart {
		key := strings.ToLower(dir)
		if _, done := indexes[key]; !done {
			index, failures := n.projectIndex(dir, since[key]-300)
			for _, class := range failures {
				n.diag(class)
			}
			indexes[key] = index
		}
		return indexes[key]
	}
	for _, f := range files {
		n.mark(conn, f)
		var out []dbSvEstNudgeOutcome
		why := pyx.Why()
		if platform.CatchSkip(func() {
			if out, err = n.outcomes(f, starts); err == nil {
				n.book(conn, f, out)
			}
		}) != nil {
			pyx.SetWhy(why)
			_ = conn.Rollback() // this transcript's rows only
			err = errDbSvEstNudgeUnsure
		}
		if err != nil {
			n.diag(dbSvEstNudgeClass(err))
		}
	}
}

// addColumns adds the fork's own columns: rule (the rule a row was decided under) and checked
// (epoch of the last look at a pending row).
func (n *dbSvEstNudge) addColumns(conn *platform.SQLDB) {
	cols, err := conn.Query("SELECT name FROM pragma_table_info('nudge_events')")
	dbSvEstNudgeCheck(err)
	has := map[any]bool{}
	for _, c := range cols {
		has[c[0]] = true
	}
	for _, c := range [][2]string{{"rule", "INTEGER"}, {"checked", "REAL"}} {
		if !has[c[0]] {
			_, err = conn.Exec("ALTER TABLE nudge_events ADD COLUMN " + c[0] + " " + c[1])
			dbSvEstNudgeCheck(err)
			dbSvEstNudgeCheck(conn.Commit())
		}
	}
}

// pending returns the transcripts whose pending nudges are due for a look, the one with the
// newest nudge first.
func (n *dbSvEstNudge) pending(conn *platform.SQLDB) []*dbSvEstNudgeFile {
	// A mark in the future (the clock was set back) does not count.
	res, err := conn.Query("SELECT id,session_uuid,ts,context_tokens,transcript_path FROM nudge_events WHERE status='pending' AND savings_event_id IS NULL AND (checked IS NULL OR checked <= ? OR checked > ?)",
		n.now-dbSvEstNudgeRecheck, n.now)
	dbSvEstNudgeCheck(err)
	var files []*dbSvEstNudgeFile
	byPath := map[string]*dbSvEstNudgeFile{}
	for _, r := range res {
		id, isInt := r[0].(int64)
		path, isStr := r[4].(string)
		ep, ok := n.epoch(r[2])
		if !isInt || !isStr || path == "" || !ok {
			continue
		}
		path = keepwarm.DkModPathOf(path).Str
		f := byPath[strings.ToLower(path)]
		if f == nil {
			f = &dbSvEstNudgeFile{path: path}
			byPath[strings.ToLower(path)] = f
			files = append(files, f)
		}
		f.events = append(f.events, &dbSvEstNudgeEvent{id: id, sid: r[1], ts: r[2], before: r[3], tsEpoch: ep})
	}
	newer := func(a, b *dbSvEstNudgeEvent) bool {
		if a.tsEpoch != b.tsEpoch {
			return a.tsEpoch > b.tsEpoch
		}
		return a.id > b.id
	}
	for _, f := range files {
		sort.Slice(f.events, func(i, j int) bool { return newer(f.events[i], f.events[j]) })
	}
	sort.Slice(files, func(i, j int) bool { return newer(files[i].events[0], files[j].events[0]) })
	return files
}

func (n *dbSvEstNudge) mark(conn *platform.SQLDB, f *dbSvEstNudgeFile) {
	dbSvEstNudgeCheck(conn.Begin("BEGIN IMMEDIATE"))
	for _, e := range f.events {
		_, err := conn.Exec("UPDATE nudge_events SET checked=? WHERE id=? AND status='pending'", n.now, e.id)
		dbSvEstNudgeCheck(err)
	}
	dbSvEstNudgeCheck(conn.Commit())
}

// outcomes classifies the nudges of f, one outcome per event. starts gives the sessions of a
// project directory; it is called only when a nudge needs the next session.
func (n *dbSvEstNudge) outcomes(f *dbSvEstNudgeFile, starts func(dir string) map[string]dbSvEstNudgeStart) ([]dbSvEstNudgeOutcome, error) {
	rows, end, err := n.nudgedRows(f.path, f.firstStamp())
	gone := errors.Is(err, fs.ErrNotExist)
	if err != nil && !gone {
		return nil, err
	}
	out := make([]dbSvEstNudgeOutcome, len(f.events))
	for i, e := range f.events {
		o := dbSvEstNudgeOutcome{status: "pending"}
		last := e.tsEpoch // the session's last sign of life
		if !gone {
			o = n.classify(rows, e.ts, nil)
		}
		if end != nil {
			last = max(last, *end)
			if o.status == "pending" && n.now-*end >= dbSvEstNudgeEnded {
				if next := n.nextSession(strings.ToLower(f.path), e.tsEpoch, *end, starts(filepath.Dir(f.path))); next != "" {
					if nextRows, err := n.successorRows(next); err != nil {
						n.diag(dbSvEstNudgeClass(err))
					} else if len(nextRows) > 0 {
						o = n.classify(rows, e.ts, nextRows)
					}
				}
			}
		}
		if o.status == "pending" && n.now-last >= dbSvEstNudgeGiveUp {
			o.status = "ignored"
		}
		out[i] = o
	}
	return out, nil
}

// book writes the outcomes of one transcript in one transaction.
func (n *dbSvEstNudge) book(conn *platform.SQLDB, f *dbSvEstNudgeFile, outcomes []dbSvEstNudgeOutcome) {
	dbSvEstNudgeCheck(conn.Begin("BEGIN IMMEDIATE"))
	for i, e := range f.events {
		out := outcomes[i]
		if out.status == "pending" {
			continue
		}
		cur, err := conn.QueryRow("SELECT status,savings_event_id FROM nudge_events WHERE id=?", e.id)
		dbSvEstNudgeCheck(err)
		if cur == nil || cur[0] != "pending" || cur[1] != nil {
			continue
		}
		action := DbSvEstSQLArg(out.action)
		var eventID any
		if out.status == "followed" {
			// A new session answers one nudge, and an action is credited once.
			taken := "SELECT 1 FROM nudge_events WHERE status='followed' AND action_ts=?"
			args := []any{action}
			if !out.viaNext {
				taken, args = taken+" AND session_uuid=?", append(args, DbSvEstSQLArg(e.sid))
			}
			row, err := conn.QueryRow(taken+" LIMIT 1", args...)
			dbSvEstNudgeCheck(err)
			if row == nil {
				eventID = n.credit(conn, e, out)
			} else if out.viaNext {
				out.status, action = "ignored", nil
			}
		}
		_, err = conn.Exec("UPDATE nudge_events SET status=?,action_ts=?,savings_event_id=?,rule=? WHERE id=?",
			out.status, action, eventID, int64(dbSvEstNudgeRule), e.id)
		dbSvEstNudgeCheck(err)
	}
	dbSvEstNudgeCheck(conn.Commit())
}

// credit books the savings row of a followed nudge and returns its id, nil when the nudge
// saved nothing or an older compaction credit covers the action.
func (n *dbSvEstNudge) credit(conn *platform.SQLDB, e *dbSvEstNudgeEvent, out dbSvEstNudgeOutcome) any {
	ep, ok := n.epoch(out.action)
	before, isInt := dbcore.PricingIntStrict(e.before)
	if !ok || !isInt || len(out.requests) == 0 {
		return nil
	}
	delta := max(0, before-dbSvEstNudgeContext(out.requests[0]))
	cost, tokens := 0.0, int64(0)
	for _, m := range out.requests {
		if model, isStr := pyx.DictGetOr(m, "model", nil).(string); isStr && model != "" && dbcore.PricingIsPriced(n.c, model, "") {
			cost += dbcore.PricingModelCost(n.c, model, 0, 0, delta, 0, "", nil, nil, false)
			tokens += delta
		}
	}
	if cost <= 0 || n.oldCredit(conn, e.sid, ep) {
		return nil
	}
	_, err := conn.Exec("INSERT INTO savings_events(timestamp,event_type,tokens_saved,cost_saved_usd,session_id,session_uuid,detail,model,unjoinable) VALUES(?,?,?,?,?,?,?,?,?)",
		DbSvEstFromTimestampISO(ep, n.c.Loc), "nudge_followed", tokens, cost, DbSvEstSQLArg(e.sid),
		DbSvEstSQLArg(e.sid), "nudge_id="+pyx.I(e.id).Str(), nil, int64(0))
	dbSvEstNudgeCheck(err)
	row, err := conn.QueryRow("SELECT last_insert_rowid()")
	dbSvEstNudgeCheck(err)
	return row[0]
}

// revalidate checks once, under the current rule, every credit booked under an older one:
// a credit whose action was an automatic compaction is deleted and its nudge marked
// ignored. A credit whose transcript cannot be read is kept (nothing proves it wrong).
func (n *dbSvEstNudge) revalidate(conn *platform.SQLDB) {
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
		err := dbSvEstNudgeScan(keepwarm.DkModPathOf(path).Str, func(row pyx.Dict) bool {
			if ts, ok := pyx.DictGetOr(row, "timestamp", nil).(string); ok && dbSvEstNudgeAutoCompact(row) {
				stamps[ts] = true
			}
			return true
		})
		if err != nil {
			stamps = map[string]bool{}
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

var errDbSvEstNudgeUnsure = errors.New("a value this port cannot price or read")

// DbSvEstSQLArg is a decoded JSON value as sqlite3 binds it (a JSON number is an int or float).
func DbSvEstSQLArg(v any) any {
	if x, isNum := v.(json.Number); isNum {
		n, _ := pyx.NumOf(x)
		return n.Value()
	}
	return v
}

// oldCredit reports whether an existing compaction credit of the session lies within 120 s of
// the action: that credit takes precedence.
func (n *dbSvEstNudge) oldCredit(conn *platform.SQLDB, sid any, action float64) bool {
	arg := DbSvEstSQLArg(sid)
	for _, q := range []string{
		"SELECT timestamp FROM compression_events WHERE (session_uuid=? OR session_id=?) AND (feature LIKE '%compact%' OR feature IN ('quality_nudge','mod_clean','mod_clean_first')) AND verified=1",
		"SELECT timestamp FROM savings_events WHERE (session_uuid=? OR session_id=?) AND (event_type LIKE '%compact%' OR event_type IN ('quality_nudge','mod_clean','mod_clean_first')) AND event_type != 'mod_compaction_cost'",
	} {
		rows, err := conn.Query(q, arg, arg)
		dbSvEstNudgeCheck(err)
		for _, r := range rows {
			if t, ok := n.epoch(r[0]); ok && math.Abs(t-action) <= 120 {
				return true
			}
		}
	}
	return false
}

// ---- time ----------------------------------------------------------------------------------

// epoch reads an ISO timestamp; ok=false for anything else.
func (n *dbSvEstNudge) epoch(v any) (float64, bool) {
	s, isStr := v.(string)
	if !isStr {
		return 0, false
	}
	ep, st := quality.IsoEpoch(n.c.Env, strings.ReplaceAll(s, "Z", "+00:00"), false)
	return ep, st == quality.PtQISOOK
}

// DbSvEstFromTimestampISO is datetime.fromtimestamp(ep).isoformat() in loc (microseconds
// rounded half-even, as _PyTime_ObjectToTimeval does).
func DbSvEstFromTimestampISO(ep float64, loc *time.Location) string {
	if ep != ep || math.IsInf(ep, 0) || math.Abs(ep) > 1e14 {
		pyx.Fail("db_sv_est_nudge_fromtimestamp_range")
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
	return dbcore.ISOFormat(time.Unix(int64(intpart), int64(us)*1000), loc)
}

// ---- transcripts ---------------------------------------------------------------------------

// dbSvEstNudgeScan reads the transcript at path line by line and calls yield with each main
// session row reduced to the fields used here, until yield returns false. A line that is not
// a JSON object in valid UTF-8 is skipped.
func dbSvEstNudgeScan(path string, yield func(row pyx.Dict) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	var p fastjson.Parser
	var long []byte
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			long = append(long[:0], line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				long = append(long, line...)
			}
			line = long
		}
		if err != nil && err != io.EOF {
			return err
		}
		if utf8.Valid(line) {
			if v, perr := p.ParseBytes(line); perr == nil && v.Type() == fastjson.TypeObject {
				if row, main := dbSvEstNudgeRow(v); main && !yield(row) {
					return nil
				}
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// dbSvEstNudgeRow copies the fields classify, the requests and the time filters look at out
// of the parser; main=false for a sidechain row.
func dbSvEstNudgeRow(v *fastjson.Value) (row pyx.Dict, main bool) {
	pick := func(from *fastjson.Value, keys ...string) pyx.Dict {
		var d pyx.Dict
		for _, k := range keys {
			if item := from.Get(k); item != nil {
				if val, ok := pyx.JSONFromFast(item, 0); ok {
					d = append(d, pyx.DictItem{K: k, V: val})
				}
			}
		}
		return d
	}
	if pyx.PtQTruthy(pyx.DictGetOr(pick(v, "isSidechain"), "isSidechain", nil)) {
		return nil, false
	}
	row = pick(v, "type", "subtype", "timestamp", "uuid")
	if meta := v.Get("compactMetadata"); meta != nil && meta.Type() == fastjson.TypeObject {
		row = append(row, pyx.DictItem{K: "compactMetadata", V: pick(meta, "trigger")})
	}
	if m := v.Get("message"); m != nil && m.Type() == fastjson.TypeObject {
		message := pick(m, "id", "model")
		if u := m.Get("usage"); u != nil && u.Type() == fastjson.TypeObject {
			message = append(message, pyx.DictItem{K: "usage",
				V: pick(u, "input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")})
		}
		if c := m.Get("content"); c != nil && c.Type() == fastjson.TypeString && pyx.StripSpace(string(c.GetStringBytes())) == "/clear" {
			message = append(message, pyx.DictItem{K: "content", V: "/clear"})
		}
		row = append(row, pyx.DictItem{K: "message", V: message})
	}
	return row, true
}

// nudgedRows returns the rows from stamp on plus the newest row, and the session's last
// timestamp (nil when no row has one).
func (n *dbSvEstNudge) nudgedRows(path string, stamp float64) (kept []pyx.Dict, end *float64, err error) {
	var newest pyx.Dict
	err = dbSvEstNudgeScan(path, func(row pyx.Dict) bool {
		ts, ok := n.epoch(pyx.DictGetOr(row, "timestamp", nil))
		if !ok {
			return true
		}
		if end == nil || ts > *end {
			end, newest = &ts, row
		}
		if ts >= stamp {
			kept = append(kept, row)
		}
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	if end != nil && *end < stamp {
		kept = append(kept, newest)
	}
	return kept, end, nil
}

// successorRows returns the rows of a new session up to its last credited request. Rows
// without a readable timestamp (the header lines Claude Code writes first) are left out: the
// first row dates the action.
func (n *dbSvEstNudge) successorRows(path string) ([]pyx.Dict, error) {
	var rows []pyx.Dict
	r := &dbSvEstNudgeReq{seen: map[string]bool{}}
	err := dbSvEstNudgeScan(path, func(row pyx.Dict) bool {
		if _, ok := n.epoch(pyx.DictGetOr(row, "timestamp", nil)); !ok {
			return true
		}
		rows = append(rows, row)
		r.add(row)
		return len(r.out) < dbSvEstNudgeMaxRequests
	})
	return rows, err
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

// start is the first timestamp of a main session row; it reads no further.
func (n *dbSvEstNudge) start(path string) (first *float64, err error) {
	err = dbSvEstNudgeScan(path, func(row pyx.Dict) bool {
		if ts, ok := n.epoch(pyx.DictGetOr(row, "timestamp", nil)); ok {
			first = &ts
		}
		return first == nil
	})
	return first, err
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
func dbSvEstNudgeContext(message pyx.Dict) int64 {
	u := pyx.DictGetOr(message, "usage", nil)
	if !pyx.PtQTruthy(u) {
		return 0
	}
	usage, isObj := u.(pyx.Dict)
	if !isObj {
		return 0 // .get: AttributeError
	}
	var sum int64
	for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		v := pyx.DictGetOr(usage, k, nil)
		if !pyx.PtQTruthy(v) {
			continue
		}
		if num, isNum := pyx.NumOf(v); isNum && num.IsF && (num.F != num.F || math.IsInf(num.F, 0)) {
			return 0 // ValueError / OverflowError
		}
		i, ok := dbcore.PricingIntStrict(v)
		if !ok {
			return 0
		}
		sum += i
	}
	return sum
}

// dbSvEstNudgeIdent is _ident(row, message): ok=false for _MISSING (unhashable).
func dbSvEstNudgeIdent(row, message pyx.Dict) (string, bool) {
	v := pyx.DictGetOr(message, "id", nil)
	if !pyx.PtQTruthy(v) {
		v = pyx.DictGetOr(row, "uuid", nil)
	}
	switch v.(type) {
	case []any, pyx.Dict:
		return "", false
	}
	return keepwarm.DbCacheHashKey(v), true
}

func dbSvEstNudgeMessage(row pyx.Dict) (pyx.Dict, bool) {
	m, ok := pyx.DictGetOr(row, "message", nil).(pyx.Dict)
	return m, ok
}

// dbSvEstNudgeReq is _requests(rows) built one row at a time.
type dbSvEstNudgeReq struct {
	seen map[string]bool
	out  []pyx.Dict
}

func (r *dbSvEstNudgeReq) add(row pyx.Dict) {
	if len(r.out) >= dbSvEstNudgeMaxRequests || pyx.DictGetOr(row, "type", nil) != "assistant" {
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
func (n *dbSvEstNudge) classify(rows []pyx.Dict, emitted any, newRows []pyx.Dict) dbSvEstNudgeOutcome {
	stamp, ok := n.epoch(emitted)
	if !ok {
		return dbSvEstNudgeOutcome{status: "pending"}
	}
	replies := 0
	var action any
	haveAction := false
	var following []pyx.Dict
	seen := map[string]bool{}
	for _, row := range rows {
		ts, ok := n.epoch(pyx.DictGetOr(row, "timestamp", nil))
		if !ok || ts < stamp {
			continue
		}
		typ := pyx.DictGetOr(row, "type", nil)
		boundary := typ == "system" && pyx.DictGetOr(row, "subtype", nil) == "compact_boundary"
		if !haveAction {
			if boundary {
				if dbSvEstNudgeAutoCompact(row) {
					return dbSvEstNudgeOutcome{status: "ignored"} // Claude Code compacted on its own
				}
				action, haveAction = pyx.DictGetOr(row, "timestamp", nil), true
				continue
			}
			message, hasMsg := dbSvEstNudgeMessage(row)
			if typ == "user" && hasMsg {
				if s, isStr := pyx.DictGetOr(message, "content", nil).(string); isStr && pyx.StripSpace(s) == "/clear" {
					action, haveAction = pyx.DictGetOr(row, "timestamp", nil), true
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
		return dbSvEstNudgeOutcome{status: "followed", action: action, requests: following}
	}
	if len(newRows) > 0 {
		end := 0.0 // max((_epoch(ts) or 0 for r in rows), default=0)
		for i, r := range rows {
			ts, ok := n.epoch(pyx.DictGetOr(r, "timestamp", nil))
			if !ok {
				ts = 0
			}
			if i == 0 || ts > end {
				end = ts
			}
		}
		start := math.Inf(1)
		for _, r := range newRows {
			ts, ok := n.epoch(pyx.DictGetOr(r, "timestamp", nil))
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
		return dbSvEstNudgeOutcome{status: "followed", action: pyx.DictGetOr(newRows[0], "timestamp", nil), requests: req.out, viaNext: true}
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
