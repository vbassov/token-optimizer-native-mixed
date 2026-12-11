package quality

// pt_quality_recovery.go: the compaction-recovery panel of the quality score,
// ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py:
// _session_recovery_db_events (985-1026, a read-only trends.db query),
// _assess_compaction_recovery (1029-1102), _recovery_panel_detail
// (1105-1132) and _recovery_boundary_eval (345-385), plus
// trends._extract_session_uuid, cache_policy._keepwarm_iso_to_epoch and
// quality_continuity.continuity.
//
// The boundary dicts (quality_data["compaction_events"]) are pyx.JsonObj values
// built by the transcript parser (slice B2). _assess_compaction_recovery
// writes into them, as Python does (db_restore_deltas, restore_db, db_loops,
// restore_evidence, status, score, flags), so the caller's PtQualityData sees
// the same dicts Python's quality_data holds afterwards.

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- timestamps ----------------------------------------------------------------------

const (
	PtQISOOK = iota
	PtQISOInvalid
	PtQISOUnsure
)

func ptQDigits(s string, i, n int) (int, bool) {
	if i+n > len(s) {
		return 0, false
	}
	v := 0
	for k := i; k < i+n; k++ {
		c := s[k]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// IsoEpoch is datetime.fromisoformat(s).timestamp() under CPython 3.11+ for
// "YYYY-MM-DD[T ]HH:MM:SS[.f{1,6}][Z|+HH:MM|-HH:MM]" (Z only when allowZ):
// PtQISOInvalid where Python certainly raises ValueError, PtQISOUnsure for
// every other shape. A naive value is local time, converted as the C runtime
// does it (TZ and DST gaps included).
func IsoEpoch(e *platform.Env, s string, allowZ bool) (float64, int) {
	p, st := IsoFixedParse(s, allowZ)
	if st != PtQISOOK {
		return 0, st
	}
	if p.Aware {
		return p.Epoch()
	}
	if p.wall.Year() < 1971 || p.wall.Year() > 3000 {
		return 0, PtQISOUnsure // the Windows C runtime raises there
	}
	tz, set := e.Getenv("TZ")
	// datetime.timestamp() of a naive value: (seconds - EPOCH) + us / 1e6.
	return float64(float64(platform.MtNaiveEpoch(p.wall.Unix(), tz, set)) + float64(p.frac)/1e6), PtQISOOK
}

// isoFixed is a parsed "YYYY-MM-DD[T ]HH:MM:SS[.f{1,6}][Z|+HH:MM|-HH:MM]".
type isoFixed struct {
	wall  time.Time // the wall time, read as UTC
	frac  int       // microseconds
	off   int       // UTC offset in seconds when aware
	Aware bool
}

// epoch is the aware value's timestamp(); PtQISOUnsure past float precision.
func (p isoFixed) Epoch() (float64, int) {
	us := p.wall.Unix()*1_000_000 + int64(p.frac) - int64(p.off)*1_000_000
	if us >= pyx.ExactInt || us <= -pyx.ExactInt {
		return 0, PtQISOUnsure
	}
	return float64(us) / 1e6, PtQISOOK
}

// IsoFixedParse is datetime.fromisoformat (CPython 3.11+) for the fixed shape
// isoFixed describes (Z only when allowZ): PtQISOInvalid where Python
// certainly raises ValueError, PtQISOUnsure for every other shape. aware is
// set whenever the shape got that far, invalid dates included.
func IsoFixedParse(s string, allowZ bool) (isoFixed, int) {
	if len(s) < 19 || s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != ' ') || s[13] != ':' || s[16] != ':' {
		return isoFixed{}, PtQISOUnsure
	}
	var f [6]int
	for k, pos := range []int{0, 5, 8, 11, 14, 17} {
		n := 2
		if k == 0 {
			n = 4
		}
		v, ok := ptQDigits(s, pos, n)
		if !ok {
			return isoFixed{}, PtQISOUnsure
		}
		f[k] = v
	}
	y, mo, d, h, mi, sec := f[0], f[1], f[2], f[3], f[4], f[5]
	i := 19
	var p isoFixed
	if i < len(s) && s[i] == '.' {
		n := 0
		for i+1+n < len(s) && s[i+1+n] >= '0' && s[i+1+n] <= '9' {
			n++
		}
		if n < 1 || n > 6 {
			return isoFixed{}, PtQISOUnsure
		}
		p.frac, _ = ptQDigits(s, i+1, n)
		for range 6 - n {
			p.frac *= 10
		}
		i += 1 + n
	}
	rest := s[i:]
	p.Aware = true
	switch {
	case rest == "":
		p.Aware = false
	case rest == "Z" && allowZ:
	case len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':':
		hh, ok1 := ptQDigits(rest, 1, 2)
		mm, ok2 := ptQDigits(rest, 4, 2)
		if !ok1 || !ok2 || hh > 23 || mm > 59 {
			return isoFixed{Aware: true}, PtQISOUnsure
		}
		p.off = hh*3600 + mm*60
		if rest[0] == '-' {
			p.off = -p.off
		}
	default:
		return isoFixed{}, PtQISOUnsure
	}
	if h > 23 || mi > 59 || sec > 59 {
		return isoFixed{Aware: p.Aware}, PtQISOUnsure
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || d > 31 {
		return isoFixed{Aware: p.Aware}, PtQISOInvalid
	}
	p.wall = time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if p.wall.Day() != d {
		return isoFixed{Aware: p.Aware}, PtQISOInvalid // e.g. Feb 30: "day is out of range for month"
	}
	return p, PtQISOOK
}

// ---- trends.db --------------------------------------------------------------------------

const ptQRecoverySQL = "SELECT timestamp, kind FROM (" +
	"  SELECT timestamp, event_type AS kind FROM savings_events" +
	"   WHERE session_uuid = ? AND event_type IN" +
	"     ('checkpoint_restore','loop_detection','tool_archive_reexpand')" +
	"  UNION ALL" +
	"  SELECT timestamp, feature AS kind FROM compression_events" +
	"   WHERE session_uuid = ? AND feature IN" +
	"     ('checkpoint_restore','loop_detection','tool_archive_reexpand')" +
	") ORDER BY timestamp DESC LIMIT 2000"

type ptQDBEvent struct {
	kind string
	ts   pyx.Num
}

// sessionRecoveryDBEvents is _session_recovery_db_events(sid, since).
// Python returns [] on any exception; so does this port.
func sessionRecoveryDBEvents(e *platform.Env, sid string, since *pyx.Num) []ptQDBEvent {
	uuid := pyx.PtExtractSessionUUID(sid)
	if uuid == "" {
		return nil
	}
	path, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("TRENDS_DB not resolved")
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second) // a plain path, no URI escaping needed
	if !ok {
		return nil // missing or not openable
	}
	defer db.Close()
	rows, err := db.Query(ptQRecoverySQL, uuid, uuid)
	if err != nil {
		return nil
	}
	for _, row := range rows {
		for _, v := range row {
			if s, isStr := v.(string); isStr && !utf8.ValidString(s) {
				return nil // fetchall() raises: "Could not decode to UTF-8 column"
			}
		}
	}
	var out []ptQDBEvent
	for _, row := range rows {
		var epoch float64
		switch ts := row[0].(type) {
		case nil:
			continue // _keepwarm_iso_to_epoch(None) and fromisoformat("None") both fail
		case string:
			if ts == "" {
				continue
			}
			v, st := IsoEpoch(e, strings.ReplaceAll(ts, "Z", "+00:00"), false)
			if st == PtQISOInvalid {
				v, st = IsoEpoch(e, ts, true)
				if st == PtQISOInvalid {
					continue
				}
			}
			if st == PtQISOUnsure {
				pyx.PtQFail("trends.db timestamp shape")
			}
			epoch = v
		default:
			pyx.PtQFail("non-text trends.db timestamp")
		}
		if since != nil && pyx.LT(pyx.Fl(epoch), pyx.SubN(*since, pyx.I(900))) {
			continue
		}
		kind, _ := row[1].(string) // only the two kinds below are read
		out = append(out, ptQDBEvent{kind: kind, ts: pyx.Fl(epoch)})
	}
	return out
}

// ---- recovery panel ----------------------------------------------------------------------

type ptQRecovery struct {
	status   any // None or str
	score    any // always None (shadow-only thresholds)
	evidence []any
	coverage pyx.JsonObj
}

// ptQMust is d[key] (a KeyError crashes the scorer: hand off).
func ptQMust(o pyx.JsonObj, key string) any {
	v, ok := pyx.JsonObjGet(o, key)
	if !ok {
		pyx.PtQFail("KeyError in a recovery dict")
	}
	return v
}

// ptQIntOf is int(v) for a truthy value of a boundary dict.
func ptQIntOf(v any) int64 {
	switch x := v.(type) {
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !valid || !sure {
			pyx.PtQFail("int() of a str in a recovery dict")
		}
		return n
	}
	n := pyx.PtQMustNum(v)
	if n.IsF {
		if math.IsInf(n.F, 0) || math.IsNaN(n.F) {
			pyx.PtQFail("int() of a non-finite float")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

// ptQDict is isinstance(v, dict) for a nested boundary value.
func ptQDict(v any) (pyx.JsonObj, bool) {
	switch x := v.(type) {
	case pyx.JsonObj:
		return x, true
	case map[string]any:
		pyx.PtQFail("unordered dict in a recovery value")
	}
	return nil, false
}

// ptRecoveryBoundaryEval is _recovery_boundary_eval(boundary).
func ptRecoveryBoundaryEval(b pyx.JsonObj) (string, any, []any) {
	pre, preOK := ptQDict(pyx.PtQGet(b, "pre", nil))
	post, postOK := ptQDict(pyx.PtQGet(b, "post", nil))
	if !pyx.PtQTruthy(pyx.PtQGet(b, "eligible", nil)) || !preOK || !postOK {
		return "unmeasurable", nil, []any{}
	}
	num := func(o pyx.JsonObj, k string) pyx.Num { return pyx.PtQMustNum(ptQMust(o, k)) }
	flags := []any{}
	postRAE := num(post, "repeat_after_error")
	if pyx.GE(postRAE, pyx.I(2)) {
		flags = append(flags, "repeated_failed_action")
	}
	postRUE, preRUE := num(post, "rereads_unchanged"), num(pre, "rereads_unchanged")
	if pyx.GE(postRUE, pyx.I(3)) && pyx.GT(postRUE, preRUE) {
		flags = append(flags, "unchanged_artifact_rereads")
	}
	postCalls := ptQMust(post, "calls")
	if pyx.PtQTruthy(postCalls) && pyx.PtQTruthy(ptQMust(pre, "calls")) {
		preErrors := pyx.SubN(num(pre, "errors"), pyx.PtQMustNum(pyx.PtQGet(pre, "test_errors_with_edits", int64(0))))
		postErrors := pyx.SubN(num(post, "errors"), pyx.PtQMustNum(pyx.PtQGet(post, "test_errors_with_edits", int64(0))))
		errDelta := pyx.SubN(pyx.DivN(postErrors, pyx.PtQMustNum(postCalls)), pyx.DivN(preErrors, num(pre, "calls")))
		if pyx.GE(postErrors, pyx.I(3)) && pyx.GE(errDelta, pyx.Fl(0.10)) {
			flags = append(flags, "error_rate_increase")
		}
	}
	var dbLoops int64
	if v := pyx.PtQGet(b, "db_loops", nil); pyx.PtQTruthy(v) {
		dbLoops = ptQIntOf(v)
	}
	loops := pyx.AddN(num(post, "loop_notices"), pyx.I(dbLoops))
	if pyx.GE(loops, pyx.I(1)) {
		flags = append(flags, "loop_events")
	}
	re, _ := pyx.PtQGet(b, "restore_evidence", nil).(string)
	restoreGap := re == "none" && pyx.PtQTruthy(pyx.PtQGet(b, "capture_notice", nil))
	if restoreGap {
		flags = append(flags, "restore_not_delivered")
	}
	status := "no_concerning_signal_observed"
	if len(flags) > 0 {
		status = "needs_attention"
	}
	score := pyx.I(100)
	score = pyx.SubN(score, pyx.MinN(pyx.I(36), pyx.MulN(postRAE, pyx.I(12))))
	score = pyx.SubN(score, pyx.MinN(pyx.I(20), pyx.MulN(pyx.MaxN(pyx.I(0), pyx.SubN(postRUE, preRUE)), pyx.I(4))))
	score = pyx.SubN(score, pyx.MinN(pyx.I(24), pyx.MulN(pyx.MaxN(pyx.I(0), pyx.SubN(num(post, "errors"), num(pre, "errors"))), pyx.I(8))))
	score = pyx.SubN(score, pyx.MinN(pyx.I(30), pyx.MulN(loops, pyx.I(15))))
	if restoreGap {
		score = pyx.SubN(score, pyx.I(15))
	}
	return status, max(int64(0), pyx.Round0(score)), flags
}

// assessCompactionRecovery is _assess_compaction_recovery(quality_data,
// session_id). It writes into qd.CompactionEvents like Python does.
func assessCompactionRecovery(e *platform.Env, qd *PtQualityData, sessionID string) ptQRecovery {
	coverage := pyx.JsonObj{
		{K: "errors", V: true}, {K: "rereads", V: true}, {K: "repeats", V: true},
		{K: "loops_transcript", V: true}, {K: "loops_db", V: false}, {K: "restore_db", V: false},
		{K: "corrections", V: false}, {K: "state_sections", V: "not_applicable_v1"},
	}
	if qd.Compactions <= 0 {
		return ptQRecovery{status: nil, evidence: []any{}, coverage: coverage}
	}
	events := qd.CompactionEvents
	if len(events) == 0 {
		return ptQRecovery{status: "observing", evidence: []any{}, coverage: coverage}
	}
	set := func(i int, k string, v any) { events[i] = JsonObjSet(events[i], k, v) }
	tsEpoch := func(i int) *pyx.Num {
		v := pyx.PtQGet(events[i], "ts_epoch", nil)
		if v == nil {
			return nil
		}
		n := pyx.PtQMustNum(v)
		return &n
	}

	var since *pyx.Num
	for i := range events {
		if n := tsEpoch(i); n != nil && (since == nil || pyx.LT(*n, *since)) {
			since = n
		}
	}
	var dbEvents []ptQDBEvent
	if sessionID != "" {
		dbEvents = sessionRecoveryDBEvents(e, sessionID, since)
	}
	if len(dbEvents) > 0 {
		coverage = JsonObjSet(coverage, "loops_db", true)
		coverage = JsonObjSet(coverage, "restore_db", true)
	}
	var loops []ptQDBEvent
	for _, ev := range dbEvents {
		if ev.kind == "loop_detection" {
			loops = append(loops, ev)
		}
	}
	// Each restore event belongs to the nearest boundary within -120/+300s.
	for _, ev := range dbEvents {
		if ev.kind != "checkpoint_restore" {
			continue
		}
		best := -1
		var bestD pyx.Num
		for i := range events {
			bt := tsEpoch(i)
			if bt == nil {
				continue
			}
			d := pyx.SubN(ev.ts, *bt)
			if pyx.LE(pyx.I(-120), d) && pyx.LE(d, pyx.I(300)) && (best < 0 || pyx.LT(pyx.AbsN(d), pyx.AbsN(bestD))) {
				best, bestD = i, d
			}
		}
		if best >= 0 {
			deltas, has := pyx.JsonObjGet(events[best], "db_restore_deltas")
			if !has {
				deltas = []any{}
			}
			list, isList := deltas.([]any)
			if !isList {
				pyx.PtQFail("db_restore_deltas is not a list")
			}
			set(best, "db_restore_deltas", append(list, pyx.RoundN(bestD, 1).Value()))
			set(best, "restore_db", true)
		}
	}
	for i := range events {
		start := tsEpoch(i)
		var end *pyx.Num
		if v := pyx.PtQGet(events[i], "end_epoch", nil); v != nil {
			n := pyx.PtQMustNum(v)
			end = &n
		}
		var dbLoops int64
		if start != nil && end != nil {
			for _, l := range loops {
				if pyx.LE(*start, l.ts) && pyx.LE(l.ts, *end) {
					dbLoops++
				}
			}
		}
		set(i, "db_loops", dbLoops)
		rt := pyx.PtQTruthy(pyx.PtQGet(events[i], "restore_transcript", nil))
		rd := pyx.PtQTruthy(pyx.PtQGet(events[i], "restore_db", nil))
		re := "none"
		switch {
		case rt && rd:
			re = "both"
		case rt:
			re = "transcript"
		case rd:
			re = "db"
		}
		set(i, "restore_evidence", re)
		status, score, flags := ptRecoveryBoundaryEval(events[i])
		set(i, "status", status)
		set(i, "score", score)
		set(i, "flags", flags)
	}
	// The latest boundary with an unfinished window is still being observed.
	last := len(events) - 1
	if st, _ := pyx.PtQGet(events[last], "status", nil).(string); st == "unmeasurable" &&
		pyx.PtQTruthy(pyx.PtQGet(events[last], "window_data", true)) {
		var psc int64
		if v := pyx.PtQGet(events[last], "post_seg_calls", nil); pyx.PtQTruthy(v) {
			psc = ptQIntOf(v)
		}
		if psc < 10 {
			set(last, "status", "observing")
			set(last, "score", nil)
		}
	}
	evidence := []any{}
	for _, b := range events[pyx.SliceTailStart(len(events), 40):] {
		c := make(pyx.JsonObj, 0, len(b))
		for _, kv := range b {
			if kv.K != "pre_tail" && kv.K != "post_calls" {
				c = append(c, kv)
			}
		}
		evidence = append(evidence, c)
	}
	return ptQRecovery{status: "observing", evidence: evidence, coverage: coverage}
}

// ptRecoveryPanelDetail is _recovery_panel_detail(compactions, recovery).
func ptRecoveryPanelDetail(compactions int64, rec ptQRecovery) string {
	if compactions <= 0 {
		return "No compactions"
	}
	status := "unknown"
	if s, ok := rec.status.(string); ok && s != "" {
		status = s
	}
	latest := pyx.JsonObj{}
	if len(rec.evidence) > 0 {
		l, ok := ptQDict(rec.evidence[len(rec.evidence)-1])
		if !ok {
			pyx.PtQFail("evidence entry is not a dict")
		}
		latest = l
	}
	post := pyx.JsonObj{}
	if v := pyx.PtQGet(latest, "post", nil); pyx.PtQTruthy(v) {
		p, ok := ptQDict(v)
		if !ok {
			pyx.PtQFail(".get on a non-dict post window")
		}
		post = p
	}
	label := "restore unknown"
	switch r := pyx.PtQGet(latest, "restore_evidence", "none").(type) {
	case string:
		switch r {
		case "transcript", "both":
			label = "restore delivered"
		case "db":
			label = "restore recorded"
		case "none":
			label = "no restore observed"
		}
	case []any, pyx.JsonObj, map[string]any:
		pyx.PtQFail("unhashable restore_evidence")
	}
	parts := []string{strconv.FormatInt(compactions, 10) + " compaction(s)", label}
	if pyx.PtQTruthy(pyx.PtQGet(post, "calls", nil)) {
		parts = append(parts, pyx.PtQStr(ptQMust(post, "calls"))+" calls observed",
			pyx.PtQStr(ptQMust(post, "errors"))+" tool error(s)")
		if pyx.PtQTruthy(pyx.PtQGet(post, "repeat_after_error", nil)) {
			parts = append(parts, "repeated failed action")
		} else {
			parts = append(parts, "no repeated failed action")
		}
	}
	switch status {
	case "no_concerning_signal_observed":
		status = "no concerning signal observed"
	case "needs_attention":
		status = "needs attention"
	}
	return strings.Join(append(parts, status), "; ")
}

// ---- continuity (quality_continuity.py) ------------------------------------------------------

// ptContinuity is quality_continuity.continuity(count, events): the
// multiplier FLOOR + (1 - FLOOR) * RHO ** effective and effective.
func ptContinuity(count int64, events []any) (float64, float64) {
	if count < 0 {
		count = 0
	}
	var dicts []pyx.JsonObj
	for _, ev := range events {
		if d, ok := ptQDict(ev); ok {
			dicts = append(dicts, d)
		}
	}
	if int64(len(dicts)) > count {
		dicts = dicts[:count]
	}
	effective := pyx.Fl(pyx.I(count - int64(len(dicts))).Float())
	for _, ev := range dicts {
		size := pyx.Fl(1.0)
		pre, preNum := pyx.PtQNumOf(pyx.PtQGet(ev, "pre_tokens", nil))
		post, postNum := pyx.PtQNumOf(pyx.PtQGet(ev, "post_tokens", nil))
		if preNum && postNum {
			size = pyx.MaxN(pyx.Fl(.25), pyx.MinN(pyx.Fl(1.), pyx.DivN(pyx.SubN(pre, post), pyx.Fl(150000.))))
		}
		re, _ := pyx.PtQGet(ev, "restore_evidence", nil).(string)
		restored := re == "both" || re == "transcript" || re == "db"
		status, _ := pyx.PtQGet(ev, "status", nil).(string)
		var evidence float64
		switch {
		case status == "needs_attention" || (pyx.PtQTruthy(pyx.PtQGet(ev, "capture_notice", nil)) && re == "none"):
			evidence = 1.5
		case status == "no_concerning_signal_observed":
			evidence = .75
			if restored {
				evidence = .5
			}
		default:
			evidence = 1.
			if restored {
				evidence = .75
			}
		}
		effective = pyx.AddN(effective, pyx.MulN(size, pyx.Fl(evidence)))
	}
	if effective.F > 6000 {
		pyx.PtQFail("continuity exponent beyond the normal float range")
	}
	floor, rho := 0.45, 0.90
	mult := pyx.AddN(pyx.Fl(floor), pyx.MulN(pyx.SubN(pyx.I(1), pyx.Fl(floor)), pyx.Fl(pyx.PtPyPow(rho, effective.F))))
	return mult.F, effective.F
}
