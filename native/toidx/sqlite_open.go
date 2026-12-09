package main

// sqlite_open.go: the one place tokopt opens an SQLite database. Every
// connection gets the same open flags for its kind (read-write and created
// when missing, or read-only, optionally a file: URI) and its busy timeout set
// before the first statement. What differs per database is chosen by the
// caller through sqlOpenOpts:
//
//   - wal: journal_mode=WAL, best effort (sqlTryWAL).
//   - syncNormal: synchronous=NORMAL (a commit does not wait for the disk;
//     in WAL a crash can lose the last commits but never corrupts the file).
//     Only where it was already set: the cache databases, the session stores
//     (ptStore) and the trends.db writers that set it themselves.
//   - sizeLimit: journal_size_limit=64 MiB, for the cache databases whose
//     blobs grow the WAL.
//
// foreign_keys is never turned on: no schema declares a foreign key.

import (
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

type sqlOpenOpts struct {
	busy       time.Duration // busy timeout (0: fail at once on a lock)
	readOnly   bool          // SQLITE_OPEN_READONLY: no file is created, the journal mode is left alone
	uri        bool          // path is a file: URI (?mode=ro, &immutable=1)
	fts        bool          // register the fts5 module
	wal        bool          // journal_mode=WAL, best effort (see sqlTryWAL)
	syncNormal bool          // synchronous=NORMAL
	sizeLimit  bool          // journal_size_limit=64 MiB
}

// sqlOpen opens the database at path with o. A failing open or setting
// closes the connection and returns the error; only WAL is best effort.
func sqlOpen(path string, o sqlOpenOpts) (*sqlite3.Conn, error) {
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
	if err := c.BusyTimeout(o.busy); err != nil {
		return fail(err)
	}
	if o.fts {
		if err := fts5.Register(c); err != nil {
			return fail(err)
		}
	}
	if o.wal && !o.readOnly {
		sqlTryWAL(c, path)
	}
	if o.syncNormal {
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

// sqlTryWAL switches the database to WAL. Any failure keeps the current mode:
// the database works as before, only without WAL's concurrency.
func sqlTryWAL(c *sqlite3.Conn, path string) {
	_ = c.Exec("PRAGMA journal_mode=WAL")
}
