package platform

// sqlite_open.go: the one place tokopt opens an SQLite database. Every
// connection gets the same open flags for its kind (read-write and created
// when missing, or read-only, optionally a file: URI) and its busy timeout set
// before the first statement. What differs per database is chosen by the
// caller through SQLOpenOpts:
//
//   - wal: journal_mode=WAL, best effort (sqlTryWAL). Every database tokopt
//     writes runs in WAL: trends.db, transcript-index.db, the session stores,
//     the code-map index, the fleet database (all through SQLConnect) and the
//     cache databases. Many short hook processes, the dashboard build and the
//     daemon use them at once; in WAL readers never wait for a writer.
//     A wal connection whose database is in WAL also gets synchronous=NORMAL:
//     a commit no longer waits for an fsync of the WAL, which is what every
//     hook paid with the default FULL. In WAL, NORMAL never corrupts the file;
//     a power cut or OS crash (not a killed process) can lose the commits since
//     the last checkpoint. Per database, that loss is acceptable:
//     trends.db: hook rows (savings, bash coverage, archive events, budgets)
//     are counters for the dashboard; collect re-derives the transcript-based
//     tables, and its own writers and the busiest hook writers already ran
//     NORMAL. transcript-index.db, the code-map index and the fleet database
//     are rebuilt from transcripts. The session stores are per-session scratch
//     state with a spool, and already ran NORMAL. A database that is not in
//     WAL (a network drive) keeps FULL, where NORMAL could corrupt it on a
//     power cut.
//   - syncNormal: synchronous=NORMAL whatever the journal mode: the cache
//     databases (disposable, rebuilt from scratch).
//   - sizeLimit: journal_size_limit=64 MiB, for the cache databases whose
//     blobs grow the WAL.
//
// foreign_keys is never turned on: no schema declares a foreign key.

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

type SQLOpenOpts struct {
	Busy       time.Duration // busy timeout (0: fail at once on a lock)
	readOnly   bool          // SQLITE_OPEN_READONLY: no file is created, the journal mode is left alone
	uri        bool          // path is a file: URI (?mode=ro, &immutable=1)
	fts        bool          // register the fts5 module
	wal        bool          // journal_mode=WAL, best effort (see sqlTryWAL)
	syncNormal bool          // synchronous=NORMAL
	sizeLimit  bool          // journal_size_limit=64 MiB
}

// SQLOpen opens the database at path with o. A failing open or setting
// closes the connection and returns the error; only WAL is best effort.
func SQLOpen(path string, o SQLOpenOpts) (*sqlite3.Conn, error) {
	flags := sqlite3.OPEN_READWRITE | sqlite3.OPEN_CREATE
	if o.readOnly {
		flags = sqlite3.OPEN_READONLY
	}
	if o.uri {
		flags |= sqlite3.OPEN_URI
	}
	c, err := sqlite3.OpenFlags(path, flags)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*sqlite3.Conn, error) {
		_ = c.Close()
		return nil, err
	}
	if err := c.BusyTimeout(o.Busy); err != nil {
		return fail(err)
	}
	if o.fts {
		if err := fts5.Register(c); err != nil {
			return fail(err)
		}
	}
	inWAL := false
	if o.wal && !o.readOnly {
		inWAL = sqlTryWAL(c, path)
	}
	if o.syncNormal || inWAL {
		if err := c.Exec("PRAGMA synchronous=NORMAL"); err != nil {
			return fail(err)
		}
	}
	if o.sizeLimit {
		if err := c.Exec("PRAGMA journal_size_limit=67108864"); err != nil {
			return fail(err)
		}
	}
	return c, nil
}

// sqlTryWAL switches the database to WAL when it is on a local drive. The mode
// is stored in the file, so this converts an existing database once (the
// switch needs a moment with no other connection reading or writing it; until
// then the next opener tries again) and is a no-op afterwards. Any failure (a
// lock held past the busy timeout, a file system without shared memory) keeps
// the current mode: the database works as before, only without WAL's
// concurrency. It reports whether the database is in WAL afterwards.
func sqlTryWAL(c *sqlite3.Conn, path string) bool {
	q := "PRAGMA journal_mode"
	if SQLWALAllowed(path) {
		q += "=WAL"
	}
	stmt, _, err := c.Prepare(q)
	if err != nil {
		return false
	}
	defer stmt.Close()
	return stmt.Step() && strings.EqualFold(stmt.ColumnText(0), "wal")
}

// SQLWALAllowed: false for an in-memory database or a URI, and for a file on a
// network drive, where WAL's shared memory does not work across machines. A
// database already in WAL there stays in WAL (nothing switches it back).
func SQLWALAllowed(path string) bool {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	vol := filepath.VolumeName(abs)
	if v, ok := sqlWALVolumes.Load(vol); ok {
		return v.(bool)
	}
	ok := !sqlVolumeRemote(vol)
	sqlWALVolumes.Store(vol, ok)
	return ok
}

var sqlWALVolumes sync.Map // volume name -> WAL allowed
