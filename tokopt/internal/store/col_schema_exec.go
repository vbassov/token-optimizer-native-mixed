package store

// col_schema_exec.go: the connection layer of trends.db as measure.py uses it.
//
//   - upgrade_drain_control.SessionLogConnection (upgrade_drain_control.py:161-191):
//     every execute/executemany whose SQL writes session_log goes through
//     session_write; a None result raises OperationalError("session_log write
//     deferred: database is locked"). ColSchExec/ colSchExecMany are that execute.
//   - upgrade_drain_control.session_write (upgrade_drain_control.py:194-227):
//     ColSessionWrite / ColSessionWriteErr.
//   - sqlite3.Cursor.executemany in legacy transaction mode: ColSchExecManyRaw.
//   - trends._log_migration_error (trends.py:400), trends._origin_insert_parts
//     (trends.py:431), runtime_env.run_origin (runtime_env.py:534 with
//     _resolve_remote_host).

import (
	"errors"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colSessionWriteRe is upgrade_drain_control._SESSION_WRITE.
var colSessionWriteRe = pyx.LazyPy(`^\s*(?:INSERT(?:\s+OR\s+\w+)?\s+INTO|UPDATE(?:\s+OR\s+\w+)?|DELETE\s+FROM)\s+["`+"`"+`\[]?session_log(?=[\s(\]`+"`"+`";]|$)`, pyx.ReI)

// ColSessionWriteBudget is session_write's budget_seconds default.
const ColSessionWriteBudget = 300 * time.Millisecond

// colSchSleep is time.sleep (tests replace it).
var colSchSleep = time.Sleep

// ColSchExecManyRaw is sqlite3.Connection.executemany(sql, rows) of the base class:
// the legacy implicit BEGIN before a DML statement (even with no rows), then
// one prepared statement stepped once per row. Returns the summed rowcount.
func ColSchExecManyRaw(db *platform.SQLDB, sql string, rows [][]any) (int64, error) {
	if platform.IsDML(sql) && !db.InTransaction() {
		if err := db.C.Exec("BEGIN "); err != nil {
			return 0, platform.SQLErr(err)
		}
	}
	st, _, err := db.C.Prepare(sql)
	if err != nil {
		return 0, platform.SQLErr(err)
	}
	defer st.Close()
	var total int64
	for _, args := range rows {
		if err := platform.BindAll(st, args); err != nil {
			return total, &platform.SQLError{Class: "ProgrammingError", Msg: err.Error(), Err: err}
		}
		for st.Step() {
		}
		if err := st.Err(); err != nil {
			_ = st.Reset()
			return total, platform.SQLErr(err)
		}
		total += db.C.Changes()
		if err := st.Reset(); err != nil {
			return total, platform.SQLErr(err)
		}
	}
	return total, nil
}

// ColSessionWriteErr is session_write(conn, sql, parameters, budget_seconds=0.3,
// many=...): many == nil runs sql once with args, otherwise once per row of
// many inside a savepoint. ok=false is Python's None (still locked when the
// budget ran out); err is an exception Python raises (a non-lock sqlite error).
func ColSessionWriteErr(db *platform.SQLDB, sql string, args []any, many [][]any, budget time.Duration) (n int64, ok bool, err error) {
	return colSessionWrite(db, sql, args, many, budget, false)
}

// ColSessionWriteCached is ColSessionWrite for one statement (no many) whose
// prepared statement stays cached on db (platform.SQLDB.ExecCached): for the
// per-transcript session_log upsert, a fixed SQL text per option set.
func ColSessionWriteCached(db *platform.SQLDB, sql string, args []any) (rowsAffected int64, ok bool) {
	n, ok, err := colSessionWrite(db, sql, args, nil, ColSessionWriteBudget, true)
	if err != nil {
		ColDBFail(err)
	}
	return n, ok
}

// colSessionWrite is session_write. The busy timeout is read once (PRAGMA
// busy_timeout: the connection's current value, which a caller may have set
// with a PRAGMA) and set and restored with Conn.BusyTimeout, which is the
// same sqlite3_busy_timeout call the PRAGMA makes, without compiling it.
func colSessionWrite(db *platform.SQLDB, sql string, args []any, many [][]any, budget time.Duration, cached bool) (n int64, ok bool, err error) {
	row, err := db.QueryRow("PRAGMA busy_timeout")
	if err != nil {
		return 0, false, err
	}
	previous, _ := platform.SQLColInt(row[0])
	deadline := time.Now().Add(budget)
	if err := platform.SQLErr(db.C.BusyTimeout(50 * time.Millisecond)); err != nil {
		return 0, false, err
	}
	defer func() {
		if rerr := platform.SQLErr(db.C.BusyTimeout(time.Duration(previous) * time.Millisecond)); rerr != nil && err == nil {
			n, ok, err = 0, false, rerr
		}
	}()
	for attempt := 0; attempt < 6; attempt++ {
		var werr error
		if many == nil && cached {
			n, werr = db.ExecCached(sql, args...)
		} else if many == nil {
			n, werr = db.Exec(sql, args...)
		} else {
			n, werr = colSessionWriteMany(db, sql, many)
		}
		if werr == nil {
			return n, true, nil
		}
		var pe *platform.SQLError
		if !errors.As(werr, &pe) || pe.Class != "OperationalError" || !pe.LockedOrBusy() {
			return 0, false, werr
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, false, nil
		}
		colSchSleep(min(remaining, time.Duration(float64(10*time.Millisecond)*float64(int(1)<<attempt))))
	}
	return 0, false, nil
}

// colSessionWriteMany is the many=True attempt: BEGIN when no transaction is
// open, SAVEPOINT, executemany, RELEASE (ROLLBACK TO + RELEASE on error).
func colSessionWriteMany(db *platform.SQLDB, sql string, rows [][]any) (int64, error) {
	if !db.InTransaction() {
		if _, err := db.Exec("BEGIN"); err != nil {
			return 0, err
		}
	}
	if _, err := db.Exec("SAVEPOINT to_session_write"); err != nil {
		return 0, err
	}
	n, err := ColSchExecManyRaw(db, sql, rows)
	if err != nil {
		if _, rerr := db.Exec("ROLLBACK TO to_session_write"); rerr != nil {
			return 0, rerr
		}
		if _, rerr := db.Exec("RELEASE to_session_write"); rerr != nil {
			return 0, rerr
		}
		return 0, err
	}
	if _, err := db.Exec("RELEASE to_session_write"); err != nil {
		return 0, err
	}
	return n, nil
}

// ColSessionWrite is upgrade_drain_control.session_write with the default
// budget (the contract of the common brief). ok=false is Python's None. A
// non-lock sqlite error, which Python raises, panics with ColDBFail.
func ColSessionWrite(db *platform.SQLDB, sql string, args []any, many [][]any) (rowsAffected int64, ok bool) {
	n, ok, err := ColSessionWriteErr(db, sql, args, many, ColSessionWriteBudget)
	if err != nil {
		ColDBFail(err)
	}
	return n, ok
}

// colErrSessionDeferred is the OperationalError SessionLogConnection raises
// when session_write returned None.
func colErrSessionDeferred() error {
	return &platform.SQLError{Class: "OperationalError", Msg: "session_log write deferred: database is locked"}
}

// colSchExecis SessionLogConnection.execute(sql, args): a session_log write
// goes through session_write, anything else is a plain execute.
func ColSchExec(db *platform.SQLDB, sql string, args ...any) (int64, error) {
	if pyx.ReMatch(colSessionWriteRe(), sql) != nil {
		if args == nil {
			args = []any{}
		}
		n, ok, err := ColSessionWriteErr(db, sql, args, nil, ColSessionWriteBudget)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, colErrSessionDeferred()
		}
		return n, nil
	}
	return db.Exec(sql, args...)
}

// ColExecMany is SessionLogConnection.executemany(sql, rows).
func ColExecMany(db *platform.SQLDB, sql string, rows [][]any) (int64, error) {
	if pyx.ReMatch(colSessionWriteRe(), sql) != nil {
		if rows == nil {
			rows = [][]any{}
		}
		n, ok, err := ColSessionWriteErr(db, sql, nil, rows, ColSessionWriteBudget)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, colErrSessionDeferred()
		}
		return n, nil
	}
	return ColSchExecManyRaw(db, sql, rows)
}

// colLogMigrationError is trends._log_migration_error(step, exc): benign
// races ("duplicate column", "already exists") stay silent.
func colLogMigrationError(e *ColEnv, step string, err error) {
	msg := err.Error()
	var pe *platform.SQLError
	if errors.As(err, &pe) {
		msg = pe.Msg // str(sqlite3.Error) is the message alone
	}
	if strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists") {
		return
	}
	e.Warning("[Token Optimizer] trends DB migration '" + step + "' failed: " + msg + "\n")
}

// ColTableColumns is {r[1] for r in PRAGMA table_info(table)}.
func ColTableColumns(db *platform.SQLDB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for _, r := range rows {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	return cols, nil
}

// ColRunOrigin is runtime_env.run_origin(): remote_host() or "local".
func ColRunOrigin(e *ColEnv) string {
	get := func(k string) string { v, _ := e.LookupEnv(k); return v }
	truthy := func(k string) bool {
		v, ok := e.LookupEnv(k)
		if !ok {
			return false
		}
		switch strings.ToLower(pyx.StripSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	}
	switch pinned := strings.ToLower(pyx.StripSpace(get("TOKEN_OPTIMIZER_REMOTE_HOST"))); pinned {
	case "cloud", "cowork":
		return pinned
	case "local", "none", "off":
		return "local"
	}
	envType := strings.ToLower(pyx.StripSpace(get("CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE")))
	if strings.HasPrefix(envType, "cloud") {
		return "cloud"
	}
	if strings.Contains(envType, "cowork") {
		return "cowork"
	}
	if pyx.StripSpace(get("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION")) != "" || pyx.StripSpace(get("CLAUDE_CODE_REMOTE_SESSION_ID")) != "" {
		return "cloud"
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if v := get(k); v != "" && strings.Contains(strings.ReplaceAll(v, `\`, "/"), "/plugins/synced/") {
			return "cowork"
		}
	}
	if pyx.StripSpace(get("CLAUDE_CODE_CONTAINER_ID")) != "" {
		return "cowork"
	}
	if truthy("CLAUDE_CODE_REMOTE") {
		return "remote"
	}
	return "local"
}
