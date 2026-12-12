package store

// trends_spool.go: the durable fallback for hook writes to trends.db (audit
// D1). A hook whose write finds trends.db locked past its busy wait (collect
// holds the write lock while it commits a transcript) queues the row as
// <snap>/trends-spool/<id>.pending (.pending2 for a guarded row) instead of
// dropping it. collect replays
// the queue into trends.db (TrendsSpoolDrain), exactly once: in one
// transaction a receipt keyed by the file's id is inserted (INSERT OR IGNORE)
// and the row is written only when the receipt is new; the file is removed
// after the commit, the receipt once the file is gone. A crash between the
// commit and the removal leaves a receipt that makes the next drain skip the
// row and remove the file. A .pending3 row keeps its receipt in its own table
// (trendsReceiptsV3) and is idempotent besides (trendsSpoolV3Tables).
//
// The queue is the same pattern as the session-store spool (pt_store.go):
// a uuid-named file written as <id>.<pid>.writing and renamed to <id>.pending.
// It is not that spool: those events go into the per-session store, these
// into trends.db tables, through TrendsTables only.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	trendsSpoolDirName = "trends-spool"
	// trendsSpoolMax caps the queue: past it a row is dropped, as every row
	// was before the spool (a trends.db that stays locked or broken must not
	// fill the disk).
	trendsSpoolMax = 5000
	// TrendsSpoolDrainBudget bounds one drain inside collect.
	TrendsSpoolDrainBudget = 500 * time.Millisecond
	// trendsSpoolBatch rows share one drain transaction (each one short).
	trendsSpoolBatch = 64
	// A queued row is <id>.pending, or <id>.pending2 when it has a Guard: a
	// tokopt from before guards reads only .pending files and would drop the
	// unknown field and write the row unguarded (a second resume_lean credit
	// while an update rolls out). It skips .pending2 files and leaves them in
	// place for a newer drain.
	trendsSpoolExt        = ".pending"
	trendsSpoolGuardedExt = ".pending2"
	// <id>.pending3 is a row a 6.1.0 drain cannot replay (a Then follow-up, a
	// table of trendsSpoolV3Tables): that drain reads .pending2 too and would
	// remove it as foreign, so it gets a name no older drain reads.
	trendsSpoolV3Ext = ".pending3"
)

// trendsSpoolExts are the queued-row names, oldest first.
var trendsSpoolExts = []string{trendsSpoolExt, trendsSpoolGuardedExt, trendsSpoolV3Ext}

// The receipt tables. A 6.1.0 sweep, still run by sessions that started before
// an update, deletes a trends_spool_receipts row whose .pending / .pending2
// file is gone; it knows no .pending3, so it would delete the receipt of a
// committed .pending3 row whose file stayed (os.Remove refused by an
// antivirus, a process killed before it), and the next drain would replay it.
// .pending3 receipts live in a table no 6.1.0 binary reads.
const (
	trendsReceipts   = "trends_spool_receipts"
	trendsReceiptsV3 = "trends_spool_receipts_v3"
)

var trendsReceiptTables = []string{trendsReceipts, trendsReceiptsV3}

// trendsReceiptTable is the receipt table of a queued file's name.
func trendsReceiptTable(name string) string {
	if strings.HasSuffix(name, trendsSpoolV3Ext) {
		return trendsReceiptsV3
	}
	return trendsReceipts
}

// TrendsSpoolID is the record id of a queued file's name; ok=false for a
// name that is not a queued row.
func TrendsSpoolID(name string) (id string, ok bool) {
	for _, ext := range trendsSpoolExts {
		if id, ok := strings.CutSuffix(name, ext); ok && id != "" {
			return id, true
		}
	}
	return "", false
}

// trendsSpoolPending counts the queued files in dir.
func trendsSpoolPending(dir string) int {
	names, _ := os.ReadDir(dir)
	n := 0
	for _, en := range names {
		if _, ok := TrendsSpoolID(en.Name()); ok {
			n++
		}
	}
	return n
}

// TrendsRow is one row a hook writes to a table of TrendsTables.
type TrendsRow struct {
	Table string
	Cols  []string
	Vals  []any // nil, string, int64 or float64
	// Unique: write the row only when no row has the same values in these
	// columns (nudge_followthrough's NOT EXISTS). OrIgnore: INSERT OR IGNORE,
	// the table's key decides.
	Unique   []string
	OrIgnore bool
	// Guard names a trendsGuards condition: the row is written only when no
	// row matches it (a NOT EXISTS that Unique cannot spell).
	Guard string
	// Then names a trendsThens statement run after the row is inserted, in
	// the same savepoint: both land or neither does.
	Then string
}

// trendsThen is a follow-up statement for a row of table. Its SQL is code,
// never read from a spool file; args name the row's columns that bind the "?".
type trendsThen struct {
	table, sql string
	args       []string
}

var trendsThens = map[string]trendsThen{
	// codemap_ledger.note_read: each codemap_reads row counts on its lookup event.
	"codemap_reads_after": {"codemap_reads", "UPDATE codemap_events SET reads_after=reads_after+1 WHERE id=?",
		[]string{"event_id"}},
}

// spoolExt is the name a queued r gets: the oldest one every drain that reads
// it can replay it under.
func (r *TrendsRow) spoolExt() string {
	switch {
	case r.Then != "" || trendsSpoolV3Tables[r.Table]:
		return trendsSpoolV3Ext
	case r.Guard != "":
		return trendsSpoolGuardedExt
	}
	return trendsSpoolExt
}

// trendsGuard is a NOT EXISTS condition on table. Its SQL is code, never read
// from a spool file; args name the row's columns whose values bind the "?".
type trendsGuard struct {
	table, where string
	args         []string
}

var trendsGuards = map[string]trendsGuard{
	// _log_savings_event for resume_lean: one row per resumed session, whichever
	// column a prior row named it in.
	"resume_lean_once": {"savings_events", "event_type = 'resume_lean' AND (session_id = ? OR session_uuid = ?)",
		[]string{"session_id", "session_id"}},
}

// trendsSpoolRec is a .pending file.
type trendsSpoolRec struct {
	ID       string           `json:"id"`
	Table    string           `json:"table"`
	Cols     []string         `json:"cols"`
	Vals     []trendsSpoolVal `json:"vals"`
	Unique   []string         `json:"unique,omitempty"`
	OrIgnore bool             `json:"or_ignore,omitempty"`
	Guard    string           `json:"guard,omitempty"`
	Then     string           `json:"then,omitempty"`
}

// trendsSpoolVal keeps a value's SQLite type: "n" NULL, "i" integer, "f" real,
// "s" text (JSON numbers alone would turn 3.0 into 3).
type trendsSpoolVal struct {
	T string `json:"t"`
	V string `json:"v,omitempty"`
}

func TrendsSpoolDir(snap string) string { return filepath.Join(snap, trendsSpoolDirName) }

// trendsIdent: a table or column name that may be spliced into SQL.
func trendsIdent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c == '_' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// valid says whether r names a known table with plain column names and one
// value per column.
func (r *TrendsRow) valid() bool {
	if _, ok := TrendsTables[r.Table]; !ok || len(r.Cols) == 0 || len(r.Cols) != len(r.Vals) {
		return false
	}
	seen := map[string]bool{}
	for _, c := range r.Cols {
		if !trendsIdent(c) || seen[c] {
			return false
		}
		seen[c] = true
	}
	for _, c := range r.Unique {
		if !seen[c] {
			return false
		}
	}
	if r.Guard != "" {
		g, ok := trendsGuards[r.Guard]
		if !ok || g.table != r.Table {
			return false
		}
		for _, c := range g.args {
			if !seen[c] {
				return false
			}
		}
	}
	if r.Then != "" {
		th, ok := trendsThens[r.Then]
		if !ok || th.table != r.Table {
			return false
		}
		for _, c := range th.args {
			if !seen[c] {
				return false
			}
		}
	}
	return true
}

// uniqueCols are the columns whose values no existing row may share for r to
// be written: r.Unique, or every column of a row of trendsSpoolV3Tables (those
// are idempotent, so a replayed .pending3 file is harmless).
func (r *TrendsRow) uniqueCols() []string {
	if len(r.Unique) == 0 && trendsSpoolV3Tables[r.Table] {
		return r.Cols
	}
	return r.Unique
}

// trendsColVal is the row's value for column c.
func (r *TrendsRow) colVal(c string) any {
	for i, name := range r.Cols {
		if name == c {
			return r.Vals[i]
		}
	}
	return nil
}

// trendsInsertRow inserts r (no commit). cols, when not nil, is the table's
// columns: a column the table lacks is left out (a fail-open writer on a table
// whose ALTER failed). The caller has ensured the table.
func trendsInsertRow(db *platform.SQLDB, r *TrendsRow, cols map[string]bool) error {
	if !r.valid() {
		return errTrendsUnknownTable
	}
	var names, marks []string
	var args []any
	for i, c := range r.Cols {
		if cols != nil && !cols[c] {
			continue
		}
		names = append(names, c)
		marks = append(marks, "?")
		args = append(args, r.Vals[i])
	}
	verb := "INSERT INTO "
	if r.OrIgnore {
		verb = "INSERT OR IGNORE INTO "
	}
	sql := verb + r.Table + " (" + strings.Join(names, ", ") + ") "
	unique := r.uniqueCols()
	if len(unique) == 0 && r.Guard == "" {
		sql += "VALUES (" + strings.Join(marks, ", ") + ")"
	} else {
		var conds []string
		for _, u := range unique {
			for i, c := range r.Cols {
				if c == u {
					conds = append(conds, u+" IS ?")
					args = append(args, r.Vals[i])
				}
			}
		}
		if r.Guard != "" {
			g := trendsGuards[r.Guard] // valid() checked it
			conds = append(conds, "("+g.where+")")
			for _, c := range g.args {
				args = append(args, r.colVal(c))
			}
		}
		sql += "SELECT " + strings.Join(marks, ", ") + " WHERE NOT EXISTS (SELECT 1 FROM " + r.Table +
			" WHERE " + strings.Join(conds, " AND ") + ")"
	}
	if r.Then == "" {
		_, err := db.Exec(sql, args...)
		return err
	}
	// The row and its follow-up: a savepoint inside the caller's transaction
	// (opened here when none is), so a failure undoes both and the caller
	// judges the error as for a plain row.
	if !db.InTransaction() {
		if err := db.Begin("BEGIN"); err != nil {
			return err
		}
	}
	if err := db.Begin("SAVEPOINT trends_row"); err != nil {
		return err
	}
	n, err := db.Exec(sql, args...)
	if err == nil && n > 0 {
		th := trendsThens[r.Then] // valid() checked it
		targs := make([]any, len(th.args))
		for i, c := range th.args {
			targs[i] = r.colVal(c)
		}
		_, err = db.Exec(th.sql, targs...)
	}
	if err != nil {
		// Gone already when the error ended the whole transaction.
		_ = db.Begin("ROLLBACK TO trends_row")
		_ = db.Begin("RELEASE trends_row")
		return err
	}
	return db.Begin("RELEASE trends_row")
}

// TrendsWriteRows ensures each table and inserts rows in one transaction,
// then commits. On an error the transaction is rolled back and the error
// returned: platform.IsLockedOrBusy(err) means "queue them" (TrendsSpoolOnBusy).
func TrendsWriteRows(db *platform.SQLDB, rows ...*TrendsRow) error {
	colsOf := map[string]map[string]bool{}
	for _, r := range rows {
		if _, done := colsOf[r.Table]; done {
			continue
		}
		cols, err := TrendsEnsureTable(db, r.Table)
		if trendsEnsureFatal(cols, err) {
			return err
		}
		colsOf[r.Table] = cols
	}
	for _, r := range rows {
		if err := trendsInsertRow(db, r, colsOf[r.Table]); err != nil {
			_ = db.Rollback()
			return err
		}
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return err
	}
	return nil
}

// trendsEnsureFatal says whether a TrendsEnsureTable result stops a write: a
// locked database (queue the row) or a table that could not be created or
// read (drop it). A late column that could not be added for another reason
// is not: the row is written with the columns that exist.
func trendsEnsureFatal(cols map[string]bool, err error) bool {
	return err != nil && (platform.IsLockedOrBusy(err) || cols == nil)
}

// TrendsHookBusy is how long a hook's row waits for a locked trends.db before
// it is queued instead (it used to be 5 s for some writers).
const TrendsHookBusy = 250 * time.Millisecond

// TrendsWriteOrSpool writes rows to the trends.db at path in one transaction,
// waiting at most TrendsHookBusy for the lock, and queues them for collect when
// it stays locked. Any other error drops them, as before. True when written or
// queued.
func TrendsWriteOrSpool(path string, rows ...*TrendsRow) bool {
	snap := filepath.Dir(path)
	db, err := platform.SQLConnect(path, TrendsHookBusy, false)
	if err != nil {
		return TrendsSpoolOnBusy(snap, err, rows...)
	}
	defer db.Close()
	if err := TrendsWriteRows(db, rows...); err != nil {
		return TrendsSpoolOnBusy(snap, err, rows...)
	}
	return true
}

// TrendsSpoolOnBusy queues rows when err says trends.db was locked; any other
// error drops them, as before. True when they were queued.
func TrendsSpoolOnBusy(snap string, err error, rows ...*TrendsRow) bool {
	if err == nil || !platform.IsLockedOrBusy(err) {
		return false
	}
	ok := true
	for _, r := range rows {
		ok = TrendsSpool(snap, r) && ok
	}
	return ok
}

// TrendsSpool writes r to the queue; false when it could not (the row is
// then lost, as it was before the spool).
func TrendsSpool(snap string, r *TrendsRow) bool {
	if !r.valid() {
		return false
	}
	rec := trendsSpoolRec{ID: PtUUID4Hex(), Table: r.Table, Cols: r.Cols, Unique: r.Unique, OrIgnore: r.OrIgnore,
		Guard: r.Guard, Then: r.Then}
	for _, v := range r.Vals {
		sv, ok := trendsSpoolEncode(v)
		if !ok {
			return false
		}
		rec.Vals = append(rec.Vals, sv)
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		return false
	}
	dir := TrendsSpoolDir(snap)
	if MkdirLeafMode(dir, 0o700) != nil {
		return false
	}
	if trendsSpoolPending(dir) >= trendsSpoolMax {
		return false
	}
	ext := r.spoolExt()
	// The temp keeps the <id>.<pid>.writing name the drain skips.
	tmpName := func() string { return filepath.Join(dir, rec.ID+"."+strconv.Itoa(os.Getpid())+".writing") }
	return platform.WriteFileAtomicVia(filepath.Join(dir, rec.ID+ext), tmpName, payload, 0o600, platform.SyncNone) == nil
}

func trendsSpoolEncode(v any) (trendsSpoolVal, bool) {
	switch x := v.(type) {
	case nil:
		return trendsSpoolVal{T: "n"}, true
	case string:
		return trendsSpoolVal{T: "s", V: x}, true
	case int64:
		return trendsSpoolVal{T: "i", V: strconv.FormatInt(x, 10)}, true
	case int:
		return trendsSpoolVal{T: "i", V: strconv.Itoa(x)}, true
	case float64:
		return trendsSpoolVal{T: "f", V: strconv.FormatFloat(x, 'g', -1, 64)}, true
	case bool:
		if x {
			return trendsSpoolVal{T: "i", V: "1"}, true
		}
		return trendsSpoolVal{T: "i", V: "0"}, true
	}
	return trendsSpoolVal{}, false
}

func trendsSpoolDecode(v trendsSpoolVal) (any, bool) {
	switch v.T {
	case "n":
		return nil, true
	case "s":
		return v.V, true
	case "i":
		n, err := strconv.ParseInt(v.V, 10, 64)
		return n, err == nil
	case "f":
		f, err := strconv.ParseFloat(v.V, 64)
		return f, err == nil
	}
	return nil, false
}

// trendsSpoolRead reads and checks one queued file; ok=false for a file that
// is not a valid record of its own name (it is then removed).
func trendsSpoolRead(path string) (rec trendsSpoolRec, row *TrendsRow, ok bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return rec, nil, false, err
	}
	id, named := TrendsSpoolID(filepath.Base(path))
	if json.Unmarshal(data, &rec) != nil || !named || rec.ID != id {
		return rec, nil, false, nil
	}
	row = &TrendsRow{Table: rec.Table, Cols: rec.Cols, Unique: rec.Unique, OrIgnore: rec.OrIgnore, Guard: rec.Guard,
		Then: rec.Then}
	for _, v := range rec.Vals {
		x, ok := trendsSpoolDecode(v)
		if !ok {
			return rec, nil, false, nil
		}
		row.Vals = append(row.Vals, x)
	}
	return rec, row, row.valid(), nil
}

// trendsSpoolIndex says which sessions have a savings or compression row
// still queued. The transcript backfill asks it after it has read a
// transcript: a hook queues its row before its marker reaches the transcript,
// so a marker read has its row either here or, once drained, in trends.db.
// Such a session waits for a later collect, so a row the hook wrote is never
// stood in for by a backfill row as well.
type trendsSpoolIndex struct {
	snap   string
	byName map[string][]string // .pending name -> its session_id / session_uuid values
}

func NewTrendsSpoolIndex(snap string) *trendsSpoolIndex {
	return &trendsSpoolIndex{snap: snap, byName: map[string][]string{}}
}

// queued reports whether session has a queued event row now; true too when a
// queued file cannot be read (it may be that session's).
func (x *trendsSpoolIndex) Queued(session string) bool {
	dir := TrendsSpoolDir(x.snap)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false // no queue
	}
	for _, en := range entries {
		name := en.Name()
		if _, ok := TrendsSpoolID(name); !ok || !en.Type().IsRegular() {
			continue
		}
		ids, seen := x.byName[name]
		if !seen {
			_, row, valid, err := trendsSpoolRead(filepath.Join(dir, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue // drained meanwhile: the row is in trends.db
			}
			if err != nil {
				return true
			}
			ids = []string{}
			if valid && (row.Table == "savings_events" || row.Table == "compression_events") {
				for i, c := range row.Cols {
					if s, ok := row.Vals[i].(string); ok && s != "" && (c == "session_id" || c == "session_uuid") {
						ids = append(ids, s)
					}
				}
			}
			x.byName[name] = ids // a file's content never changes (written once, renamed in)
		}
		for _, id := range ids {
			if id == session {
				return true
			}
		}
	}
	return false
}

// TrendsSpoolDrain replays the queue into db (collect's connection, no
// transaction open), within budget. It returns the number of rows written.
// Errors end it quietly: what is left stays queued for the next collect.
func TrendsSpoolDrain(db *platform.SQLDB, snap string, budget time.Duration) int {
	if db.InTransaction() {
		return 0
	}
	dir := TrendsSpoolDir(snap)
	d, err := os.Open(dir)
	if err != nil {
		return 0
	}
	entries, _ := d.ReadDir(-1)
	d.Close()
	deadline := time.Now().Add(budget)
	var paths []string
	for _, en := range entries {
		name := en.Name()
		_, queued := TrendsSpoolID(name)
		switch {
		case queued && en.Type().IsRegular():
			paths = append(paths, filepath.Join(dir, name))
		case strings.HasSuffix(name, ".writing"):
			// A hook killed between create and rename: gone after an hour.
			if info, err := en.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
	}
	if len(paths) == 0 {
		TrendsSpoolSweepReceipts(db, dir)
		return 0
	}
	for _, table := range trendsReceiptTables {
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + table + " (id TEXT PRIMARY KEY, applied_at TEXT)"); err != nil {
			return 0
		}
	}
	ensured := map[string]map[string]bool{}
	written := 0
	for start := 0; start < len(paths) && time.Now().Before(deadline); start += trendsSpoolBatch {
		end := min(start+trendsSpoolBatch, len(paths))
		n, done, ok := trendsSpoolApply(db, paths[start:end], ensured, deadline)
		written += n
		if !ok {
			break
		}
		for _, p := range done {
			_ = os.Remove(p) // a file that stays: its receipt keeps it from being written twice
		}
	}
	TrendsSpoolSweepReceipts(db, dir)
	return written
}

// trendsSpoolApply writes one batch in one transaction. done lists the files
// whose row is committed (or was before) and can go; ok=false stops the drain.
func trendsSpoolApply(db *platform.SQLDB, paths []string, ensured map[string]map[string]bool, deadline time.Time) (written int, done []string, ok bool) {
	now := pyx.PyNowISO(time.Now())
	type item struct {
		path string
		id   string
		row  *TrendsRow
	}
	var items []item
	for _, p := range paths {
		rec, row, valid, err := trendsSpoolRead(p)
		if err != nil {
			continue // unreadable now (antivirus, a writer): next drain
		}
		if !valid {
			_ = os.Remove(p) // not ours or damaged: nothing to replay
			continue
		}
		if _, seen := ensured[row.Table]; !seen {
			cols, err := TrendsEnsureTable(db, row.Table)
			if trendsEnsureFatal(cols, err) {
				return written, done, false
			}
			ensured[row.Table] = cols
		}
		items = append(items, item{p, rec.ID, row})
	}
	if len(items) == 0 {
		return written, done, true
	}
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		return written, done, false
	}
	n := 0
	for _, it := range items {
		if n > 0 && !time.Now().Before(deadline) {
			break
		}
		// Under the write lock: a file another drain already applied and
		// removed (its receipt may be swept by now) is not written again.
		if !platform.IsFileFollow(it.path) {
			continue
		}
		receipts := trendsReceiptTable(it.path)
		added, err := db.Exec("INSERT OR IGNORE INTO "+receipts+" (id, applied_at) VALUES (?, ?)", it.id, now)
		if err != nil {
			_ = db.Rollback()
			return 0, nil, false
		}
		if added > 0 {
			err := trendsInsertRow(db, it.row, ensured[it.row.Table])
			switch {
			case err == nil:
				written++
			case platform.IsLockedOrBusy(err) || !db.InTransaction():
				// SQLITE_FULL, IOERR or NOMEM (or a RAISE(ROLLBACK)) may end
				// the whole transaction: the receipts and rows before this one
				// are gone with it. Nothing is committed, no file removed.
				_ = db.Rollback()
				return 0, nil, false
			case trendsRowRefused(err):
				// A row the table refuses (a constraint): only that statement
				// is undone and its receipt stays, so it is dropped once
				// instead of retried forever.
			default:
				// Any other failure keeps the file for the next drain; without
				// its receipt that drain writes it.
				if _, err := db.Exec("DELETE FROM "+receipts+" WHERE id = ?", it.id); err != nil {
					_ = db.Rollback()
					return 0, nil, false
				}
				n++
				continue
			}
		}
		done = append(done, it.path)
		n++
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return 0, nil, false
	}
	return written, done, true
}

// trendsRowRefused says the row itself was refused (an integrity error, or a
// row trendsInsertRow will not write): retrying it can never succeed.
func trendsRowRefused(err error) bool {
	var pe *platform.SQLError
	if errors.As(err, &pe) {
		return pe.Class == "IntegrityError"
	}
	return errors.Is(err, errTrendsUnknownTable)
}

// TrendsSpoolSweepReceipts deletes the receipts whose file is gone: they are
// only needed while a committed row's file still exists.
func TrendsSpoolSweepReceipts(db *platform.SQLDB, dir string) {
	for _, table := range trendsReceiptTables {
		trendsSpoolSweep(db, dir, table)
	}
}

// trendsSpoolSweep sweeps one receipt table (a missing one has nothing to sweep).
func trendsSpoolSweep(db *platform.SQLDB, dir, table string) {
	rows, err := db.Query("SELECT id FROM " + table)
	if err != nil || len(rows) == 0 {
		return
	}
	var gone [][]any
	for _, r := range rows {
		id, ok := r[0].(string)
		if !ok {
			continue
		}
		exists := false
		for _, ext := range trendsSpoolExts {
			if _, err := os.Lstat(filepath.Join(dir, id+ext)); !errors.Is(err, fs.ErrNotExist) {
				exists = true
				break
			}
		}
		if !exists {
			gone = append(gone, []any{id})
		}
	}
	if len(gone) == 0 {
		return
	}
	if _, err := ColSchExecManyRaw(db, "DELETE FROM "+table+" WHERE id = ?", gone); err != nil {
		_ = db.Rollback()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
	}
}
