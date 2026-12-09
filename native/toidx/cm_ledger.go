package main

// cm_ledger.go: codemap_ledger.py: lookup events, the pending sidecar, failure
// counts, resolution after the follow-up window and the savings booking.
// note_read, the Read hook's side of the ledger, is prr_codemap.go.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	cmFollowupWindowS = 600.0
	cmReadTokensCap   = 10_000
	cmPendingMaxPaths = 400
)

// cmCovered is one (abs_path, full_read_tokens) a lookup answer covers.
type cmCovered struct {
	path   string
	tokens int64
}

// cmSessionIDFromEnv is session_id_from_env().
func cmSessionIDFromEnv() string {
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID"} {
		if v := pyStrip(os.Getenv(k)); v != "" {
			return prrRuneHead(v, 80)
		}
	}
	return "unknown"
}

// cmLedger is codemap_ledger._connect(): trends.db with the ledger tables.
func cmLedger(snap string) (*pyDB, error) {
	if err := pyMkdir(snap, 0o777); err != nil {
		return nil, err
	}
	db, err := pyConnect(filepath.Join(snap, "trends.db"), 3*time.Second, false)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*pyDB, error) {
		db.close()
		return nil, err
	}
	if _, err := db.exec("PRAGMA busy_timeout=3000"); err != nil {
		return fail(err)
	}
	if err := db.script(prrCodemapSchema); err != nil {
		return fail(err)
	}
	rows, err := db.query("PRAGMA table_info(codemap_failures)")
	if err != nil {
		return fail(err)
	}
	cols := map[string]bool{}
	for _, r := range rows {
		cols[cmStr(r[1])] = true
	}
	for _, c := range []string{"stage", "code"} {
		if !cols[c] {
			if _, err := db.exec("ALTER TABLE codemap_failures ADD COLUMN " + c + " TEXT"); err != nil {
				return fail(err)
			}
		}
	}
	return db, nil
}

// cmLogFailure is log_failure(stage, code).
func cmLogFailure(stage, code string) {
	snap, ok := ptSnapshotDir()
	if !ok {
		return
	}
	db, err := cmLedger(snap)
	if err != nil {
		return
	}
	defer db.close()
	if _, err := db.exec("INSERT INTO codemap_failures (ts_epoch, stage, code) VALUES (?, ?, ?)",
		ptNow(), prrRuneHead(stage, 32), prrRuneHead(code, 64)); err == nil {
		_ = db.commit()
	}
}

// cmFailureCount is failure_count().
func cmFailureCount() int64 {
	snap, ok := ptSnapshotDir()
	if !ok {
		return 0
	}
	db, err := cmLedger(snap)
	if err != nil {
		return 0
	}
	defer db.close()
	row, err := db.queryRow("SELECT COUNT(*) FROM codemap_failures")
	if err != nil || row == nil {
		return 0
	}
	return cmInt(row[0])
}

func cmPendingPath(snap string) string { return filepath.Join(snap, "codemap", "pending.json") }

// cmDictOf keeps a decoded object as Python's dict would: the first position of
// a key, the last value.
func cmDictOf(o pyObj) pyObj {
	at := map[string]int{}
	out := pyObj{}
	for _, kv := range o {
		if i, dup := at[kv.k]; dup {
			out[i].v = kv.v
			continue
		}
		at[kv.k] = len(out)
		out = append(out, kv)
	}
	return out
}

// cmReadPending is _read_pending(): the sidecar's dict, empty on any problem.
func cmReadPending(snap string) pyObj {
	raw, err := os.ReadFile(cmPendingPath(snap))
	if err != nil || !bytesValidUTF8(raw) {
		return pyObj{}
	}
	v, jerr := pyJSONLoads(string(raw))
	o, isObj := v.(pyObj)
	if jerr != nil || !isObj {
		return pyObj{}
	}
	return cmDictOf(o)
}

// cmDumpsCompact is json.dumps(v, separators=(",", ":")).
func cmDumpsCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case pyObj:
		b.WriteByte('{')
		for i, kv := range cmDictOf(x) {
			if i > 0 {
				b.WriteByte(',')
			}
			pyDumpStr(b, kv.k, true)
			b.WriteByte(':')
			cmDumpsCompact(b, kv.v)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			cmDumpsCompact(b, e)
		}
		b.WriteByte(']')
	default:
		pyDumpTo(b, v, true, false)
	}
}

// cmWritePending is _write_pending(data); OSError is swallowed.
func cmWritePending(snap string, data pyObj) {
	p := cmPendingPath(snap)
	if pyMkdir(filepath.Dir(p), 0o777) != nil {
		return
	}
	var b strings.Builder
	cmDumpsCompact(&b, data)
	tmp := cmWithSuffix(p, ".tmp")
	if os.WriteFile(tmp, []byte(b.String()), 0o666) != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

func cmUntil(data pyObj) float64 {
	v, _ := pyObjGet(data, "until")
	switch x := v.(type) {
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), 64)
		return f
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// cmLogLookup is log_lookup(command, answer_tokens, covered, root_hash=...).
func cmLogLookup(snap, command string, answerTokens int64, covered []cmCovered, rootHash string) {
	now := ptNow()
	sid := cmSessionIDFromEnv()
	cov := []any{}
	var paths []string
	for _, c := range covered {
		if len(cov) == 5 {
			break
		}
		cov = append(cov, []any{c.path, min(max(0, c.tokens), cmReadTokensCap)})
		paths = append(paths, c.path)
	}
	db, err := cmLedger(snap)
	if err != nil {
		return
	}
	var eventID int64
	_, err = db.exec("INSERT INTO codemap_events (timestamp, ts_epoch, session_id, kind, command, root_hash, "+
		"answer_tokens, covered, status) VALUES (?,?,?,?,?,?,?,?,?)",
		ptPyNowISO(time.Now()), now, sid, "lookup", prrRuneHead(command, 40), rootHash,
		answerTokens, pyDumps(cov, true, false), "pending")
	if err == nil {
		if row, qerr := db.queryRow("SELECT last_insert_rowid()"); qerr == nil && row != nil {
			eventID = cmInt(row[0])
		}
		err = db.commit()
	}
	db.close()
	if err != nil || eventID == 0 || len(cov) == 0 {
		return
	}
	data := cmReadPending(snap)
	pv, _ := pyObjGet(data, "paths")
	known, _ := pv.(pyObj)
	known = cmDictOf(known)
	for _, path := range paths {
		i := 0
		for ; i < len(known) && known[i].k != path; i++ {
		}
		if i == len(known) {
			known = append(known, pyKV{path, []any{}})
		}
		ids, isList := known[i].v.([]any)
		if !isList {
			return // .append on a non-list raises: log_lookup's caller swallows it
		}
		has := false
		for _, id := range ids {
			if n, ok := id.(json.Number); ok && string(n) == strconv.FormatInt(eventID, 10) {
				has = true
			}
		}
		if !has {
			known[i].v = append(ids, eventID)
		}
	}
	if len(known) > cmPendingMaxPaths {
		known = known[len(known)-cmPendingMaxPaths:]
	}
	until := max(cmUntil(data), now+cmFollowupWindowS)
	data = pyObjSet(data, "paths", known)
	data = pyObjSet(data, "until", until)
	cmWritePending(snap, data)
}

// cmBookSavings is _book_savings through the native read_cache savings writer.
func cmBookSavings(snap, eventType string, tokens int64, sessionID, detail string) bool {
	s, ok := prrPlanSavings(eventType, tokens, sessionID, detail)
	if !ok {
		smNoteUnmatched(eventType, "savings_price")
		return false
	}
	return s.write(snap)
}

// cmResolvePending is resolve_pending().
func cmResolvePending(snap string) {
	now := ptNow()
	db, err := cmLedger(snap)
	if err != nil {
		return
	}
	type agg struct {
		sid              string
		avoided, answers int64
	}
	var order []*agg
	bySession := map[string]*agg{}
	resolved, failed := 0, false
	rows, err := db.query("SELECT id, session_id, answer_tokens, covered FROM codemap_events "+
		"WHERE kind='lookup' AND status='pending' AND ts_epoch < ? LIMIT 500", now-cmFollowupWindowS)
	if err != nil {
		db.close()
		return
	}
	for _, r := range rows {
		eid := cmInt(r[0])
		sid := cmStr(r[1])
		raw := cmStr(r[3])
		if raw == "" {
			raw = "[]"
		}
		var cov [][]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&cov) != nil {
			cov = nil
		}
		reads, err := db.query("SELECT path FROM codemap_reads WHERE event_id=?", eid)
		if err != nil {
			failed = true
			break
		}
		read := map[string]bool{}
		for _, x := range reads {
			read[cmStr(x[0])] = true
		}
		var avoided int64
		for _, pair := range cov {
			if len(pair) != 2 {
				failed = true
				break
			}
			p, _ := pair[0].(string)
			if n, ok := pair[1].(json.Number); ok && !read[p] {
				t, _ := n.Int64()
				avoided += t
			}
		}
		if failed {
			break
		}
		if _, err := db.exec("UPDATE codemap_events SET status='resolved', avoided_tokens=?, resolved_ts=? WHERE id=?",
			avoided, now, eid); err != nil {
			failed = true
			break
		}
		if sid == "" {
			sid = "unknown"
		}
		a := bySession[sid]
		if a == nil {
			a = &agg{sid: sid}
			bySession[sid] = a
			order = append(order, a)
		}
		a.avoided += avoided
		a.answers += cmInt(r[2])
		resolved++
	}
	if failed || db.commit() != nil {
		_ = db.rollback()
		db.close()
		return
	}
	db.close()
	for _, a := range order {
		if net := a.avoided - a.answers; net > 0 {
			cmBookSavings(snap, "codemap_lookup", net, a.sid,
				"lookups resolved; avoided="+strconv.FormatInt(a.avoided, 10)+" answers="+strconv.FormatInt(a.answers, 10))
		}
	}
	if resolved > 0 || len(rows) > 0 {
		if data := cmReadPending(snap); len(data) > 0 && cmUntil(data) < now {
			_ = os.Remove(cmPendingPath(snap))
		}
	}
}

// cmLogOutlineServed is log_outline_served(file_path, file_tokens, outline_tokens, session_id).
func cmLogOutlineServed(snap, filePath string, fileTokens, outlineTokens int64, sessionID string) {
	net := max(0, fileTokens-outlineTokens)
	if db, err := cmLedger(snap); err == nil {
		if _, err := db.exec("INSERT INTO codemap_events (timestamp, ts_epoch, session_id, kind, command, answer_tokens, "+
			"covered, status, avoided_tokens) VALUES (?,?,?,?,?,?,?,?,?)",
			ptPyNowISO(time.Now()), ptNow(), sessionID, "reread_outline", "outline",
			outlineTokens, pyDumps([]any{[]any{filePath, fileTokens}}, true, false), "served", net); err == nil {
			_ = db.commit()
		}
		db.close()
	}
	if net > 0 {
		cmBookSavings(snap, "codemap_outline", net, sessionID, rdSafePath(prrBaseName(filePath))+":codemap_outline")
	}
}
