package collect

// col_tail_evidence.go (P5b): the three evidence collectors collect_pass runs
// after transcript_backfill.run: archive_void_evidence.collect (83-135, with
// full_result_ids 11-53 and session_files 56-58), compression_fixture_void.
// collect (58-141, steady state only) and lean_resume_receivers.collect
// (70-146, with _generation, _epoch, _session_rows, _could_hold, _coverage).
// Each runs under colTBTry, which turns a raised exception into the
// "<name>_error" stats entry exactly as collect_pass's `except Exception`.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- archive_void_evidence ------------------------------------------------------------

const colAVScans = "archive_void_scans_v3"

// _ROW with Python's Unicode \S and \d.
var colAVRowRX = pyx.LazyRe(`^replaced ([^` + colTBPyWS + `]+) \(([\p{Nd},]+) chars -> [\p{Nd},]+ chars\)`)

type colAVExpect struct {
	id    int64
	us    int64 // naive wall time (microseconds read as UTC)
	aware bool
	tool  string
	size  int64
}

type colAVResult struct {
	us    int64 // local naive wall time
	name  any
	chars int64
}

// colTBArchiveVoid is archive_void_evidence.collect(conn, max_sessions,
// deadline_seconds) (-1 = None).
func colTBArchiveVoid(e *store.ColEnv, db *platform.SqlDB, maxSessions int, deadline float64) pyx.JsonObj {
	started := ledger.Monotonic(e)
	colTBExec(db, "CREATE TABLE IF NOT EXISTS archive_void_evidence_v2 (event_id INTEGER, path TEXT, size INTEGER, mtime_ns INTEGER, parent TEXT, fingerprint TEXT, PRIMARY KEY(event_id,path,size,mtime_ns,fingerprint))")
	colTBExec(db, "CREATE TABLE IF NOT EXISTS "+colAVScans+" (session_id TEXT, parent TEXT, fingerprint TEXT, PRIMARY KEY(session_id,parent,fingerprint))")
	type group struct {
		sid    string
		events [][]any
	}
	var groups []*group
	byID := map[string]*group{}
	for _, r := range ColTBQuery(db, "SELECT id,timestamp,detail,COALESCE(session_uuid,session_id) FROM savings_events WHERE event_type='tool_archive' ORDER BY timestamp") {
		if !store.ColTruthy(r[3]) {
			continue
		}
		sid, ok := r[3].(string)
		if !ok {
			store.ColFail("archive_void_sid_type")
		}
		g := byID[sid]
		if g == nil {
			g = &group{sid: sid}
			byID[sid] = g
			groups = append(groups, g)
		}
		g.events = append(g.events, r)
	}
	scanned, proven, pending := 0, 0, 0
	for _, g := range groups {
		rows := ColTBQuery(db, "SELECT jsonl_path FROM session_log WHERE session_uuid=? AND jsonl_path IS NOT NULL ORDER BY id DESC LIMIT 1", g.sid)
		if len(rows) == 0 {
			continue
		}
		parent, ok := rows[0][0].(string)
		if !ok {
			store.ColFail("archive_void_parent_type")
		}
		fp := colAVFingerprint(parent)
		if fp == "" {
			continue
		}
		if len(ColTBQuery(db, "SELECT 1 FROM "+colAVScans+" WHERE session_id=? AND parent=? AND fingerprint=?", g.sid, parent, fp)) > 0 {
			continue
		}
		if (maxSessions >= 0 && scanned >= maxSessions) || (deadline >= 0 && ledger.Monotonic(e)-started >= deadline) {
			pending++
			continue
		}
		scanned++
		expected := colAVExpected(g.events)
		var order []int64
		paths := map[int64][]string{}
		aborted := false
		colTBYield(db) // the previous session's rows: not held while these files are read
		for i, path := range colAVSessionFiles(parent) {
			ids, ok := colAVFullResultIDs(path, expected, i > 0)
			if !ok {
				aborted = true
				break
			}
			for _, id := range ids {
				if _, seen := paths[id]; !seen {
					order = append(order, id)
				}
				paths[id] = append(paths[id], path)
			}
		}
		if aborted || colAVFingerprint(parent) != fp {
			continue
		}
		for _, id := range order {
			ps := paths[id]
			if len(ps) != 1 {
				continue
			}
			st, err := os.Stat(ps[0])
			if err != nil {
				store.ColFail("archive_void_stat") // path.stat() raises out of collect
			}
			n := colTBExec(db, "INSERT OR IGNORE INTO archive_void_evidence_v2 VALUES (?,?,?,?,?,?)",
				id, ps[0], st.Size(), st.ModTime().UnixNano(), parent, fp)
			proven += int(max(0, n))
		}
		colTBExec(db, "INSERT OR IGNORE INTO "+colAVScans+" VALUES (?,?,?)", g.sid, parent, fp)
		colTBCommitDrainSession(e, db)
	}
	colTBCommit(db)
	return pyx.JsonObj{{K: "scanned", V: scanned}, {K: "proven", V: proven}, {K: "pending", V: pending}}
}

// colAVFingerprint is session_fingerprint(parent): "" is None; its ValueError
// (an empty file name) escapes to collect_pass.
func colAVFingerprint(parent string) string {
	fp, ok := store.ColSessionFingerprint(parent)
	if !ok {
		colTBRaise("ValueError")
	}
	return fp
}

// colAVSessionFiles is [str(p) for p in session_files(parent)], listed the
// way store.ColSessionFingerprint lists them.
func colAVSessionFiles(parent string) []string {
	ps := store.ColWinPathStr(parent)
	name := filepath.Base(ps)
	if ps == "." || strings.HasSuffix(ps, `\`) || name == "" {
		colTBRaise("ValueError")
	}
	dir := ps[:len(ps)-len(store.ColSchSuffix(name))] + `\subagents`
	files := []string{ps}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return files
	}
	var names []string
	for _, en := range entries {
		ln := strings.ToLower(en.Name())
		if strings.HasPrefix(ln, "agent-") && strings.HasSuffix(ln, ".jsonl") && len(ln) >= len("agent-.jsonl") {
			names = append(names, en.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := strings.ToLower(names[i]), strings.ToLower(names[j])
		if a != b {
			return a < b
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		files = append(files, dir+`\`+n)
	}
	return files
}

// colAVExpected is full_result_ids' `expected` list. A truthy non-str detail
// is re.match's TypeError; a size of commas only is int(”)'s ValueError.
func colAVExpected(events [][]any) []colAVExpect {
	var out []colAVExpect
	for _, ev := range events {
		detail := ""
		if store.ColTruthy(ev[2]) {
			s, ok := ev[2].(string)
			if !ok {
				colTBRaise("TypeError")
			}
			detail = s
		}
		m := colAVRowRX().FindStringSubmatch(detail)
		if m == nil || !strings.Contains(m[1], "__") {
			continue // the timestamp parse can only `continue` here
		}
		ts, ok := ev[1].(string)
		if !ok {
			continue
		}
		d, ok := ledger.ColTailISO(ts)
		if !ok {
			continue
		}
		digits := strings.ReplaceAll(m[2], ",", "")
		if digits == "" {
			colTBRaise("ValueError")
		}
		size, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			store.ColFail("archive_void_size") // Unicode digits or beyond int64
		}
		id, ok := ev[0].(int64)
		if !ok {
			store.ColFail("archive_void_id_type")
		}
		out = append(out, colAVExpect{id: id, us: d.WallUS, aware: d.Aware, tool: m[1], size: size})
	}
	return out
}

// colAVFullResultIDs is full_result_ids(path, rows, allow_sidechain): the ids
// in CPython set order; ok=false is None (an OSError).
func colAVFullResultIDs(path string, expected []colAVExpect, allowSidechain bool) ([]int64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	if !utf8.Valid(raw) {
		colTBRaise("UnicodeDecodeError") // strict text-mode read
	}
	uses := map[string]any{}
	var results []colAVResult
	var sm pyx.SurMasker // results are only counted; a tool name is compared with stored text
	for _, lb := range ledger.ColRevLines(raw) {
		v, jerr := sm.Loads(string(lb))
		if errors.Is(jerr, pyx.ErrPyJSONUnsure) {
			store.ColFail("archive_void_json")
		}
		obj, isDict := v.(pyx.JsonObj)
		if jerr != nil || !isDict {
			continue
		}
		tsv, has := pyx.JsonObjGet(obj, "timestamp")
		if !has {
			continue
		}
		s, isStr := tsv.(string)
		if !isStr {
			continue // AttributeError on .replace, caught
		}
		d, ok := ledger.ColTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
		if !ok {
			continue
		}
		var stamp int64
		if d.Aware {
			stamp = colTailLocalWall(d.UtcUS())
		} else {
			stamp = colTailLocalWall(colTailNaiveToUTC(d.WallUS))
		}
		if store.ColTruthy(ColGet(obj, "isSidechain")) && !allowSidechain {
			continue
		}
		msg, ok := ledger.ColRevDict(ColGet(obj, "message"))
		if !ok {
			colTBRaise("AttributeError")
		}
		content, ok := ColGet(msg, "content").([]any)
		if !ok {
			continue
		}
		typ := ColGet(obj, "type")
		for _, b := range content {
			bo, ok := b.(pyx.JsonObj)
			if !ok {
				continue
			}
			if ledger.ColCtdJSONEqStr(typ, "assistant") && ledger.ColCtdJSONEqStr(ColGet(bo, "type"), "tool_use") {
				uses[colTBKey(ColGet(bo, "id"))] = ColGet(bo, "name")
				continue
			}
			if !ledger.ColCtdJSONEqStr(typ, "user") || !ledger.ColCtdJSONEqStr(ColGet(bo, "type"), "tool_result") {
				continue
			}
			value := ColGet(bo, "content")
			if l, isList := value.([]any); isList {
				var parts []string
				for _, x := range l {
					xo, ok := x.(pyx.JsonObj)
					if !ok || !ledger.ColCtdJSONEqStr(ColGet(xo, "type"), "text") {
						continue
					}
					t, has := pyx.JsonObjGet(xo, "text")
					if !has {
						parts = append(parts, "")
						continue
					}
					ts, ok := t.(string)
					if !ok {
						colTBRaise("TypeError") // str.join of a non-str
					}
					parts = append(parts, ts)
				}
				value = strings.Join(parts, "\n")
			}
			if text, ok := value.(string); ok {
				results = append(results, colAVResult{us: stamp, name: uses[colTBKey(ColGet(bo, "tool_use_id"))],
					chars: int64(utf8.RuneCountInString(text))})
			}
		}
	}
	matches := make([][]int, len(expected))
	hits := map[int]int{}
	for k, ex := range expected {
		for i, r := range results {
			if !ledger.ColCtdJSONEqStr(r.name, ex.tool) || r.chars != ex.size || sm.LeakedValue(r.name) {
				continue
			}
			if ex.aware {
				colTBRaise("TypeError") // naive result minus aware event
			}
			d := r.us - ex.us
			if d < 0 {
				d = -d
			}
			if d <= 20_000_000 {
				matches[k] = append(matches[k], i)
			}
		}
		for _, i := range matches[k] {
			hits[i]++
		}
	}
	var ids []int64
	for k, ex := range expected {
		if len(matches[k]) == 1 && hits[matches[k][0]] == 1 {
			ids = append(ids, ex.id)
		}
	}
	return colPyIntSetOrder(ids), true
}

// colPyIntSetOrder is iteration order of a CPython set built by adding the
// ints in order (setobject.c: 8-slot table, 9 linear probes, perturb >> 5,
// resize to used*4 once fill*5 >= mask*3).
func colPyIntSetOrder(vals []int64) []int64 {
	const mersenne = (1 << 61) - 1
	hash := func(v int64) uint64 {
		var h int64
		if v >= 0 {
			h = v % mersenne
		} else {
			h = -((-v) % mersenne)
			if h == -1 {
				h = -2
			}
		}
		return uint64(h)
	}
	type slot struct {
		v    int64
		h    uint64
		used bool
	}
	place := func(table []slot, v int64, h uint64) bool {
		mask := uint64(len(table) - 1)
		i, perturb := h&mask, h
		for {
			n := uint64(0)
			if i+9 <= mask {
				n = 9
			}
			for j := uint64(0); j <= n; j++ {
				s := &table[i+j]
				if !s.used {
					*s = slot{v, h, true}
					return true
				}
				if s.h == h && s.v == v {
					return false
				}
			}
			perturb >>= 5
			i = (i*5 + 1 + perturb) & mask
		}
	}
	table := make([]slot, 8)
	used := 0
	for _, v := range vals {
		h := hash(v)
		if !place(table, v, h) {
			continue
		}
		used++
		if uint64(used)*5 < uint64(len(table)-1)*3 {
			continue
		}
		size := 8
		for size <= used*4 {
			size <<= 1
		}
		next := make([]slot, size)
		for _, s := range table {
			if s.used {
				place(next, s.v, s.h)
			}
		}
		table = next
	}
	out := make([]int64, 0, used)
	for _, s := range table {
		if s.used {
			out = append(out, s.v)
		}
	}
	return out
}

// ---- compression_fixture_void ---------------------------------------------------------

// colTBFixtureVoid is compression_fixture_void.collect(conn, _counted_event_utc,
// CLAUDE_DIR / "projects", deadline_seconds) (-1 = None), in col_tail_fixture.go.

// ---- lean_resume_receivers ------------------------------------------------------------

const (
	colLRMarginS = 86400 + 180
	ColLRMark    = "Cold-resume lean (session "
)

type colLRTarget struct {
	ident int64
	sid   any
	us    int64 // naive UTC
}

type colLRPending struct {
	ident int64
	when  float64
	has   bool
}

// colTBLeanReceivers is lean_resume_receivers.collect(conn, _counted_event_utc,
// max_files, deadline_seconds) (-1 = None).
func colTBLeanReceivers(e *store.ColEnv, db *platform.SqlDB, maxFiles int, deadline float64) pyx.JsonObj {
	started := ledger.Monotonic(e)
	colTBExec(db, "CREATE TABLE IF NOT EXISTS lean_receiver_candidates (event_id INTEGER, receiver TEXT, path TEXT, size INTEGER, mtime_ns INTEGER, PRIMARY KEY(event_id,receiver,path,size,mtime_ns))")
	colTBExec(db, "CREATE TABLE IF NOT EXISTS lean_receiver_scans (path TEXT, size INTEGER, mtime_ns INTEGER, generation TEXT, PRIMARY KEY(path,size,mtime_ns,generation))")
	colTBExec(db, "CREATE TABLE IF NOT EXISTS lean_receiver_state (id INTEGER PRIMARY KEY, complete INTEGER, generation TEXT)")
	generation := colLRGeneration(db, true)
	eventGeneration := colLRGeneration(db, false)
	newest := ColTBQuery(db, "SELECT COALESCE(MAX(id),0) FROM savings_events WHERE event_type='resume_lean'")[0][0]
	colTBExec(db, "CREATE TABLE IF NOT EXISTS lean_receiver_generations (generation TEXT PRIMARY KEY, max_event_id INTEGER)")
	covered := map[string]int64{}
	for _, r := range ColTBQuery(db, "SELECT generation,max_event_id FROM lean_receiver_generations") {
		g, ok1 := r[0].(string)
		top, ok2 := r[1].(int64)
		if !ok1 || !ok2 {
			store.ColFail("lean_receivers_generation_type")
		}
		covered[g] = top
	}
	colTBExec(db, "INSERT OR REPLACE INTO lean_receiver_generations VALUES (?,?)", eventGeneration, newest)
	targets := map[string][]colLRTarget{}
	var pending []colLRPending
	for _, r := range ColTBQuery(db, "SELECT id,timestamp,COALESCE(session_uuid,session_id),detail FROM savings_events WHERE event_type='resume_lean'") {
		dt, hasDT := ledger.ColCtdEventUTC(r[1])
		if !store.ColTruthy(r[2]) || !hasDT {
			continue
		}
		if store.ColTruthy(r[3]) {
			d, ok := r[3].(string)
			if !ok {
				colTBRaise("TypeError") // 'receiver=' in <non-str>
			}
			if strings.Contains(d, "receiver=") {
				continue
			}
		}
		sid, ok := r[2].(string)
		if !ok {
			if _, isBytes := r[2].([]byte); isBytes {
				store.ColFail("lean_receivers_sid_blob")
			}
			colTBRaise("TypeError") // <int>[:8]
		}
		ident, ok := r[0].(int64)
		if !ok {
			store.ColFail("lean_receivers_id_type")
		}
		key := prices.ColPyLower(ColTailRunePrefix(sid, 8))
		targets[key] = append(targets[key], colLRTarget{ident, r[2], dt})
		when, has := ColLREpoch(r[1])
		pending = append(pending, colLRPending{ident, when, has})
	}
	if len(targets) == 0 {
		colTBExec(db, "INSERT OR REPLACE INTO lean_receiver_state VALUES (1, 1, ?)", generation)
		colTBCommit(db)
		return pyx.JsonObj{{K: "scanned", V: 0}, {K: "matches", V: 0}, {K: "pending", V: 0}, {K: "unavailable", V: 0}}
	}
	paths, receivers, starts := colLRSessionRows(db)
	scanned, matches, pend, unavailable := 0, 0, 0, 0
	beginCache := map[string]colLRPending{}
	couldHold := func(start any, mtimeS float64, p colLRPending) bool {
		if !p.has {
			return true
		}
		if mtimeS < p.when-colLRMarginS {
			return false
		}
		s, ok := start.(string)
		if !ok {
			return true // start_day None
		}
		b, seen := beginCache[s]
		if !seen {
			b.when, b.has = ColLREpoch(s)
			beginCache[s] = b
		}
		return !b.has || b.when <= p.when+colLRMarginS
	}
	for _, path := range paths {
		receiver := receivers[path]
		statPath := path
		if statPath == "" {
			statPath = "." // Path("") is the current folder
		}
		st, err := os.Stat(statPath)
		if err != nil {
			unavailable++
			continue
		}
		size, mtimeNS := st.Size(), st.ModTime().UnixNano()
		if len(ColTBQuery(db, "SELECT 1 FROM lean_receiver_scans WHERE path=? AND size=? AND mtime_ns=? AND generation=?", path, size, mtimeNS, eventGeneration)) > 0 {
			continue
		}
		seen := int64(-1)
		for _, r := range ColTBQuery(db, "SELECT generation FROM lean_receiver_scans WHERE path=? AND size=? AND mtime_ns=?", path, size, mtimeNS) {
			top := int64(-1)
			if g, ok := r[0].(string); ok {
				if v, ok := covered[g]; ok {
					top = v
				}
			} else if r[0] != nil {
				store.ColFail("lean_receivers_generation_type")
			}
			seen = max(seen, top)
		}
		if seen >= 0 {
			mtimeS := keepwarm.ColStatMtime(st)
			later := false
			for _, p := range pending {
				if p.ident > seen && couldHold(starts[path], mtimeS, p) {
					later = true
					break
				}
			}
			if !later {
				colTBExec(db, "INSERT OR IGNORE INTO lean_receiver_scans VALUES (?,?,?,?)", path, size, mtimeNS, eventGeneration)
				continue
			}
		}
		if (maxFiles >= 0 && scanned >= maxFiles) || (deadline >= 0 && ledger.Monotonic(e)-started >= deadline) {
			pend++
			continue
		}
		scanned++
		colTBYield(db) // what the loop wrote so far: not held while the transcript is read
		found, ok := colLRScan(path, receiver, targets)
		if !ok {
			unavailable++
			continue
		}
		if st2, err := os.Stat(statPath); err != nil || st2.Size() != size || st2.ModTime().UnixNano() != mtimeNS {
			pend++
			continue
		}
		for _, ident := range found {
			n := colTBExec(db, "INSERT OR IGNORE INTO lean_receiver_candidates VALUES (?,?,?,?,?)", ident, receiver, path, size, mtimeNS)
			matches += int(max(0, n))
		}
		colTBExec(db, "INSERT OR IGNORE INTO lean_receiver_scans VALUES (?,?,?,?)", path, size, mtimeNS, eventGeneration)
		colTBCommitDrainSession(e, db)
	}
	complete := 0
	if pend == 0 {
		complete = 1
	}
	colTBExec(db, "INSERT OR REPLACE INTO lean_receiver_state VALUES (1, ?, ?)", complete, generation)
	colTBCommit(db)
	return pyx.JsonObj{{K: "scanned", V: scanned}, {K: "matches", V: matches}, {K: "pending", V: pend}, {K: "unavailable", V: unavailable}}
}

// colLRScan reads one transcript for delivered markers: the event ids of
// `found` (insertion order; Python's set of str-keyed tuples has no fixed
// order). ok=false is the OSError of open/read.
func colLRScan(path string, receiver any, targets map[string][]colLRTarget) ([]int64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var found []int64
	seen := map[int64]bool{}
	var sm pyx.SurMasker
	for _, lb := range ledger.ColRevLines(raw) {
		if !bytes.Contains(lb, []byte(ColLRMark)) {
			continue
		}
		v, jerr := sm.Loads(pyx.CmDecodeUTF8Replace(lb))
		if errors.Is(jerr, pyx.ErrPyJSONUnsure) {
			store.ColFail("lean_receivers_json")
		}
		if jerr != nil {
			continue
		}
		obj, isDict := v.(pyx.JsonObj)
		if !isDict {
			colTBRaise("AttributeError") // obj.get on a non-dict
		}
		tsv, has := pyx.JsonObjGet(obj, "timestamp")
		if !has {
			continue // fromisoformat('') -> ValueError
		}
		s, isStr := tsv.(string)
		if !isStr {
			colTBRaise("AttributeError") // .replace on a non-str
		}
		d, ok := ledger.ColTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
		if !ok {
			continue
		}
		when := d.UtcUS()
		if !d.Aware {
			when = colTailNaiveToUTC(d.WallUS)
		}
		if !ledger.ColCtdJSONEqStr(ColGet(obj, "type"), "attachment") || store.ColTruthy(ColGet(obj, "isSidechain")) {
			continue
		}
		att, ok := ledger.ColRevDict(ColGet(obj, "attachment"))
		if !ok {
			colTBRaise("AttributeError")
		}
		if !ledger.ColCtdJSONEqStr(ColGet(att, "type"), "hook_additional_context") {
			continue
		}
		text := pyx.JsonDumps(att, true, false)
		for i := 0; ; {
			j := strings.Index(text[i:], ColLRMark)
			if j < 0 {
				break
			}
			start := i + j + len(ColLRMark)
			i = i + j + 1
			if start+9 > len(text) || !ColLRHex8(text[start:start+8]) || !strings.ContainsRune(", )", rune(text[start+8])) {
				continue
			}
			var possible []int64
			for _, t := range targets[strings.ToLower(text[start:start+8])] {
				if quality.ColCtdEqDB(receiver, t.sid) {
					continue
				}
				gap := when - t.us
				if gap < 0 {
					gap = -gap
				}
				if gap <= 180_000_000 {
					possible = append(possible, t.ident)
				}
			}
			if len(possible) == 1 && !seen[possible[0]] {
				seen[possible[0]] = true
				found = append(found, possible[0])
			}
		}
	}
	return found, true
}

func ColLRHex8(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return len(s) == 8
}

// ColLREpoch is _epoch(stamp): datetime.fromisoformat(str(stamp)).timestamp()
// (naive = local time); has=false is None.
func ColLREpoch(stamp any) (float64, bool) {
	switch x := stamp.(type) {
	case nil:
		return 0, false // "None"
	case string:
		d, ok := ledger.ColTailISO(strings.ReplaceAll(x, "Z", "+00:00"))
		if !ok {
			return 0, false
		}
		if d.Aware {
			return float64(d.UtcUS()) / 1e6, true
		}
		u := colTailNaiveToUTC(d.WallUS)
		sec := keepwarm.ColFloorDiv(u, 1_000_000)
		return float64(sec) + float64(u-sec*1_000_000)/1e6, true
	}
	store.ColFail("lean_receivers_epoch_type") // str() of a number may parse as a basic ISO date
	return 0, false
}

// colLRSessionRows is _session_rows(conn) folded into `sessions, starts`
// dicts keyed by path (first-seen order, last row's values).
func colLRSessionRows(db *platform.SqlDB) (order []string, receivers map[string]any, starts map[string]any) {
	cols := ColTBColumns(db, "session_log")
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
	receivers, starts = map[string]any{}, map[string]any{}
	for _, r := range ColTBQuery(db, "SELECT session_uuid,jsonl_path,"+day+" FROM session_log WHERE session_uuid IS NOT NULL AND jsonl_path IS NOT NULL ORDER BY id") {
		path, ok := r[1].(string)
		if !ok {
			store.ColFail("lean_receivers_path_type")
		}
		var start any
		if store.ColTruthy(r[2]) {
			s := ColTailRunePrefix(ColTailStr(r[2], "lean_receivers_start_type"), 10)
			if s != "" {
				c, _ := utf8.DecodeRuneInString(s)
				if c >= 0x80 {
					store.ColFail("lean_receivers_start_unicode") // str.isdigit beyond ASCII
				}
				if c >= '0' && c <= '9' && s < "9999" {
					start = s
				}
			}
		}
		if _, seen := receivers[path]; !seen {
			order = append(order, path)
		}
		receivers[path], starts[path] = r[0], start
	}
	return order, receivers, starts
}

// colLRGeneration is _generation(conn, include_sessions): sha256 of the repr.
func colLRGeneration(db *platform.SqlDB, includeSessions bool) string {
	events := ColTBQuery(db, "SELECT id,timestamp,COALESCE(session_uuid,session_id),detail FROM savings_events WHERE event_type='resume_lean' ORDER BY id")
	sessions := ColTBQuery(db, "SELECT session_uuid,jsonl_path FROM session_log WHERE session_uuid IS NOT NULL AND jsonl_path IS NOT NULL ORDER BY id")
	if !includeSessions {
		sessions = nil
	}
	var b strings.Builder
	b.WriteString("('receiver_scan_v3', ")
	colLRReprRows(&b, events)
	b.WriteString(", ")
	colLRReprRows(&b, sessions)
	b.WriteByte(')')
	return ledger.ColCtdSHA(b.String())
}

func colLRReprRows(b *strings.Builder, rows [][]any) {
	b.WriteByte('[')
	for i, r := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for j, v := range r {
			if j > 0 {
				b.WriteString(", ")
			}
			b.WriteString(colLRRepr(v))
		}
		if len(r) == 1 {
			b.WriteByte(',')
		}
		b.WriteByte(')')
	}
	b.WriteByte(']')
}

// colLRRepr is repr() of one SQLite value.
func colLRRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		if x != x || x > 1.7976931348623157e308 || x < -1.7976931348623157e308 {
			store.ColFail("lean_receivers_repr_float")
		}
		return pyx.Repr(x)
	case string:
		s, ok := store.ColPyReprStr(x)
		if !ok {
			store.ColFail("lean_receivers_repr_str")
		}
		return s
	}
	store.ColFail("lean_receivers_repr_type") // bytes repr is not reproduced
	return ""
}
