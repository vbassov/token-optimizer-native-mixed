package codemap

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
		if v := pyx.StripSpace(os.Getenv(k)); v != "" {
			return codesum.PrrRuneHead(v, 80)
		}
	}
	return "unknown"
}

// cmLedger is codemap_ledger._connect(): trends.db with the ledger tables.
func cmLedger(snap string) (*platform.SQLDB, error) {
	if err := store.MkdirLeafMode(snap, 0o777); err != nil {
		return nil, err
	}
	db, err := platform.SQLConnect(filepath.Join(snap, "trends.db"), 3*time.Second, false)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*platform.SQLDB, error) {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA busy_timeout=3000"); err != nil {
		return fail(err)
	}
	if err := db.Script(PrrCodemapSchema); err != nil {
		return fail(err)
	}
	rows, err := db.Query("PRAGMA table_info(codemap_failures)")
	if err != nil {
		return fail(err)
	}
	cols := map[string]bool{}
	for _, r := range rows {
		cols[cmStr(r[1])] = true
	}
	for _, c := range []string{"stage", "code"} {
		if !cols[c] {
			if _, err := db.Exec("ALTER TABLE codemap_failures ADD COLUMN " + c + " TEXT"); err != nil {
				return fail(err)
			}
		}
	}
	return db, nil
}

// cmLogFailure is log_failure(stage, code).
func cmLogFailure(stage, code string) {
	snap, ok := platform.SnapshotDir()
	if !ok {
		return
	}
	db, err := cmLedger(snap)
	if err != nil {
		return
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO codemap_failures (ts_epoch, stage, code) VALUES (?, ?, ?)",
		platform.Now(), codesum.PrrRuneHead(stage, 32), codesum.PrrRuneHead(code, 64)); err == nil {
		_ = db.Commit()
	}
}

// cmFailureCount is failure_count().
func cmFailureCount() int64 {
	snap, ok := platform.SnapshotDir()
	if !ok {
		return 0
	}
	db, err := cmLedger(snap)
	if err != nil {
		return 0
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT COUNT(*) FROM codemap_failures")
	if err != nil || row == nil {
		return 0
	}
	return cmInt(row[0])
}

func cmPendingPath(snap string) string { return filepath.Join(snap, "codemap", "pending.json") }

// cmDictOf keeps a decoded object as Python's dict would: the first position of
// a key, the last value.
func cmDictOf(o pyx.Dict) pyx.Dict {
	at := map[string]int{}
	out := pyx.Dict{}
	for _, kv := range o {
		if i, dup := at[kv.K]; dup {
			out[i].V = kv.V
			continue
		}
		at[kv.K] = len(out)
		out = append(out, kv)
	}
	return out
}

// cmReadPending is _read_pending(): the sidecar's dict, empty on any problem.
func cmReadPending(snap string) pyx.Dict {
	raw, err := os.ReadFile(cmPendingPath(snap))
	if err != nil || !checkpoint.BytesValidUTF8(raw) {
		return pyx.Dict{}
	}
	v, jerr := pyx.Loads(string(raw))
	o, isObj := v.(pyx.Dict)
	if jerr != nil || !isObj {
		return pyx.Dict{}
	}
	return cmDictOf(o)
}

// DumpsCompact is json.dumps(v, separators=(",", ":")).
func DumpsCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case pyx.Dict:
		b.WriteByte('{')
		for i, kv := range cmDictOf(x) {
			if i > 0 {
				b.WriteByte(',')
			}
			pyx.DumpStr(b, kv.K, true)
			b.WriteByte(':')
			DumpsCompact(b, kv.V)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			DumpsCompact(b, e)
		}
		b.WriteByte(']')
	default:
		pyx.DumpTo(b, v, true, false)
	}
}

// cmWritePending is _write_pending(data); OSError is swallowed.
func cmWritePending(snap string, data pyx.Dict) {
	p := cmPendingPath(snap)
	if store.MkdirLeafMode(filepath.Dir(p), 0o777) != nil {
		return
	}
	var b strings.Builder
	DumpsCompact(&b, data)
	_ = platform.WriteStringAtomic(p, b.String(), 0o666)
}

func cmUntil(data pyx.Dict) float64 {
	v, _ := pyx.DictGet(data, "until")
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
	now := platform.Now()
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
	_, err = db.Exec("INSERT INTO codemap_events (timestamp, ts_epoch, session_id, kind, command, root_hash, "+
		"answer_tokens, covered, status) VALUES (?,?,?,?,?,?,?,?,?)",
		pyx.PyNowISO(time.Now()), now, sid, "lookup", codesum.PrrRuneHead(command, 40), rootHash,
		answerTokens, pyx.Dumps(cov, true, false), "pending")
	if err == nil {
		if row, qerr := db.QueryRow("SELECT last_insert_rowid()"); qerr == nil && row != nil {
			eventID = cmInt(row[0])
		}
		err = db.Commit()
	}
	db.Close()
	if err != nil || eventID == 0 || len(cov) == 0 {
		return
	}
	data := cmReadPending(snap)
	pv, _ := pyx.DictGet(data, "paths")
	known, _ := pv.(pyx.Dict)
	known = cmDictOf(known)
	for _, path := range paths {
		i := 0
		for ; i < len(known) && known[i].K != path; i++ {
		}
		if i == len(known) {
			known = append(known, pyx.DictItem{K: path, V: []any{}})
		}
		ids, isList := known[i].V.([]any)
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
			known[i].V = append(ids, eventID)
		}
	}
	if len(known) > cmPendingMaxPaths {
		known = known[len(known)-cmPendingMaxPaths:]
	}
	until := max(cmUntil(data), now+cmFollowupWindowS)
	data = quality.JsonObjSet(data, "paths", known)
	data = quality.JsonObjSet(data, "until", until)
	cmWritePending(snap, data)
}

// cmBookSavings is _book_savings through the native read_cache savings writer.
func cmBookSavings(snap, eventType string, tokens int64, sessionID, detail string) bool {
	s, ok := PrrPlanSavings(eventType, tokens, sessionID, detail)
	if !ok {
		codesum.SmNoteUnmatched(eventType, "savings_price")
		return false
	}
	return Write(s, snap)
}

// cmResolvePending is resolve_pending().
func cmResolvePending(snap string) {
	now := platform.Now()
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
	rows, err := db.Query("SELECT id, session_id, answer_tokens, covered FROM codemap_events "+
		"WHERE kind='lookup' AND status='pending' AND ts_epoch < ? LIMIT 500", now-cmFollowupWindowS)
	if err != nil {
		db.Close()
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
		reads, err := db.Query("SELECT path FROM codemap_reads WHERE event_id=?", eid)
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
		if _, err := db.Exec("UPDATE codemap_events SET status='resolved', avoided_tokens=?, resolved_ts=? WHERE id=?",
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
	if failed || db.Commit() != nil {
		_ = db.Rollback()
		db.Close()
		return
	}
	db.Close()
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

// LogOutlineServed is log_outline_served(file_path, file_tokens, outline_tokens, session_id).
// Only the Read hook calls it: unlike cmLedger's 3 s busy wait, which its 0.75 s
// deadline would cut off, the row waits store.TrendsHookBusy and is queued for
// collect while trends.db stays locked.
func LogOutlineServed(snap, filePath string, fileTokens, outlineTokens int64, sessionID string) {
	net := max(0, fileTokens-outlineTokens)
	if store.MkdirLeafMode(snap, 0o777) == nil {
		store.TrendsWriteOrSpool(filepath.Join(snap, "trends.db"), &store.TrendsRow{Table: "codemap_events",
			Cols: []string{"timestamp", "ts_epoch", "session_id", "kind", "command", "answer_tokens", "covered",
				"status", "avoided_tokens"},
			Vals: []any{pyx.PyNowISO(time.Now()), platform.Now(), sessionID, "reread_outline", "outline",
				outlineTokens, pyx.Dumps([]any{[]any{filePath, fileTokens}}, true, false), "served", net}})
	}
	if net > 0 {
		cmBookSavings(snap, "codemap_outline", net, sessionID, redact.SafePath(codesum.PrrBaseName(filePath))+":codemap_outline")
	}
}
