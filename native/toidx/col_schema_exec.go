package main

// col_schema_exec.go: the connection layer of trends.db as measure.py uses it.
//
//   - upgrade_drain_control.SessionLogConnection (upgrade_drain_control.py:161-191):
//     every execute/executemany whose SQL writes session_log goes through
//     session_write; a None result raises OperationalError("session_log write
//     deferred: database is locked"). colSchExec/ colSchExecMany are that execute.
//   - upgrade_drain_control.session_write (upgrade_drain_control.py:194-227):
//     colSessionWrite / colSessionWriteErr.
//   - sqlite3.Cursor.executemany in legacy transaction mode: colSchExecManyRaw.
//   - trends._log_migration_error (trends.py:400), trends._origin_insert_parts
//     (trends.py:431), runtime_env.run_origin (runtime_env.py:534 with
//     _resolve_remote_host).

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// colSessionWriteRe is upgrade_drain_control._SESSION_WRITE.
var colSessionWriteRe = lazyPy(`^\s*(?:INSERT(?:\s+OR\s+\w+)?\s+INTO|UPDATE(?:\s+OR\s+\w+)?|DELETE\s+FROM)\s+["`+"`"+`\[]?session_log(?=[\s(\]`+"`"+`";]|$)`, reI)

// colSessionWriteBudget is session_write's budget_seconds default.
const colSessionWriteBudget = 300 * time.Millisecond

// colSchSleep is time.sleep (tests replace it).
var colSchSleep = time.Sleep

// colSchExecManyRaw is sqlite3.Connection.executemany(sql, rows) of the base class:
// the legacy implicit BEGIN before a DML statement (even with no rows), then
// one prepared statement stepped once per row. Returns the summed rowcount.
func colSchExecManyRaw(db *pyDB, sql string, rows [][]any) (int64, error) {
	if isDML(sql) && !db.inTransaction() {
		if err := db.c.Exec("BEGIN "); err != nil {
			return 0, pyErr(err)
		}
	}
	st, _, err := db.c.Prepare(sql)
	if err != nil {
		return 0, pyErr(err)
	}
	defer st.Close()
	var total int64
	for _, args := range rows {
		if err := bindAll(st, args); err != nil {
			return total, &pyDBError{class: "ProgrammingError", msg: err.Error(), err: err}
		}
		for st.Step() {
		}
		if err := st.Err(); err != nil {
			_ = st.Reset()
			return total, pyErr(err)
		}
		total += db.c.Changes()
		if err := st.Reset(); err != nil {
			return total, pyErr(err)
		}
	}
	return total, nil
}

// colSessionWriteErr is session_write(conn, sql, parameters, budget_seconds=0.3,
// many=...): many == nil runs sql once with args, otherwise once per row of
// many inside a savepoint. ok=false is Python's None (still locked when the
// budget ran out); err is an exception Python raises (a non-lock sqlite error).
func colSessionWriteErr(db *pyDB, sql string, args []any, many [][]any, budget time.Duration) (n int64, ok bool, err error) {
	row, err := db.queryRow("PRAGMA busy_timeout")
	if err != nil {
		return 0, false, err
	}
	previous, _ := pyColInt(row[0])
	deadline := time.Now().Add(budget)
	if _, err := db.exec("PRAGMA busy_timeout=50"); err != nil {
		return 0, false, err
	}
	defer func() {
		if _, rerr := db.exec("PRAGMA busy_timeout=" + strconv.FormatInt(previous, 10)); rerr != nil && err == nil {
			n, ok, err = 0, false, rerr
		}
	}()
	for attempt := 0; attempt < 6; attempt++ {
		var werr error
		if many == nil {
			n, werr = db.exec(sql, args...)
		} else {
			n, werr = colSessionWriteMany(db, sql, many)
		}
		if werr == nil {
			return n, true, nil
		}
		var pe *pyDBError
		if !errors.As(werr, &pe) || pe.class != "OperationalError" || !pe.lockedOrBusy() {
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
func colSessionWriteMany(db *pyDB, sql string, rows [][]any) (int64, error) {
	if !db.inTransaction() {
		if _, err := db.exec("BEGIN"); err != nil {
			return 0, err
		}
	}
	if _, err := db.exec("SAVEPOINT to_session_write"); err != nil {
		return 0, err
	}
	n, err := colSchExecManyRaw(db, sql, rows)
	if err != nil {
		if _, rerr := db.exec("ROLLBACK TO to_session_write"); rerr != nil {
			return 0, rerr
		}
		if _, rerr := db.exec("RELEASE to_session_write"); rerr != nil {
			return 0, rerr
		}
		return 0, err
	}
	if _, err := db.exec("RELEASE to_session_write"); err != nil {
		return 0, err
	}
	return n, nil
}

// colSessionWrite is upgrade_drain_control.session_write with the default
// budget (the contract of the common brief). ok=false is Python's None. A
// non-lock sqlite error, which Python raises, panics with colDBFail.
func colSessionWrite(db *pyDB, sql string, args []any, many [][]any) (rowsAffected int64, ok bool) {
	n, ok, err := colSessionWriteErr(db, sql, args, many, colSessionWriteBudget)
	if err != nil {
		colDBFail(err)
	}
	return n, ok
}

// colErrSessionDeferred is the OperationalError SessionLogConnection raises
// when session_write returned None.
func colErrSessionDeferred() error {
	return &pyDBError{class: "OperationalError", msg: "session_log write deferred: database is locked"}
}

// colSchExecis SessionLogConnection.execute(sql, args): a session_log write
// goes through session_write, anything else is a plain execute.
func colSchExec(db *pyDB, sql string, args ...any) (int64, error) {
	if pyMatch(colSessionWriteRe(), sql) != nil {
		if args == nil {
			args = []any{}
		}
		n, ok, err := colSessionWriteErr(db, sql, args, nil, colSessionWriteBudget)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, colErrSessionDeferred()
		}
		return n, nil
	}
	return db.exec(sql, args...)
}

// colExecMany is SessionLogConnection.executemany(sql, rows).
func colExecMany(db *pyDB, sql string, rows [][]any) (int64, error) {
	if pyMatch(colSessionWriteRe(), sql) != nil {
		if rows == nil {
			rows = [][]any{}
		}
		n, ok, err := colSessionWriteErr(db, sql, nil, rows, colSessionWriteBudget)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, colErrSessionDeferred()
		}
		return n, nil
	}
	return colSchExecManyRaw(db, sql, rows)
}

// colLogMigrationError is trends._log_migration_error(step, exc): benign
// races ("duplicate column", "already exists") stay silent.
func colLogMigrationError(e *colEnv, step string, err error) {
	msg := err.Error()
	var pe *pyDBError
	if errors.As(err, &pe) {
		msg = pe.msg // str(sqlite3.Error) is the message alone
	}
	if strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists") {
		return
	}
	e.warn("[Token Optimizer] trends DB migration '" + step + "' failed: " + msg + "\n")
}

// colTableColumns is {r[1] for r in PRAGMA table_info(table)}.
func colTableColumns(db *pyDB, table string) (map[string]bool, error) {
	rows, err := db.query("PRAGMA table_info(" + table + ")")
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

// colOriginInsertParts is trends._origin_insert_parts(conn, table) with
// run_origin() passed in: the ", origin" column, its ", ?" mark and value, or
// three empties when the column is missing (or table_info raised).
func colOriginInsertParts(db *pyDB, table string, origin string) (cols, marks string, vals []any) {
	have, err := colTableColumns(db, table)
	if err != nil || !have["origin"] {
		return "", "", nil
	}
	return ", origin", ", ?", []any{origin}
}

// colRunOrigin is runtime_env.run_origin(): remote_host() or "local".
func colRunOrigin(e *colEnv) string {
	get := func(k string) string { v, _ := e.getenv(k); return v }
	truthy := func(k string) bool {
		v, ok := e.getenv(k)
		if !ok {
			return false
		}
		switch strings.ToLower(pyStrip(v)) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	}
	switch pinned := strings.ToLower(pyStrip(get("TOKEN_OPTIMIZER_REMOTE_HOST"))); pinned {
	case "cloud", "cowork":
		return pinned
	case "local", "none", "off":
		return "local"
	}
	envType := strings.ToLower(pyStrip(get("CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE")))
	if strings.HasPrefix(envType, "cloud") {
		return "cloud"
	}
	if strings.Contains(envType, "cowork") {
		return "cowork"
	}
	if pyStrip(get("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION")) != "" || pyStrip(get("CLAUDE_CODE_REMOTE_SESSION_ID")) != "" {
		return "cloud"
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if v := get(k); v != "" && strings.Contains(strings.ReplaceAll(v, `\`, "/"), "/plugins/synced/") {
			return "cowork"
		}
	}
	if pyStrip(get("CLAUDE_CODE_CONTAINER_ID")) != "" {
		return "cowork"
	}
	if truthy("CLAUDE_CODE_REMOTE") {
		return "remote"
	}
	return "local"
}
