package quality

// col_tstream_windows.go: transcript_stream.records / open_transcript
// (skills/token-optimizer/scripts/_measure/transcript_stream.py:16-41, 68-154,
// 166-222) for transcripts over LARGE_BYTES. Python never reads such a file
// directly: each open_transcript call first advances a durable index in
// <snapshot>/transcript-index.db (at most PASS_BYTES and PASS_SECONDS per
// call, conversation records only, a few bulky fields dropped), then yields
// the records indexed so far, each re-encoded as
// json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n".
// In Python a long session was therefore counted over several collects, as
// the index caught up; `tokopt collect` now runs passes until the file is
// indexed (ColTSCatchUp), other readers keep one pass per open.
// colTSOpenIndexed reproduces that pass and that line stream
// (rows are streamed, not held in memory), so the readers that take a
// transcript reader run unchanged over it.
//
// Differences kept small on purpose:
//   - a line whose bytes are not UTF-8 counts as a skipped record. Python
//     decodes json.loads(bytes) with surrogatepass, so raw surrogate bytes in
//     a dropped field (toolUseResult...) would still be stored; Claude Code
//     never writes such bytes (lone surrogates come escaped, which is exact).
//   - a line json.detect_encoding reads as UTF-16/32 (a NUL in its first two
//     bytes, a UTF-16/32 BOM) counts as skipped; Python decodes it with that
//     codec, which gives a record only for a UTF-16 line inside a UTF-8 file.
//   - nesting deeper than the shared JSON parser judges (200 levels) hands
//     off: the depth of Python's RecursionError is not knowable here.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const (
	colTSPassBytes   = 64 * 1024 * 1024 // PASS_BYTES
	colTSLineBytes   = 16 * 1024 * 1024 // LINE_BYTES
	colTSPassSeconds = 1.0              // PASS_SECONDS
	colTSVersion     = "2"              // VERSION
	colTSChunkBytes  = 1024 * 1024      // CHUNK_BYTES: a read between two clock checks

	// A record is parsed in one uninterruptible step. Past the first record of
	// a pass, one this large starts only when a conservative parse rate says it
	// ends before the deadline; otherwise it opens the next pass instead.
	colTSDeferBytes          = 64 * 1024        // DEFER_BYTES
	colTSParseBytesPerSecond = 32 * 1024 * 1024 // PARSE_BYTES_PER_SECOND
)

const ColTSSchema = `
        CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, identity TEXT,
          offset INTEGER, size INTEGER, mtime INTEGER, anchor TEXT, skipped INTEGER);
        CREATE TABLE IF NOT EXISTS records(path TEXT, offset INTEGER, data TEXT,
          PRIMARY KEY(path, offset));
    `

var (
	ErrColTSResolve = errors.New("transcript path does not resolve")

	ColTSMemoMu sync.Mutex
	ColTSMemo   = map[string][2]int64{} // _FULL_LINES: resolved path -> (size, mtime_ns) fully indexed
)

// ColTSKey is str(Path(path).resolve()) for an existing file.
func ColTSKey(path string) (string, bool) {
	real, ok := platform.ResolveExisting(path)
	if ok {
		return real, true
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	return platform.ResolveExisting(abs)
}

// colTSConnect is transcript_stream._connect().
func colTSConnect() (*platform.SQLDB, error) {
	snap, ok := platform.SnapshotDir()
	if !ok {
		store.ColFail("transcript_index_snapshot_dir")
	}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return nil, err
	}
	db, err := platform.SQLConnect(filepath.Join(snap, "transcript-index.db"), 100*time.Millisecond, false)
	if err != nil {
		return nil, err
	}
	if err := db.Script(ColTSSchema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ColTSOpenIndexed is open_transcript(path) for a file over LARGE_BYTES: the
// line stream of the indexed records after one records() pass (or none, when
// this process already saw the file fully indexed and unchanged: _memo_lines).
// err != nil where open_transcript raises OSError (an unreadable file, or a
// sqlite3.Error such as a locked index).
func ColTSOpenIndexed(path string) (io.ReadCloser, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	key, ok := ColTSKey(path)
	if !ok {
		return nil, ErrColTSResolve
	}
	stamp := [2]int64{st.Size(), st.ModTime().UnixNano()}
	memo := os.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") != "0"
	if memo {
		ColTSMemoMu.Lock()
		have, hit := ColTSMemo[key]
		ColTSMemoMu.Unlock()
		if hit && have == stamp {
			// Python serves the lines it kept; they are re-read from the index here.
			snap, ok := platform.SnapshotDir()
			if !ok {
				store.ColFail("transcript_index_snapshot_dir")
			}
			if db, ok := platform.SQLConnectRO(filepath.Join(snap, "transcript-index.db"), 100*time.Millisecond); ok {
				if r, err := ColTSRows(db, key); err == nil {
					return r, nil
				}
			}
		}
	}
	db, indexed, source, err := ColTSRecordsPass(key)
	if err != nil {
		return nil, err
	}
	if ColTSCatchUp {
		db, indexed, source = colTSCatchUp(key, db, indexed, source)
	}
	if memo {
		after, err := os.Stat(path)
		if err == nil && indexed == source && source == stamp[0] &&
			after.Size() == stamp[0] && after.ModTime().UnixNano() == stamp[1] {
			ColTSMemoMu.Lock()
			ColTSMemo[key] = stamp
			ColTSMemoMu.Unlock()
		}
	}
	r, err := ColTSRows(db, key)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ColTSCatchUp makes ColTSOpenIndexed run index passes until the file is fully
// indexed instead of serving what one pass reached. `tokopt collect` (and its
// upgrade drain) set it: one pass stops at PASS_SECONDS of wall clock, so
// how much of a large transcript a collect counted depended on how busy the
// machine was, and a session that saw only a prefix of its requests left the
// rest to be claimed by a fork or resume of it (usage_request_claims is first
// come, first served), so two identical collects could bill a shared request
// to different sessions. Every pass still commits on its own, so a collect
// that is stopped keeps what it indexed. Hooks and the dashboard keep the one
// time-bounded pass per open.
var ColTSCatchUp bool

// colTSCatchUpMaxPasses bounds the catch-up loop of a file that keeps growing
// or keeps a pass from advancing; each pass covers up to PASS_BYTES.
const colTSCatchUpMaxPasses = 4096

// colTSCatchUp runs further records passes over key after the one that
// returned (db, indexed, source) until a pass reports the whole file indexed.
// It stops early, serving the last pass that succeeded, when a pass fails or
// advances nothing (another process holds the index).
func colTSCatchUp(key string, db *platform.SQLDB, indexed, source int64) (*platform.SQLDB, int64, int64) {
	for i := 0; indexed < source && i < colTSCatchUpMaxPasses; i++ {
		next, nIndexed, nSource, err := ColTSRecordsPass(key)
		if err != nil {
			break
		}
		db.Close()
		progressed := nIndexed > indexed || nSource != source
		db, indexed, source = next, nIndexed, nSource
		if !progressed {
			break
		}
	}
	return db, indexed, source
}

// ColTSRecordsPass is the indexing half of records(path): it returns the open
// connection (the cursor runs on it) and info's indexed/source bytes.
func ColTSRecordsPass(key string) (db *platform.SQLDB, indexed, source int64, err error) {
	db, err = colTSConnect()
	if err != nil {
		return nil, 0, 0, err
	}
	// conn, not the named result: an error return sets db to nil before the
	// deferred close runs, which leaked the connection (and the read
	// transaction of a pass that found the index locked).
	conn, keep := db, false
	defer func() {
		if !keep {
			conn.Close() // an open transaction rolls back
		}
	}()
	f, err := os.Open(key)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	st, err := os.Stat(key)
	if err != nil {
		return nil, 0, 0, err
	}
	dev, ino, ok := ColTSStatIdentity(key)
	if !ok {
		return nil, 0, 0, ErrColTSResolve
	}
	identity := colTSVersion + ":" + dev + ":" + ino
	size, mtime := st.Size(), st.ModTime().UnixNano()
	if colTSFullyIndexed(db, f, key, identity, size, mtime) {
		keep = true // the read transaction stays open: the cursor reads that snapshot
		return db, size, size, nil
	}
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		if !platform.IsLockedOrBusy(err) {
			return nil, 0, 0, err
		}
		// Another writer holds the index: a pass of another process, or the
		// daily prune's one-time VACUUM (many seconds). In WAL its last commit
		// is still readable: serve the records indexed so far, as a pass that
		// advanced nothing would, when they are still this file's. Its files
		// row is unchanged, so needs_resume still says the file is incomplete.
		if db.Begin("BEGIN") != nil {
			return nil, 0, 0, err
		}
		offset, _, _, restart, rerr := colTSResumePoint(db, f, key, identity, size, mtime)
		if rerr != nil {
			return nil, 0, 0, rerr
		}
		if restart {
			return nil, 0, 0, err // stale rows: the busy error, as before
		}
		keep = true // the read transaction stays open: the cursor reads that snapshot
		return db, offset, size, nil
	}
	offset, skipped, identity, restart, err := colTSResumePoint(db, f, key, identity, size, mtime)
	if err != nil {
		return nil, 0, 0, err
	}
	if restart {
		offset, skipped = 0, 0
		if _, err := db.Exec("DELETE FROM records WHERE path=?", key); err != nil {
			return nil, 0, 0, err
		}
	}
	ins, _, err := db.C.Prepare("INSERT OR REPLACE INTO records VALUES (?,?,?)")
	if err != nil {
		return nil, 0, 0, platform.SQLErr(err)
	}
	defer ins.Close()
	insert := func(start int64, data string) error {
		if err := ins.BindText(1, key); err != nil {
			return platform.SQLErr(err)
		}
		if err := ins.BindInt64(2, start); err != nil {
			return platform.SQLErr(err)
		}
		if err := ins.BindText(3, data); err != nil {
			return platform.SQLErr(err)
		}
		ins.Step()
		err := ins.Err()
		if rerr := ins.Reset(); err == nil && rerr != nil {
			err = rerr
		}
		return platform.SQLErr(err)
	}

	lr := &colTSLineReader{f: f, pos: offset}
	// A saved offset follows a line end, except inside an oversized record
	// that a slow pass could not finish skipping: skipping resumes there.
	draining := false
	if offset > 0 {
		var prev [1]byte
		if _, err := f.ReadAt(prev[:], offset-1); err != nil {
			return nil, 0, 0, err
		}
		draining = prev[0] != '\n'
	}
	stop := min(size, offset+colTSPassBytes)
	deadline := time.Now().Add(time.Duration(colTSPassSeconds * float64(time.Second)))
	progressed := false
	for lr.pos < stop && (time.Now().Before(deadline) || !progressed) {
		first := !progressed
		progressed = true
		start := lr.pos
		if draining {
			// Already counted as skipped. The position reached is kept, so
			// every pass advances however slow the storage is.
			done, err := lr.drain(deadline)
			if err != nil {
				return nil, 0, 0, err
			}
			draining, offset = !done, lr.pos
			if draining {
				break
			}
			continue
		}
		lineDeadline := deadline
		if first {
			lineDeadline = time.Time{} // the first record of a pass always lands
		}
		line, err := lr.line(lineDeadline)
		if err != nil {
			return nil, 0, 0, err
		}
		if len(line) == 0 {
			break
		}
		endsNL := len(line) > 0 && line[len(line)-1] == '\n'
		if len(line) > colTSLineBytes {
			// A pathological single record is explicit missing coverage.
			skipped++
			done, err := lr.drain(deadline)
			if err != nil {
				return nil, 0, 0, err
			}
			draining, offset = !done, lr.pos
			if draining {
				break
			}
			continue
		} else if !endsNL {
			lr.pos = start
			break
		} else if !first && len(line) > colTSDeferBytes &&
			time.Now().Add(time.Duration(float64(len(line))/colTSParseBytesPerSecond*float64(time.Second))).After(deadline) {
			// Its parse would overrun the slice: it opens the next one instead.
			lr.pos = start
			break
		} else {
			data, status := colTSProjectLine(line)
			switch status {
			case colTSStored:
				if err := insert(start, data); err != nil {
					return nil, 0, 0, err
				}
			case colTSSkipped:
				skipped++
			}
		}
		offset = lr.pos
	}
	anchor, err := colTSAnchor(f, offset)
	if err != nil {
		return nil, 0, 0, err
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO files VALUES (?,?,?,?,?,?,?)",
		key, identity, offset, size, mtime, anchor, skipped); err != nil {
		return nil, 0, 0, err
	}
	if err := db.Commit(); err != nil {
		return nil, 0, 0, err
	}
	keep = true
	return db, offset, size, nil
}

// colTSFullyIndexed looks, in a deferred read transaction, for the case where
// a pass would add nothing: the files row resumes at the end of the file and
// already holds this size and mtime (so the pass would run no loop iteration
// and rewrite the same row: same identity spelling, offset, size, mtime,
// anchor and skipped). Then it returns true with that read transaction still
// open, and the caller serves the records without taking the write lock or
// committing. Any other answer, an error included, rolls the read back and the
// caller runs the pass as before, which reads the row again under BEGIN
// IMMEDIATE.
func colTSFullyIndexed(db *platform.SQLDB, f *os.File, key, identity string, size, mtime int64) bool {
	if db.Begin("BEGIN") != nil {
		return false
	}
	offset, _, _, restart, err := colTSResumePoint(db, f, key, identity, size, mtime)
	if err == nil && !restart && offset == size {
		row, err := db.QueryRow("SELECT 1 FROM files WHERE path=? AND typeof(size)='integer' AND size=? "+
			"AND typeof(mtime)='integer' AND mtime=?", key, size, mtime)
		if err == nil && row != nil {
			return true
		}
	}
	_ = db.Rollback()
	return false
}

// colTSResumePoint reads key's files row (inside the caller's transaction)
// and says where a pass resumes: restart when there is no row or it no longer
// describes this file (another identity, a shorter file, another anchor, a
// rewrite of the same size). identity comes back as the row spells it.
func colTSResumePoint(db *platform.SQLDB, f *os.File, key, identity string, size, mtime int64) (offset, skipped int64, id string, restart bool, err error) {
	row, err := db.QueryRow("SELECT identity,offset,size,mtime,anchor,skipped FROM files WHERE path=?", key)
	if err != nil {
		return 0, 0, identity, false, err
	}
	if row == nil {
		return 0, 0, identity, true, nil
	}
	stored, isStr := row[0].(string)
	same := isStr && stored == identity
	if isStr && !same {
		// Another CPython stat path may spell the same file differently
		// (ColTSIdentities); keep its spelling so neither side restarts.
		if ids, ok := ColTSIdentities(key); ok {
			for _, id := range ids {
				if id == stored {
					same, identity = true, stored
					break
				}
			}
		}
	}
	if !same {
		return 0, 0, identity, true, nil
	}
	off, ok := row[1].(int64)
	if !ok {
		store.ColFail("transcript_index_offset_type") // a float seeks with TypeError, None compares with TypeError
	}
	switch {
	case off > size:
		return 0, 0, identity, true, nil
	case off < 0:
		store.ColFail("transcript_index_offset_negative") // read(-n) hashes the whole file
	}
	anchor, err := colTSAnchor(f, off)
	if err != nil {
		return 0, 0, identity, false, err
	}
	if stored, isStr := row[4].(string); !isStr || stored != anchor || (ColCtdEqDB(row[2], size) && !ColCtdEqDB(row[3], mtime)) {
		return 0, 0, identity, true, nil
	}
	sk, ok := row[5].(int64)
	if !ok {
		store.ColFail("transcript_index_skipped_type")
	}
	return off, sk, identity, false, nil
}

// colTSAnchor is _anchor(handle, offset): sha256 of the (up to) 4096 bytes before offset.
func colTSAnchor(f *os.File, offset int64) (string, error) {
	buf := make([]byte, min(offset, 4096))
	n, err := f.ReadAt(buf, max(0, offset-4096))
	if err != nil && err != io.EOF {
		return "", err
	}
	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:]), nil
}

// colTSLineReader is the pass's binary file handle: readline(size) and tell/seek.
type colTSLineReader struct {
	f      *os.File
	buf    []byte
	bufPos int64
	pos    int64
}

// readline is handle.readline(limit): up to and including "\n", at most limit bytes.
func (r *colTSLineReader) readline(limit int) ([]byte, error) {
	var out []byte
	for len(out) < limit {
		if r.pos < r.bufPos || r.pos >= r.bufPos+int64(len(r.buf)) {
			if cap(r.buf) == 0 {
				r.buf = make([]byte, 0, 1<<20)
			}
			n, err := r.f.ReadAt(r.buf[:cap(r.buf)], r.pos)
			r.buf, r.bufPos = r.buf[:n], r.pos
			if n == 0 {
				if err != nil && err != io.EOF {
					return nil, err
				}
				break
			}
		}
		chunk := r.buf[r.pos-r.bufPos:]
		take := min(len(chunk), limit-len(out))
		if i := bytes.IndexByte(chunk[:take], '\n'); i >= 0 {
			out = append(out, chunk[:i+1]...)
			r.pos += int64(i + 1)
			return out, nil
		}
		out = append(out, chunk[:take]...)
		r.pos += int64(take)
	}
	return out, nil
}

// line is _line(handle, deadline): one line of at most LINE_BYTES + 1 bytes,
// read in CHUNK_BYTES pieces. Past a non-zero deadline the read stops early
// and the line comes back unended.
func (r *colTSLineReader) line(deadline time.Time) ([]byte, error) {
	var out []byte
	for len(out) <= colTSLineBytes {
		chunk, err := r.readline(min(colTSChunkBytes, colTSLineBytes+1-len(out)))
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if len(chunk) == 0 || chunk[len(chunk)-1] == '\n' || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			break
		}
	}
	return out, nil
}

// drain is _drain(handle, deadline): skip to just past the next line end;
// false when time or input ran out first.
func (r *colTSLineReader) drain(deadline time.Time) (bool, error) {
	for {
		chunk, err := r.readline(65536)
		if err != nil {
			return false, err
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			return true, nil
		}
		if len(chunk) == 0 || !time.Now().Before(deadline) {
			return false, nil
		}
	}
}

const (
	colTSNone    = iota // not a dict, or _project returned None: nothing stored, not skipped
	colTSStored         // INSERT OR REPLACE the data
	colTSSkipped        // (ValueError, UnicodeError, RecursionError): skipped += 1
)

var colTSBOMs = [][]byte{{0x00, 0x00, 0xFE, 0xFF}, {0xFF, 0xFE}, {0xFE, 0xFF}}

// colTSProjectLine is the body of records()'s loop for one complete line:
// json.loads(line), _project(record), json.dumps(compact, ensure_ascii=False).
func colTSProjectLine(line []byte) (string, int) {
	b := line
	if bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}) {
		b = b[3:] // utf-8-sig
	} else {
		for _, bom := range colTSBOMs {
			if bytes.HasPrefix(b, bom) {
				return "", colTSSkipped
			}
		}
		if len(b) >= 2 && (b[0] == 0 || b[1] == 0) {
			return "", colTSSkipped // detect_encoding picks UTF-16/32
		}
	}
	if !utf8.Valid(b) {
		return "", colTSSkipped
	}
	v, err := ColTSLoads(string(b))
	if err == pyx.ErrPyJSONUnsure {
		store.ColFail("transcript_index_deep_json")
	}
	if err != nil {
		return "", colTSSkipped
	}
	rec, ok := v.(pyx.Dict)
	if !ok {
		return "", colTSNone
	}
	compact := colTSProject(rec)
	if compact == nil {
		return "", colTSNone
	}
	if ColTSHasSurrogate(compact) {
		return "", colTSSkipped // sqlite3 cannot encode a lone surrogate (UnicodeEncodeError)
	}
	return pyx.Dumps(compact, false, false), colTSStored
}

// ColTSLoads is json.loads(str) keeping a lone surrogate escape as its WTF-8
// bytes and reading an int over 4300 digits as the ValueError it raises.
func ColTSLoads(s string) (any, error) {
	p := &pyx.JSONParser{S: []rune(s), Wtf8: true}
	p.Ws()
	v, err := p.Value()
	if err != nil {
		return nil, err
	}
	p.Ws()
	if p.I != len(p.S) {
		return nil, pyx.ErrPyJSONDecode
	}
	return v, nil
}

// colTSProject is _project(record).
func colTSProject(rec pyx.Dict) pyx.Dict {
	conversation := false
	if t, ok := pyx.DictGetOr(rec, "type", nil).(string); ok {
		switch t {
		case "assistant", "user", "system", "attachment", "tool_result":
			conversation = true
		}
	}
	if !conversation {
		if !pyx.PtQTruthy(pyx.DictGetOr(rec, "timestamp", nil)) {
			return nil
		}
		out := pyx.Dict{}
		for _, k := range []string{"type", "timestamp", "isSidechain", "version", "slug"} {
			if v, has := pyx.DictGet(rec, k); has {
				out = append(out, pyx.DictItem{K: k, V: v})
			}
		}
		return out
	}
	out := make(pyx.Dict, 0, len(rec))
	for _, kv := range rec {
		switch kv.K {
		case "toolUseResult", "snapshot", "fileHistorySnapshot", "data":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ColTSHasSurrogate: a WTF-8 encoded surrogate (ED A0..BF ..) in any key or string.
func ColTSHasSurrogate(v any) bool {
	has := func(s string) bool {
		for i := 0; i+1 < len(s); i++ {
			if s[i] == 0xED && s[i+1] >= 0xA0 && s[i+1] <= 0xBF {
				return true
			}
		}
		return false
	}
	switch x := v.(type) {
	case string:
		return has(x)
	case pyx.Dict:
		for _, kv := range x {
			if has(kv.K) || ColTSHasSurrogate(kv.V) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if ColTSHasSurrogate(e) {
				return true
			}
		}
	}
	return false
}

// ColTSReader streams `SELECT data FROM records WHERE path=? ORDER BY offset`,
// each row as its _indexed_lines line (raw: the stored text as it is, as
// binary_lines yields it).
type ColTSReader struct {
	db   *platform.SQLDB
	st   *sqlite3.Stmt
	line []byte
	off  int
	done bool
	Raw  bool
}

func ColTSRows(db *platform.SQLDB, key string) (io.ReadCloser, error) {
	st, _, err := db.C.Prepare("SELECT data FROM records WHERE path=? ORDER BY offset")
	if err != nil {
		db.Close()
		return nil, platform.SQLErr(err)
	}
	if err := st.BindText(1, key); err != nil {
		st.Close()
		db.Close()
		return nil, platform.SQLErr(err)
	}
	return &ColTSReader{db: db, st: st}, nil
}

func (r *ColTSReader) Read(p []byte) (int, error) {
	for r.off >= len(r.line) {
		if r.done {
			return 0, io.EOF
		}
		if !r.st.Step() {
			if r.st.Err() != nil {
				store.ColFail("transcript_index_read") // sqlite3.Error inside the reader's loop
			}
			r.done = true
			continue
		}
		if r.st.ColumnType(0) != sqlite3.TEXT {
			store.ColFail("transcript_index_record_type")
		}
		if r.Raw {
			text := r.st.ColumnText(0)
			if !utf8.ValidString(text) {
				store.ColFail("transcript_index_record_utf8") // sqlite3 cannot decode the column
			}
			r.line = append(append(r.line[:0], text...), '\n')
		} else {
			r.line = append(colTSCompact(r.line[:0], r.st.ColumnText(0)), '\n')
		}
		r.off = 0
	}
	n := copy(p, r.line[r.off:])
	r.off += n
	return n, nil
}

func (r *ColTSReader) Close() error {
	if r.st != nil {
		r.st.Close()
		r.st = nil
	}
	r.db.Close()
	return nil
}

// colTSCompact appends json.dumps(json.loads(data), ensure_ascii=False,
// separators=(",", ":")). data is json.dumps(compact, ensure_ascii=False)
// output, so only the ", " and ": " separators outside strings change; any
// other shape takes the full decode and encode.
func colTSCompact(dst []byte, data string) []byte {
	start := len(dst)
	inStr := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inStr {
			dst = append(dst, c)
			switch c {
			case '\\':
				if i+1 < len(data) {
					i++
					dst = append(dst, data[i])
				}
			case '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case ',', ':':
			if i+1 >= len(data) || data[i+1] != ' ' {
				return colTSCompactSlow(dst[:start], data)
			}
			dst = append(dst, c)
			i++
			continue
		case ' ', '\t', '\n', '\r':
			return colTSCompactSlow(dst[:start], data)
		}
		dst = append(dst, c)
	}
	if inStr || !utf8.Valid(dst[start:]) {
		return colTSCompactSlow(dst[:start], data)
	}
	return dst
}

func colTSCompactSlow(dst []byte, data string) []byte {
	if !utf8.ValidString(data) {
		store.ColFail("transcript_index_record_utf8") // sqlite3 cannot decode the column
	}
	v, err := pyx.Loads(data)
	if err != nil {
		store.ColFail("transcript_index_record_json")
	}
	var b strings.Builder
	colTSDumpCompact(&b, v)
	return append(dst, b.String()...)
}

// colTSDumpCompact is json.dumps(v, ensure_ascii=False, separators=(",", ":")).
func colTSDumpCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			colTSDumpCompact(b, e)
		}
		b.WriteByte(']')
	case pyx.Dict:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pyx.DumpStr(b, kv.K, false)
			b.WriteByte(':')
			colTSDumpCompact(b, kv.V)
		}
		b.WriteByte('}')
	case nil, bool, string, float64, json.Number:
		pyx.DumpTo(b, x, false, false)
	default:
		store.ColFail("transcript_index_record_value")
	}
}
