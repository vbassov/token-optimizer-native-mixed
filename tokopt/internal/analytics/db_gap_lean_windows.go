//go:build windows

package analytics

// db_gap_lean_windows.go: the savings summary's resume_lean_verified line,
// lean_resume_carry.verified_summary(days, since) (db_sv_core_extra_windows.go), with
// lean_resume_receivers.resolved(conn) (the receivers collect proved, held back while a
// transcript that could hold a second delivery is unsearched). The scoring is in
// db_gap_lean_score_windows.go.
//
// Python keeps three caches next to trends.db (compaction_sizes.json, lean_resume_scores.json,
// lean_resume_scans.json; the last two only when TOKEN_OPTIMIZER_NATIVE_INDEX and
// TOKEN_OPTIMIZER_LEAN_SCORE_CACHE are not "0"). Each holds what this port computes from the
// transcripts again, keyed by their size and mtime: the port neither reads nor writes them.
//
// A Python exception that verified_summary lets escape makes the savings summary's
// `except Exception` store None: that is a nil result here. A value this port cannot judge
// hands off (pyx.PtQFail "db_gap_lean_*").

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbGapLeanRaise is a Python exception inside verified_summary.
type DbGapLeanRaise struct{ what string }

func dbGapLeanThrow(what string) { panic(DbGapLeanRaise{what}) }

const dbGapLeanMargin = 86400 + 180 // lean_resume_receivers._MARGIN_S

// DbGapLean holds what one build has read: transcript paths per session and per-file scans.
type DbGapLean struct {
	C       *dbcore.DbCtx `json:"-"`
	paths   map[string]string
	scans   map[string]dbGapLeanScanned
	history map[string][]dbGapLeanComp
}

// dbGapLeanVerified mirrors verified_summary(days=days, since=since); nil when it raises.
func dbGapLeanVerified(c *dbcore.DbCtx, days int64, since string) any {
	cutoff := since
	if cutoff == "" {
		d := days
		if d == 0 {
			d = 30
		}
		cutoff = DbSvCoreCutoffISO(c, d)
	}
	g := DbGapLeanState(c)
	return c.Memo("db_gap_lean.verified|"+cutoff, func() any { return g.verified(cutoff) })
}

// DbGapLeanState is what this build has read of the transcripts (shared with
// lean_resume_carry.summary, dsh_lean_carry_windows.go).
func DbGapLeanState(c *dbcore.DbCtx) *DbGapLean {
	return c.Memo("db_gap_lean.state", func() any {
		return &DbGapLean{C: c, paths: map[string]string{}, scans: map[string]dbGapLeanScanned{},
			history: map[string][]dbGapLeanComp{}}
	}).(*DbGapLean)
}

// dbGapLeanTry runs fn as verified_summary's `except Exception`: true when an
// exception escaped it. A store.ColFail of the reused collect code hands off.
func dbGapLeanTry(fn func()) bool {
	exc, raised := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case DbGapLeanRaise, dbcore.DbSvCoreRaise, store.ColDBError, collect.ColTBExc, store.ColHandoff:
			return true
		}
		return false
	})
	if h, isHandoff := exc.(store.ColHandoff); isHandoff {
		pyx.PtQFail("db_gap_lean_" + dbcore.ColReasonSlug(h.Why))
	}
	return raised
}

func (g *DbGapLean) verified(cutoff string) (res any) {
	if dbGapLeanTry(func() { res = g.verifiedRun(cutoff) }) {
		return nil
	}
	return res
}

func (g *DbGapLean) verifiedRun(cutoff string) any {
	links := g.resolved()
	db := dbSvCoreDB(g.C)
	rows, err := db.Query("SELECT id, timestamp, tokens_saved, cost_saved_usd, session_id, "+
		"session_uuid, model, detail FROM savings_events "+
		"WHERE event_type = ? AND timestamp >= ? ORDER BY timestamp", "resume_lean", cutoff)
	if err != nil {
		dbGapLeanThrow("sqlite3.Error")
	}
	var events, tokens int64
	cost := 0.0
	var comps []dbGapLeanComp
	haveComps := false
	for _, r := range rows {
		row := DbGapLeanRow{Id: r[0], Ts: r[1], Tokens: r[2], SessionID: r[4], SessionUUID: r[5], Model: r[6], Detail: r[7]}
		for _, v := range r {
			if _, isBlob := v.([]byte); isBlob {
				pyx.PtQFail("db_gap_lean_blob_column")
			}
		}
		if !haveComps {
			ev, ok := g.EventDT(row.Ts)
			comps, haveComps = g.userHistory(ev, ok), true
		}
		detail := dbGapLeanDetail(row.Detail)
		if !strings.Contains(detail, "receiver=") {
			id, isInt := row.Id.(int64)
			receiver, linked := links[id]
			if !isInt || !linked || receiver == "" {
				continue
			}
			row.Detail = detail + " receiver=" + receiver
		}
		s := g.memoScore(row, comps)
		if !s.eligible {
			continue
		}
		events++
		saved := DbGapLeanInt(row.Tokens)
		tokens = quality.PtQAddInt(tokens, quality.PtQAddInt(max(0, saved), s.carryTokens))
		cost = float64(cost + float64(s.oneshot+s.carryCost))
	}
	return pyx.JsonObj{{K: "events", V: events}, {K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: pyx.RoundN(pyx.Fl(cost), 6).F}, {K: "evidence", V: "estimated"}}
}

// DbGapLeanRow is one savings_events row of _events().
type DbGapLeanRow struct {
	Id, Ts, Tokens, SessionID, SessionUUID, Model, Detail any
}

// dbGapLeanDetail is row.get('detail') or the empty str, where Python then tests `in` or
// concatenates a str.
func dbGapLeanDetail(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		if x == 0 {
			return ""
		}
	case float64:
		if x == 0 {
			return ""
		}
	}
	dbGapLeanThrow("TypeError: detail is not a str")
	return ""
}

// DbGapLeanInt is int(v or 0) for a savings_events value.
func DbGapLeanInt(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case int64:
		return x
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			dbGapLeanThrow("int() of a non-finite float")
		}
		if math.Abs(x) >= 9e18 {
			pyx.PtQFail("db_gap_lean_int_range")
		}
		return int64(x)
	case string:
		if x == "" {
			return 0
		}
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			pyx.PtQFail("db_gap_lean_int_str")
		}
		return n
	}
	pyx.PtQFail("db_gap_lean_int_type")
	return 0
}

// dbGapLeanStr is str(v) for the scalars this port reproduces.
func dbGapLeanStr(v any) string {
	if i, ok := v.(int64); ok {
		return strconv.FormatInt(i, 10)
	}
	s, ok := pyx.StrScalar(v)
	if !ok {
		pyx.PtQFail("db_gap_lean_str_of_container")
	}
	if _, isF := v.(float64); isF {
		pyx.PtQFail("db_gap_lean_str_of_float")
	}
	return s
}

// sidFor is _sid_for(row, m) ("" = None).
func (g *DbGapLean) SidFor(row DbGapLeanRow) string {
	raw := row.SessionUUID
	if !dbcore.DbPricingSQLTruthy(raw) {
		raw = row.SessionID
	}
	if !dbcore.DbPricingSQLTruthy(raw) {
		return ""
	}
	s := dbGapLeanStr(raw)
	if canonical := pyx.PtExtractSessionUUID(s); canonical != "" {
		s = canonical
	}
	if safe := pyx.PtSanitizeSessionID(s); safe != "" {
		return safe
	}
	return s
}

// eventDT is _event_dt(m, ts): naive UTC microseconds; ok=false is None.
func (g *DbGapLean) EventDT(ts any) (int64, bool) {
	if us, ok := ledger.ColCtdEventUTC(ts); ok {
		return us, true
	}
	return collect.ColFVStrptime(ts)
}

// transcriptFor is _transcript_for(sid, m) ("" = None), once per session and build.
func (g *DbGapLean) TranscriptFor(sid string) string {
	if p, seen := g.paths[sid]; seen {
		return p
	}
	p := g.transcriptLookup(sid)
	g.paths[sid] = p
	return p
}

func (g *DbGapLean) transcriptLookup(sid string) string {
	if db, err := g.C.DB(); err == nil {
		r, qerr := db.QueryRow("SELECT jsonl_path FROM session_log WHERE session_uuid=? AND jsonl_path IS NOT NULL ORDER BY id DESC LIMIT 1", sid)
		if qerr == nil && r != nil {
			p, isStr := r[0].(string)
			if !isStr {
				dbGapLeanThrow("TypeError: Path() of a jsonl_path that is not a str")
			}
			if st, serr := os.Stat(p); serr == nil && st.Mode().IsRegular() {
				return p
			}
		}
	}
	if strings.ContainsAny(sid, "*?[") {
		pyx.PtQFail("db_gap_lean_glob_pattern_sid")
	}
	base := filepath.Join(g.C.ClaudeDir, "projects")
	ents, err := os.ReadDir(base)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(ents))
	for _, en := range ents {
		names = append(names, en.Name())
	}
	keepwarm.McKwtNTFSOrder(names)
	best, bestM := "", 0.0
	for _, n := range names {
		dir := filepath.Join(base, n)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		cand := filepath.Join(dir, sid+".jsonl")
		st, err := os.Stat(cand)
		if err != nil {
			continue
		}
		if m := keepwarm.ColStatMtime(st); best == "" || m > bestM {
			best, bestM = cand, m
		}
	}
	return best
}

// ---- lean_resume_receivers.resolved ---------------------------------------------------

// resolved is lean_resume_receivers.resolved(conn) inside verified_summary's try: any
// exception is {}.
func (g *DbGapLean) resolved() (out map[int64]string) {
	if dbGapLeanTry(func() { out = g.resolvedRun() }) {
		return map[int64]string{}
	}
	return out
}

func (g *DbGapLean) resolvedRun() map[int64]string {
	db := dbSvCoreDB(g.C)
	intOf := func(v any) int64 {
		n, ok := v.(int64)
		if !ok {
			pyx.PtQFail("db_gap_lean_receivers_non_int")
		}
		return n
	}
	var order []int64
	cands := map[int64]map[string]bool{}
	for _, r := range collect.ColTBQuery(db, "SELECT event_id,receiver,path,size,mtime_ns FROM lean_receiver_candidates") {
		path, isStr := r[2].(string)
		if !isStr || strings.ContainsRune(path, 0) {
			dbGapLeanThrow("TypeError: candidate path")
		}
		if path == "" {
			pyx.PtQFail("db_gap_lean_receivers_empty_path") // Path('') is the working directory
		}
		size, mtime := intOf(r[3]), intOf(r[4])
		st, err := os.Stat(path)
		if err != nil || st.Size() < size || st.ModTime().UnixNano() < mtime {
			continue
		}
		ident := intOf(r[0])
		receiver, isStr := r[1].(string)
		if !isStr {
			pyx.PtQFail("db_gap_lean_receivers_receiver_type")
		}
		if cands[ident] == nil {
			cands[ident] = map[string]bool{}
			order = append(order, ident)
		}
		cands[ident][receiver] = true
	}
	single := map[int64]string{}
	var singleOrder []int64
	for _, ident := range order {
		if len(cands[ident]) == 1 {
			for rcv := range cands[ident] {
				single[ident] = rcv
			}
			singleOrder = append(singleOrder, ident)
		}
	}
	if len(single) == 0 {
		return map[int64]string{}
	}
	events, prefixes := map[int64]*float64{}, map[int64]string{}
	for _, r := range collect.ColTBQuery(db, "SELECT id,timestamp,COALESCE(session_uuid,session_id) FROM savings_events WHERE event_type='resume_lean'") {
		ident := intOf(r[0])
		if _, in := single[ident]; !in {
			continue
		}
		var when *float64
		if e, ok := collect.ColLREpoch(r[1]); ok {
			when = &e
		}
		sid := ""
		if dbcore.DbPricingSQLTruthy(r[2]) {
			sid = dbGapLeanStr(r[2])
		}
		events[ident], prefixes[ident] = when, strings.ToLower(collect.ColTailRunePrefix(sid, 8))
	}
	var kept []int64
	for _, ident := range singleOrder {
		if _, in := events[ident]; in {
			kept = append(kept, ident)
		}
	}
	if len(kept) == 0 {
		return map[int64]string{}
	}
	// _coverage(conn). Its CREATE TABLE IF NOT EXISTS is not run (the connection is read-only):
	// collect creates the table with lean_receiver_candidates, and a missing one covers nothing.
	covered := map[string]int64{}
	var genRows [][]any
	if r, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='lean_receiver_generations'"); err == nil && r != nil {
		genRows = collect.ColTBQuery(db, "SELECT generation,max_event_id FROM lean_receiver_generations")
	}
	for _, r := range genRows {
		gen, isStr := r[0].(string)
		if !isStr {
			pyx.PtQFail("db_gap_lean_receivers_generation_type")
		}
		covered[gen] = intOf(r[1])
	}
	type scan struct{ size, mtime, top int64 }
	scans := map[string][]scan{}
	for _, r := range collect.ColTBQuery(db, "SELECT path,size,mtime_ns,generation FROM lean_receiver_scans") {
		gen, isStr := r[3].(string)
		if !isStr {
			continue
		}
		top, in := covered[gen]
		if !in {
			continue
		}
		path, isStr := r[0].(string)
		if !isStr {
			pyx.PtQFail("db_gap_lean_receivers_scan_path_type")
		}
		scans[path] = append(scans[path], scan{intOf(r[1]), intOf(r[2]), top})
	}
	need := kept[0]
	for _, ident := range kept {
		need = max(need, ident)
	}
	type older struct {
		seen float64
		top  int64
	}
	type unsearched struct {
		start  any
		mtimeS float64
		exact  int64
		older  []older
		path   string
		sid    any
		size   int64
	}
	var pending []unsearched
	for _, sr := range dbGapLeanSessionRows(db) {
		st, err := os.Stat(sr.path)
		if err != nil {
			continue
		}
		exact := int64(-1)
		var old []older
		for _, s := range scans[sr.path] {
			if s.size == st.Size() && s.mtime == st.ModTime().UnixNano() {
				exact = max(exact, s.top)
			}
			if s.size <= st.Size() && s.mtime < st.ModTime().UnixNano() {
				old = append(old, older{float64(s.mtime) / 1e9, s.top})
			}
		}
		if exact >= need {
			continue
		}
		pending = append(pending, unsearched{start: sr.start, mtimeS: keepwarm.ColStatMtime(st), exact: exact, older: old,
			path: sr.path, sid: sr.sid, size: st.Size()})
	}
	out := map[int64]string{}
	read := map[string][]dbGapLeanDelivery{}
	readOK := map[string]bool{}
	budgetFiles, budgetBytes := int64(16), int64(256*1024*1024)
	secondDelivery := func(u unsearched, ident int64, when *float64) bool {
		if _, done := readOK[u.path]; !done {
			if budgetFiles <= 0 || u.size > budgetBytes {
				return true // over budget: stay conservative until collect scans it
			}
			budgetFiles--
			budgetBytes -= u.size
			read[u.path], readOK[u.path] = dbGapLeanDeliveries(u.path)
		}
		if !readOK[u.path] || when == nil {
			return true
		}
		if s, isStr := u.sid.(string); isStr && s == single[ident] {
			return false
		}
		for _, d := range read[u.path] {
			if d.prefix == prefixes[ident] && math.Abs(float64(d.when-*when)) <= dbGapLeanMargin {
				return true
			}
		}
		return false
	}
	for _, ident := range kept {
		when := events[ident]
		held := false
		for _, u := range pending {
			if u.exact >= ident || !dbGapLeanCouldHold(u.start, u.mtimeS, when) {
				continue
			}
			if when != nil {
				skip := false
				for _, o := range u.older {
					if o.top >= ident && *when < float64(o.seen-dbGapLeanMargin) {
						skip = true
						break
					}
				}
				if skip {
					continue // only lines written well after the event are unread
				}
			}
			if secondDelivery(u, ident, when) {
				held = true
				break
			}
		}
		if !held {
			out[ident] = single[ident]
		}
	}
	return out
}

// dbGapLeanCouldHold is _could_hold(start_day, mtime_s, event_epoch).
func dbGapLeanCouldHold(start any, mtimeS float64, when *float64) bool {
	if when == nil {
		return true
	}
	if mtimeS < float64(*when-dbGapLeanMargin) {
		return false
	}
	if start == nil {
		return true
	}
	begin, ok := collect.ColLREpoch(start)
	return !ok || begin <= float64(*when+dbGapLeanMargin)
}

// dbGapLeanSessionRow is one row of _session_rows(conn), unfolded.
type dbGapLeanSessionRow struct {
	sid   any
	path  string
	start any // str or nil
}

func dbGapLeanSessionRows(db *platform.SqlDB) []dbGapLeanSessionRow {
	cols := collect.ColTBColumns(db, "session_log")
	var days []string
	for _, c := range []string{"first_activity_day", "date"} {
		if cols[c] {
			days = append(days, c)
		}
	}
	day := "NULL"
	switch len(days) {
	case 2:
		var parts []string
		for _, c := range days {
			parts = append(parts, "COALESCE(NULLIF("+c+",''),'9999')")
		}
		day = "MIN(" + strings.Join(parts, ",") + ")"
	case 1:
		day = days[0]
	}
	var out []dbGapLeanSessionRow
	for _, r := range collect.ColTBQuery(db, "SELECT session_uuid,jsonl_path,"+day+" FROM session_log WHERE session_uuid IS NOT NULL AND jsonl_path IS NOT NULL ORDER BY id") {
		path, ok := r[1].(string)
		if !ok || strings.ContainsRune(path, 0) {
			dbGapLeanThrow("TypeError: Path() of a jsonl_path that is not a str")
		}
		if path == "" {
			pyx.PtQFail("db_gap_lean_receivers_empty_path") // Path('') is the working directory
		}
		var start any
		if dbcore.DbPricingSQLTruthy(r[2]) {
			s := collect.ColTailRunePrefix(collect.ColTailStr(r[2], "lean_receivers_start_type"), 10)
			if s != "" {
				if s[0] >= 0x80 {
					pyx.PtQFail("db_gap_lean_receivers_start_unicode") // str.isdigit beyond ASCII
				}
				if s[0] >= '0' && s[0] <= '9' && s < "9999" {
					start = s
				}
			}
		}
		out = append(out, dbGapLeanSessionRow{sid: r[0], path: path, start: start})
	}
	return out
}

// dbGapLeanDelivery is one (session prefix, epoch seconds) of _deliveries(path).
type dbGapLeanDelivery struct {
	prefix string
	when   float64
}

// dbGapLeanDeliveries is _deliveries(path): ok=false is its None (OSError).
func dbGapLeanDeliveries(path string) ([]dbGapLeanDelivery, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var out []dbGapLeanDelivery
	for _, lb := range ledger.ColRevLines(raw) {
		if !strings.Contains(string(lb), collect.ColLRMark) {
			continue
		}
		obj := dbGapLeanLoadsLine(lb)
		if obj == nil {
			continue
		}
		att := dbGapLeanOrDict(collect.ColGet(obj, "attachment"))
		if !ledger.ColCtdJSONEqStr(collect.ColGet(obj, "type"), "attachment") || store.ColTruthy(collect.ColGet(obj, "isSidechain")) {
			continue
		}
		attD := dbGapLeanMustDict(att)
		if !ledger.ColCtdJSONEqStr(collect.ColGet(attD, "type"), "hook_additional_context") {
			continue
		}
		when, ok := collect.ColLREpoch(collect.ColGet(obj, "timestamp"))
		if !ok {
			continue
		}
		text := pyx.JsonDumps(attD, true, false)
		for i := 0; ; {
			j := strings.Index(text[i:], collect.ColLRMark)
			if j < 0 {
				break
			}
			start := i + j + len(collect.ColLRMark)
			i = i + j + 1
			if start+9 > len(text) || !collect.ColLRHex8(text[start:start+8]) || !strings.ContainsRune(", )", rune(text[start+8])) {
				continue
			}
			out = append(out, dbGapLeanDelivery{strings.ToLower(text[start : start+8]), when})
		}
	}
	return out, true
}

// dbGapLeanLoadsLine is json.loads of one text-mode line (errors="replace"): nil where it
// raises a ValueError; a value that is not a dict raises (the caller's obj.get).
func dbGapLeanLoadsLine(lb []byte) pyx.JsonObj {
	v, err := pyx.JsonLoads(pyx.CmDecodeUTF8Replace(lb))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_gap_lean_json_unsure")
	}
	if err != nil {
		return nil
	}
	obj, isDict := v.(pyx.JsonObj)
	if !isDict {
		dbGapLeanThrow("AttributeError: obj.get on a value that is not a dict")
	}
	return obj
}

// dbGapLeanOrDict is `v or {}` (still any: a truthy non-dict raises only where .get runs).
func dbGapLeanOrDict(v any) any {
	if !store.ColTruthy(v) {
		return pyx.JsonObj{}
	}
	return v
}

func dbGapLeanMustDict(v any) pyx.JsonObj {
	d, ok := v.(pyx.JsonObj)
	if !ok {
		dbGapLeanThrow("AttributeError: .get on a value that is not a dict")
	}
	return d
}
