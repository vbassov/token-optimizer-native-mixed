package platform

// pt_sqlite.go: the slice of CPython's sqlite3 module the PostToolUse port
// needs, over github.com/ncruces/go-sqlite3 (pure Go, real SQLite, the same
// file locking and WAL as the C library Python links).
//
// Python's sqlite3 runs in its legacy transaction mode in every hook module
// (isolation_level "", autocommit LEGACY): an INSERT/UPDATE/DELETE/REPLACE
// outside a transaction first issues BEGIN (deferred); commit() is COMMIT
// when a transaction is open; DDL, PRAGMA and SELECT run in autocommit;
// executescript() commits first and then runs the script as written.
// SQLDB reproduces exactly that, so the locks Go takes, and when, match the
// Python writers that share the same database files.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/ncruces/go-sqlite3"
)

// SQLError is a sqlite3 exception as Python would classify it.
type SQLError struct {
	Class string // "OperationalError", "IntegrityError", "DatabaseError", ...
	Msg   string // str(exc): SQLite's message without the "sqlite3: " prefix
	Err   error
}

func (e *SQLError) Error() string { return e.Class + ": " + e.Msg }
func (e *SQLError) Unwrap() error { return e.Err }

// lockedOrBusy is `"locked" in str(exc).lower() or "busy" in str(exc).lower()`.
func (e *SQLError) LockedOrBusy() bool {
	m := strings.ToLower(e.Msg)
	return strings.Contains(m, "locked") || strings.Contains(m, "busy")
}

func IsOperational(err error) bool {
	var pe *SQLError
	return errors.As(err, &pe) && pe.Class == "OperationalError"
}

func IsLockedOrBusy(err error) bool {
	var pe *SQLError
	return errors.As(err, &pe) && pe.LockedOrBusy()
}

// SQLErr maps a go-sqlite3 error onto CPython's exception classes
// (Modules/_sqlite/util.c, _pysqlite_seterror).
func SQLErr(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return &SQLError{Class: "OperationalError", Msg: err.Error(), Err: err}
	}
	msg := strings.TrimPrefix(se.Error(), "sqlite3: ")
	class := "DatabaseError"
	switch se.Code() {
	case sqlite3.INTERNAL, sqlite3.NOTFOUND:
		class = "InternalError"
	case sqlite3.NOMEM:
		class = "MemoryError"
	case sqlite3.ERROR, sqlite3.PERM, sqlite3.ABORT, sqlite3.BUSY, sqlite3.LOCKED,
		sqlite3.READONLY, sqlite3.INTERRUPT, sqlite3.IOERR, sqlite3.FULL,
		sqlite3.CANTOPEN, sqlite3.PROTOCOL, sqlite3.EMPTY, sqlite3.SCHEMA:
		class = "OperationalError"
	case sqlite3.CORRUPT:
		class = "DatabaseError"
	case sqlite3.TOOBIG:
		class = "DataError"
	case sqlite3.CONSTRAINT, sqlite3.MISMATCH:
		class = "IntegrityError"
	case sqlite3.MISUSE, sqlite3.RANGE:
		class = "InterfaceError"
	}
	return &SQLError{Class: class, Msg: msg, Err: err}
}

// SQLDB is one sqlite3.Connection.
type SQLDB struct {
	C *sqlite3.Conn `json:"-"`

	// stmts are ExecCached's prepared statements, closed by Close.
	stmts map[string]*sqlite3.Stmt

	// Activity is this connection's session_activity state (see
	// store.ColEnsureActivityView).
	Activity SQLActivity
}

// SQLActivity: a connection that sets Materialize reads session_activity from
// a TEMP table copy of the view, rebuilt when the database changed since.
type SQLActivity struct {
	Materialize bool  // the owner opts in
	Built       bool  // temp.session_activity is the table copy
	DataVersion int64 // PRAGMA data_version when it was built
	Changes     int64 // total_changes() when it was built
}

// TotalChanges is sqlite3_total_changes(): rows this connection inserted,
// updated or deleted since it opened.
func (d *SQLDB) TotalChanges() int64 { return d.C.TotalChanges() }

// SQLConnect is sqlite3.connect(path, timeout=timeout): no URI parsing, busy
// handler with the given timeout. withFTS registers the fts5 module (Python's
// SQLite is built with FTS5 compiled in). A database file is switched to WAL
// (best effort, local drives only: sqlTryWAL); every database opened here
// is one tokopt writes.
func SQLConnect(path string, timeout time.Duration, withFTS bool) (*SQLDB, error) {
	c, err := SQLOpen(path, SQLOpenOpts{Busy: timeout, fts: withFTS, wal: true})
	if err != nil {
		return nil, SQLErr(err)
	}
	return &SQLDB{C: c}, nil
}

// SQLConnectRO opens path read-only for a side-effect-free look (no file is
// created; ok=false when the database does not exist or cannot be read).
func SQLConnectRO(path string, timeout time.Duration) (*SQLDB, bool) {
	if !IsFileFollow(path) {
		return nil, false
	}
	c, err := SQLOpen(path, SQLOpenOpts{Busy: timeout, readOnly: true})
	if err != nil {
		return nil, false
	}
	return &SQLDB{C: c}, true
}

// SQLConnectURI opens a read-only file: URI (?mode=ro, &immutable=1).
func SQLConnectURI(uri string, timeout time.Duration) (*SQLDB, error) {
	c, err := SQLOpen(uri, SQLOpenOpts{Busy: timeout, readOnly: true, uri: true})
	if err != nil {
		return nil, SQLErr(err)
	}
	return &SQLDB{C: c}, nil
}

func (d *SQLDB) Close() {
	if d != nil && d.C != nil {
		// An unfinalized statement would keep the connection open.
		for _, st := range d.stmts {
			_ = st.Close()
		}
		d.stmts = nil
		d.C.Close()
		d.C = nil
	}
}

func (d *SQLDB) InTransaction() bool { return !d.C.GetAutocommit() }

// IsDML is CPython's statement check: leading whitespace and comments
// skipped, then INSERT / UPDATE / DELETE / REPLACE (case-insensitive).
func IsDML(sql string) bool {
	s := sql
	for {
		s = strings.TrimLeft(s, " \t\r\n\f\v")
		switch {
		case strings.HasPrefix(s, "--"):
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return false
			}
			s = s[i+1:]
			continue
		case strings.HasPrefix(s, "/*"):
			i := strings.Index(s[2:], "*/")
			if i < 0 {
				return false
			}
			s = s[2+i+2:]
			continue
		}
		break
	}
	up := strings.ToUpper(s[:min(len(s), 7)])
	for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
		if strings.HasPrefix(up, kw) {
			return true
		}
	}
	return false
}

func BindAll(st *sqlite3.Stmt, args []any) error {
	for i, a := range args {
		var err error
		switch v := a.(type) {
		case nil:
			err = st.BindNull(i + 1)
		case string:
			err = st.BindText(i+1, v)
		case int:
			err = st.BindInt64(i+1, int64(v))
		case int64:
			err = st.BindInt64(i+1, v)
		case float64:
			err = st.BindFloat(i+1, v)
		case bool:
			if v {
				err = st.BindInt64(i+1, 1)
			} else {
				err = st.BindInt64(i+1, 0)
			}
		case []byte:
			err = st.BindBlob(i+1, v)
		default:
			return fmt.Errorf("unsupported bind type %T", a)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// exec is Connection.execute(sql, args) for a statement whose rows are not
// read. It returns the number of rows changed (cursor.rowcount for DML).
func (d *SQLDB) Exec(sql string, args ...any) (int64, error) {
	if IsDML(sql) && !d.InTransaction() {
		if err := d.C.Exec("BEGIN "); err != nil {
			return 0, SQLErr(err)
		}
	}
	st, _, err := d.C.Prepare(sql)
	if err != nil {
		return 0, SQLErr(err)
	}
	defer st.Close()
	if err := BindAll(st, args); err != nil {
		return 0, &SQLError{Class: "ProgrammingError", Msg: err.Error(), Err: err}
	}
	for st.Step() {
	}
	if err := st.Err(); err != nil {
		return 0, SQLErr(err)
	}
	if IsDML(sql) {
		return d.C.Changes(), nil
	}
	return -1, nil
}

// ExecCached is Exec with the prepared statement kept for the life of the
// connection (Close finalizes it): for a statement a loop runs once per item
// with a fixed SQL text. The statement is reset and its bindings cleared after
// every run, so it holds no lock between runs; SQLite re-prepares it by itself
// after a schema change. Only for a bounded set of SQL texts.
func (d *SQLDB) ExecCached(sql string, args ...any) (int64, error) {
	if IsDML(sql) && !d.InTransaction() {
		if err := d.C.Exec("BEGIN "); err != nil {
			return 0, SQLErr(err)
		}
	}
	st := d.stmts[sql]
	if st == nil {
		var err error
		if st, _, err = d.C.Prepare(sql); err != nil {
			return 0, SQLErr(err)
		}
		if d.stmts == nil {
			d.stmts = map[string]*sqlite3.Stmt{}
		}
		d.stmts[sql] = st
	}
	defer func() {
		_ = st.Reset()
		_ = st.ClearBindings()
	}()
	if err := BindAll(st, args); err != nil {
		return 0, &SQLError{Class: "ProgrammingError", Msg: err.Error(), Err: err}
	}
	for st.Step() {
	}
	if err := st.Err(); err != nil {
		return 0, SQLErr(err)
	}
	if IsDML(sql) {
		return d.C.Changes(), nil
	}
	return -1, nil
}

// query is execute(sql, args).fetchall(); values are nil, int64, float64,
// string or []byte.
func (d *SQLDB) Query(sql string, args ...any) ([][]any, error) {
	var rows [][]any
	err := d.query(sql, args, func(st *sqlite3.Stmt) {
		row := make([]any, st.ColumnCount())
		sqlRow(st, row)
		rows = append(rows, row)
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// QueryEach is Query handing the rows to fn one at a time, in one slice it
// reuses: fn keeps the values, never the slice. For large results nobody
// needs all at once.
func (d *SQLDB) QueryEach(sql string, fn func(row []any), args ...any) error {
	var row []any
	return d.query(sql, args, func(st *sqlite3.Stmt) {
		if n := st.ColumnCount(); len(row) != n {
			row = make([]any, n)
		}
		sqlRow(st, row)
		fn(row)
	})
}

func (d *SQLDB) query(sql string, args []any, each func(st *sqlite3.Stmt)) error {
	if IsDML(sql) && !d.InTransaction() {
		if err := d.C.Exec("BEGIN "); err != nil {
			return SQLErr(err)
		}
	}
	st, _, err := d.C.Prepare(sql)
	if err != nil {
		return SQLErr(err)
	}
	defer st.Close()
	if err := BindAll(st, args); err != nil {
		return &SQLError{Class: "ProgrammingError", Msg: err.Error(), Err: err}
	}
	for st.Step() {
		each(st)
	}
	return SQLErr(st.Err())
}

// sqlRow reads the current row of st into row (one value per column).
func sqlRow(st *sqlite3.Stmt, row []any) {
	for i := range row {
		switch st.ColumnType(i) {
		case sqlite3.INTEGER:
			row[i] = st.ColumnInt64(i)
		case sqlite3.FLOAT:
			row[i] = st.ColumnFloat(i)
		case sqlite3.TEXT:
			row[i] = st.ColumnText(i)
		case sqlite3.BLOB:
			row[i] = st.ColumnBlob(i, nil)
		default:
			row[i] = nil
		}
	}
}

// queryRowMap is dict(execute(...).fetchone()) with sqlite3.Row: nil when
// there is no row.
func (d *SQLDB) QueryRowMap(sql string, args ...any) (map[string]any, error) {
	st, _, err := d.C.Prepare(sql)
	if err != nil {
		return nil, SQLErr(err)
	}
	defer st.Close()
	if err := BindAll(st, args); err != nil {
		return nil, &SQLError{Class: "ProgrammingError", Msg: err.Error(), Err: err}
	}
	if !st.Step() {
		return nil, SQLErr(st.Err())
	}
	out := map[string]any{}
	for i := 0; i < st.ColumnCount(); i++ {
		var v any
		switch st.ColumnType(i) {
		case sqlite3.INTEGER:
			v = st.ColumnInt64(i)
		case sqlite3.FLOAT:
			v = st.ColumnFloat(i)
		case sqlite3.TEXT:
			v = st.ColumnText(i)
		case sqlite3.BLOB:
			v = st.ColumnBlob(i, nil)
		}
		out[st.ColumnName(i)] = v
	}
	return out, nil
}

// queryRow is execute(...).fetchone(): nil when there is no row.
func (d *SQLDB) QueryRow(sql string, args ...any) ([]any, error) {
	rows, err := d.Query(sql, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// begin runs an explicit BEGIN statement (e.g. "BEGIN IMMEDIATE"), which
// Python sends as is.
func (d *SQLDB) Begin(stmt string) error { return SQLErr(d.C.Exec(stmt)) }

func (d *SQLDB) Commit() error {
	if d.InTransaction() {
		return SQLErr(d.C.Exec("COMMIT"))
	}
	return nil
}

func (d *SQLDB) Rollback() error {
	if d.InTransaction() {
		return SQLErr(d.C.Exec("ROLLBACK"))
	}
	return nil
}

// script is executescript(sql).
func (d *SQLDB) Script(sql string) error {
	if err := d.Commit(); err != nil {
		return err
	}
	return SQLErr(d.C.Exec(sql))
}

// pyInt is int(value) for a column value Python would accept, ok=false otherwise.
func SQLColInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		if x != x || x > 9.2e18 || x < -9.2e18 {
			return 0, false
		}
		return int64(x), true
	case string:
		return PyParseIntStr(x)
	}
	return 0, false
}

// PyParseIntStr is int(s) for a str: surrounding whitespace, optional sign,
// decimal digits with single underscores between them.
func PyParseIntStr(s string) (int64, bool) {
	s = pyx.StripSpace(s)
	if s == "" {
		return 0, false
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' {
		return 0, false
	}
	var n int64
	prevUnderscore := false
	for _, r := range s {
		if r == '_' {
			if prevUnderscore {
				return 0, false
			}
			prevUnderscore = true
			continue
		}
		prevUnderscore = false
		if r < '0' || r > '9' {
			return 0, false // non-ASCII digits: Python accepts them; treat as unsure
		}
		if n > (1<<62)/5 {
			return 0, false
		}
		n = n*10 + int64(r-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}
