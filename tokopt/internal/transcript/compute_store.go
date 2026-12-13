package transcript

// compute_store.go: compute-cache.db, the SQLite file behind the result cache
// and the projections of compute_cache.go.
//
// One SQLite file instead of a file per entry: on Windows each file open
// costs about 2 ms, as much as recomputing many results. It is its own file,
// not dashboard-cache.db, because the dashboard build holds one write
// transaction on that one for the whole build, and hooks store results here
// while a build runs. Every store is its own short transaction (the dashboard
// build batches its stores into transactions of at most computeBatchWindow,
// with a gap after each for other writers);
// a writer waits at most computeCacheBusy for another one, and any SQLite
// error is a miss (lookup) or a skipped store.
//
// Layout 2 (user_version 2):
//   - data is zstd-compressed (projections are JSON lines, 5-10x smaller);
//   - each row names its kind, its version (scan version for results, format
//     version for projections) and the transcript it came from, so rows of
//     another version and rows of deleted transcripts can be dropped;
//   - bytes is the row's stored size, for the size cap;
//   - auto_vacuum=INCREMENTAL, so freed pages can be given back to the disk.
//
// The layout-1 file (uncompressed, keyed on the exe hash) is put aside on first
// open and a layout-2 file made; the next dashboard build copies its
// projections (still valid) and deletes it. Cleanup:
//   - prune (any process, at most hourly): results unused for 3 days,
//     projections unused for 30 days, rows of another version unused for an
//     hour; bounded per run so the write lock stays short.
//   - maintain (the dashboard build only, never a hook): rows whose transcript
//     no longer exists (daily), least recently used rows past the size cap
//     (TOKEN_OPTIMIZER_COMPUTE_CACHE_MB, default 512), then free pages back
//     to the disk when they are a large share of the file.

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/klauspost/compress/zstd"
	"github.com/ncruces/go-sqlite3"
)

const (
	computeCacheTTL = 72 * time.Hour
	projectionTTL   = 30 * 24 * time.Hour
	// projectionCacheMax: a larger projection is rebuilt each time rather than
	// held whole in SQLite (and copied whole out of it by every reader).
	projectionCacheMax = 64 << 20
	ComputeCacheName   = "compute-cache.db"
	computeCacheBusy   = 250 * time.Millisecond // hooks must not wait longer for a write
	computePruneEvery  = time.Hour
	computePathsEvery  = 24 * time.Hour
	computeStaleGrace  = time.Hour // another tokopt version may still be running
	// computeSchema is the user_version of compute-cache.db.
	computeSchema    = 2
	computeSchemaOld = 1 // uncompressed, keyed on the exe hash: deleted
	// computeCacheMaxDefault caps the file (TOKEN_OPTIMIZER_COMPUTE_CACHE_MB).
	computeCacheMaxDefault = 512 << 20
	// The file is shrunk when free pages are over both of these.
	computeVacuumMinFree  = 16 << 20
	computeVacuumMinShare = 0.2
)

// computeRow names an entry: its key and what the maintenance reads.
type computeRow struct {
	key, kind, path string
	ver             int
}

var (
	computeZOnce sync.Once
	computeZEnc  *zstd.Encoder
	computeZDec  *zstd.Decoder
)

// computeZ returns the shared zstd encoder and decoder (nil when they cannot
// be made: nothing is stored, nothing is served).
func computeZ() (*zstd.Encoder, *zstd.Decoder) {
	computeZOnce.Do(func() {
		// As many coders as a dashboard scan runs workers: each keeps its own
		// window and tables, and twelve of each (GOMAXPROCS) added hundreds of
		// MB to a build's peak.
		n := max(1, min(4, runtime.GOMAXPROCS(0)))
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault),
			zstd.WithEncoderConcurrency(n), zstd.WithLowerEncoderMem(true))
		if err != nil {
			return
		}
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(n), zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxMemory(2*projectionCacheMax))
		if err != nil {
			return
		}
		computeZEnc, computeZDec = enc, dec
	})
	return computeZEnc, computeZDec
}

// computeStore is compute-cache.db: the results and projections tables. A
// projection's key is "<profile>|v<format>|<path>" and its deps are empty.
type computeStore struct {
	mu   sync.Mutex // one connection: calls from several goroutines take turns
	c    *sqlite3.Conn
	tabs map[string]*computeTable
	// The open batch transaction (ComputeCacheBatch): its stored bytes and the
	// timer that commits it; txEnd is when the last one ended (or failed to
	// begin), for the gap.
	inTx    bool
	txBytes int64
	txTimer *time.Timer
	txEnd   time.Time
}

// Batched stores (the dashboard build only, ComputeCacheBatch): the stores
// share one write transaction, committed computeBatchWindow after it began,
// once computeBatchBytes are stored in it (the dirty pages are bounded: SQLite
// spills them to the WAL, nothing waits in Go memory), and before any other
// transaction, the maintenance or the close. One commit per row made a cold
// build commit thousands of times. A process that dies with a batch open loses
// those rows only: they are rebuilt at the next miss.
//
// The batch holds the write lock for its whole window, and a build stores
// without pause, so after each batch no new one opens for computeBatchGap:
// stores in the gap commit on their own, each a short transaction. Another
// writer (a hook, another build) waits on the lock with SQLite's busy handler,
// which retries about every millisecond, so it gets in during the gap; it may
// wait up to one window for that, about 100 ms of its computeCacheBusy. When
// BEGIN IMMEDIATE itself fails (another writer held the lock for all of
// computeCacheBusy), the store is dropped rather than waiting as long again in
// autocommit with the connection's mutex held, and a gap starts.
const (
	computeBatchWindow = 100 * time.Millisecond
	computeBatchGap    = 25 * time.Millisecond
	computeBatchBytes  = 8 << 20
)

var computeBatching atomic.Bool

// ComputeCacheBatch batches the stores of this process until the returned
// stop runs; stop commits what is pending.
func ComputeCacheBatch() (stop func()) {
	computeBatching.Store(true)
	return func() {
		computeBatching.Store(false)
		if s := ComputeDB; s != nil {
			s.mu.Lock()
			s.commitLocked()
			s.mu.Unlock()
		}
	}
}

// commitLocked commits the open batch, if any (s.mu held). A failed commit
// rolls back: those rows are only cache. When even that leaves the connection
// in the transaction, every later store would join it unseen while it keeps
// the write lock: the connection is closed instead (which rolls it back) and
// the process goes on without the cache.
func (s *computeStore) commitLocked() {
	if !s.inTx {
		return
	}
	s.inTx, s.txBytes = false, 0
	if s.txTimer != nil {
		s.txTimer.Stop()
		s.txTimer = nil
	}
	if s.c == nil {
		return
	}
	if s.c.Exec("COMMIT") != nil && !s.rollback() {
		s.close()
	}
	s.txEnd = time.Now()
}

// rollback ends the connection's transaction, if it is in one. A ROLLBACK can
// fail too, so it is tried twice; false: the transaction is still open.
func (s *computeStore) rollback() bool {
	for range 2 {
		if s.c.GetAutocommit() {
			return true
		}
		_ = s.c.Exec("ROLLBACK")
	}
	return s.c.GetAutocommit()
}

// beginLocked opens a batch transaction when batching is on, none is open and
// the gap after the last one is over (s.mu held). batched: the store joins the
// batch; skip: BEGIN IMMEDIATE failed, the store is dropped. Neither: the store
// runs on its own, as without batching.
func (s *computeStore) beginLocked() (batched, skip bool) {
	if s.inTx {
		return true, false
	}
	if !computeBatching.Load() || time.Since(s.txEnd) < computeBatchGap {
		return false, false
	}
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		s.txEnd = time.Now()
		return false, true
	}
	s.inTx, s.txBytes = true, 0
	s.txTimer = time.AfterFunc(computeBatchWindow, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commitLocked()
	})
	return true, false
}

type computeTable struct {
	get, put, touch *sqlite3.Stmt
}

var computeTables = []string{"results", "projections"}

// computeOpenAttempts: the second open follows the deletion of a layout-1 file.
const computeOpenAttempts = 2

func openComputeStore(root string) *computeStore {
	if root == "" {
		return nil
	}
	path := filepath.Join(root, ComputeCacheName)
	for range computeOpenAttempts {
		c := platform.CacheDBOpen(path, computeCacheBusy)
		if c == nil {
			return nil
		}
		s := &computeStore{c: c, tabs: map[string]*computeTable{}}
		switch s.schema() {
		case computeLayoutOK:
			if !s.prepare() {
				s.close()
				return nil
			}
			s.prune(time.Now())
			return s
		case computeLayoutOld:
			s.close()
			if !computeRetireOld(path) {
				return nil // another process still has it open: no cache this time
			}
		default:
			s.close()
			return nil
		}
	}
	return nil
}

// computeOldSuffix names a layout-1 file put aside for ComputeMigrateOld.
const computeOldSuffix = ".v1"

// computeRetireOld puts the layout-1 file aside (renamed, for its projections:
// they are still valid, and rebuilding them is a cold build) or, when one is
// already aside or its WAL is still there, deletes it. False when it could not
// be moved or deleted (another process has it open).
func computeRetireOld(path string) bool {
	old := path + computeOldSuffix
	if _, err := os.Stat(old); os.IsNotExist(err) {
		if _, err := os.Stat(path + "-wal"); os.IsNotExist(err) { // the last close folded it in
			_ = os.Remove(path + "-shm")
			if os.Rename(path, old) == nil {
				return true
			}
		}
	}
	return computeRemoveFile(path)
}

// ComputeMigrateOld copies the projections of a layout-1 file put aside by
// computeRetireOld into the store (compressed, most recently used first, up
// to 90% of the size cap or computeMigrateBudget), then deletes the old file.
// The dashboard build calls it before its units run; a hook never does.
// Results are not copied: they were keyed on the old binary's hash.
func ComputeMigrateOld(root string) int {
	if root == "" || os.Getenv("TOKOPT_COMPUTE_CACHE") == "0" {
		return 0
	}
	old := filepath.Join(root, ComputeCacheName) + computeOldSuffix
	if _, err := os.Stat(old); err != nil {
		return 0
	}
	ColComputeCacheOnce.Do(func() { InitComputeCache(root) })
	return ComputeDB.migrateOld(old)
}

// migrateOld is ComputeMigrateOld for the file old.
func (s *computeStore) migrateOld(old string) (moved int) {
	enc, _ := computeZ()
	if s == nil || enc == nil {
		return 0
	}
	c := platform.CacheDBOpen(old, computeCacheBusy)
	if c == nil {
		computeRemoveFile(old)
		return 0
	}
	keep := false // the store was busy: try again at the next build
	defer func() {
		_ = c.Close()
		if !keep {
			computeRemoveFile(old)
		}
	}()
	if v, ok := platform.CacheDBInt(c, "PRAGMA user_version"); !ok || v != computeSchemaOld {
		return 0
	}
	src, _, err := c.Prepare("SELECT key, size, mtime, used, data FROM projections ORDER BY used DESC")
	if err != nil {
		return 0
	}
	defer func() { _ = src.Close() }()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLocked(); s.c == nil {
		return 0
	}
	// A row stored since the old file was put aside is newer: it stays.
	put, _, err := s.c.Prepare("INSERT OR IGNORE INTO projections" +
		" (key, kind, ver, path, size, mtime, used, bytes, deps, data) VALUES (?,?,?,?,?,?,?,?,?,?)")
	if err != nil {
		return 0
	}
	defer func() { _ = put.Close() }()
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		keep = true
		return 0
	}
	prefix := "|v" + pyx.Itoa64(int64(FormatVersion)) + "|"
	budget := computeCacheMaxBytes() * 9 / 10
	deadline := time.Now().Add(computeMigrateBudget)
	var total int64
	for src.Step() && time.Now().Before(deadline) && total < budget {
		key := src.ColumnText(0)
		profile, rest, ok := strings.Cut(key, prefix)
		if !ok || profile == "" || rest == "" {
			continue // another format version: never read again
		}
		z := enc.EncodeAll(src.ColumnRawBlob(4), nil)
		stored := int64(len(z) + len(key) + len(rest) + 64)
		if put.BindText(1, key) != nil || put.BindText(2, profile) != nil || put.BindInt64(3, int64(FormatVersion)) != nil ||
			put.BindText(4, rest) != nil || put.BindInt64(5, src.ColumnInt64(1)) != nil || put.BindInt64(6, src.ColumnInt64(2)) != nil ||
			put.BindInt64(7, src.ColumnInt64(3)) != nil || put.BindInt64(8, stored) != nil ||
			put.BindBlob(9, []byte{}) != nil || put.BindBlob(10, z) != nil || put.Exec() != nil {
			_ = put.Reset()
			s.rollback()
			return 0
		}
		_ = put.Reset()
		total += stored
		moved++
	}
	if s.c.Exec("COMMIT") != nil {
		s.rollback()
		return 0
	}
	return moved
}

// computeMigrateBudget bounds ComputeMigrateOld (about 300 MB of projections
// compress in a few seconds).
const computeMigrateBudget = 30 * time.Second

// computeRemoveFile deletes the database with its WAL and shared-memory files,
// the WAL first: a new database must never meet an old WAL. False when any of
// them is still there (another process has it open).
func computeRemoveFile(path string) bool {
	for _, p := range []string{path + "-wal", path + "-shm", path} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

type computeLayout int

const (
	computeLayoutOK computeLayout = iota
	computeLayoutOld
	computeLayoutOther // unreadable, or a newer tokopt's layout: run without the cache
)

// schema creates the tables once (user_version tells they exist, so a hook
// that opens the store does not take the write lock).
func (s *computeStore) schema() computeLayout {
	v, ok := platform.CacheDBInt(s.c, "PRAGMA user_version")
	switch {
	case !ok:
		return computeLayoutOther
	case v == computeSchema:
		return computeLayoutOK
	case v == computeSchemaOld:
		return computeLayoutOld
	case v != 0:
		return computeLayoutOther
	}
	// auto_vacuum can only be set before the first table exists; the switch to
	// WAL already wrote the header, so a VACUUM (instant on an empty file) makes
	// it take effect.
	if s.c.Exec("PRAGMA auto_vacuum=INCREMENTAL") == nil {
		_ = s.c.Exec("VACUUM")
	}
	const tab = ` (key TEXT PRIMARY KEY, kind TEXT NOT NULL, ver INTEGER NOT NULL, path TEXT NOT NULL,
		size INTEGER NOT NULL, mtime INTEGER NOT NULL, used INTEGER NOT NULL, bytes INTEGER NOT NULL,
		deps BLOB NOT NULL, data BLOB NOT NULL);`
	ddl := "BEGIN IMMEDIATE;"
	for _, t := range computeTables {
		ddl += "CREATE TABLE IF NOT EXISTS " + t + tab +
			"CREATE INDEX IF NOT EXISTS " + t + "_used ON " + t + "(used);" + computeVerIndex(t)
	}
	ddl += "CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v INTEGER NOT NULL);" +
		"PRAGMA user_version=" + pyx.Itoa64(computeSchema) + ";COMMIT"
	if err := s.c.Exec(ddl); err != nil {
		s.rollback()
		return computeLayoutOther
	}
	return computeLayoutOK
}

func (s *computeStore) prepare() bool {
	for _, t := range computeTables {
		var tab computeTable
		var err error
		if tab.get, _, err = s.c.Prepare("SELECT size, mtime, used, deps, data FROM " + t + " WHERE key=?"); err == nil {
			if tab.put, _, err = s.c.Prepare("INSERT OR REPLACE INTO " + t +
				" (key, kind, ver, path, size, mtime, used, bytes, deps, data) VALUES (?,?,?,?,?,?,?,?,?,?)"); err == nil {
				tab.touch, _, err = s.c.Prepare("UPDATE " + t + " SET used=? WHERE key=?")
			}
		}
		s.tabs[t] = &tab
		if err != nil {
			return false
		}
	}
	return true
}

// computeVerIndex is the DDL of the (ver, kind) index prune finds rows of
// another version with. A file made before it existed gets it at its next
// prune (IF NOT EXISTS: nothing else changes, no version bump).
func computeVerIndex(table string) string {
	return "CREATE INDEX IF NOT EXISTS " + table + "_ver ON " + table + "(ver, kind);"
}

// computeStaleRanges are WHERE terms, each one range of the (ver, kind)
// index, that together match the rows whose version is not their kind's
// current one: the gaps between the current (ver, kind) points.
func computeStaleRanges(table string) []string {
	if table == "projections" {
		f := strconv.Itoa(FormatVersion)
		return []string{"ver < " + f, "ver > " + f}
	}
	type point struct {
		ver  int64
		kind string
	}
	var pts []point
	for _, k := range []string{"session", "turns", "product", "counted"} {
		pts = append(pts, point{scanVersion(k), k})
	}
	// SQLite orders the index by ver, then kind in BINARY (byte) order.
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].ver != pts[j].ver {
			return pts[i].ver < pts[j].ver
		}
		return pts[i].kind < pts[j].kind
	})
	var out []string
	after := ""
	for _, p := range pts {
		tuple := "(" + pyx.Itoa64(p.ver) + ", '" + p.kind + "')"
		before := "(ver, kind) < " + tuple
		if after != "" {
			before = after + " AND " + before
		}
		out = append(out, before)
		after = "(ver, kind) > " + tuple
	}
	return append(out, after)
}

// Rows prune deletes per run and table: deleting a blob walks its pages while
// the write lock is held, and prune runs in hooks too.
const (
	computePruneResults     = 500
	computePruneProjections = 50
)

// computePruneSQL is the DELETE of one prune for table t: rows unused for ttl (the
// used index) and rows of another version unused for computeStaleGrace (the
// ver index; "+used" keeps the planner off the used index there, whose range
// is nearly the whole table).
func computePruneSQL(t string, n int64) string {
	ttl, limit := computeCacheTTL, computePruneResults
	if t == "projections" {
		ttl, limit = projectionTTL, computePruneProjections
	}
	stale := pyx.Itoa64(n - int64(computeStaleGrace/time.Second))
	parts := []string{"SELECT key FROM " + t + " WHERE used < " + pyx.Itoa64(n-int64(ttl/time.Second))}
	for _, r := range computeStaleRanges(t) {
		parts = append(parts, "SELECT key FROM "+t+" WHERE "+r+" AND +used < "+stale)
	}
	return "DELETE FROM " + t + " WHERE key IN (" + strings.Join(parts, " UNION ALL ") +
		" LIMIT " + strconv.Itoa(limit) + ");"
}

// prune drops results unused for computeCacheTTL, projections unused for
// projectionTTL and rows of another version, at most once per
// computePruneEvery across all processes.
func (s *computeStore) prune(now time.Time) {
	last, ok := platform.CacheDBInt(s.c, "SELECT v FROM meta WHERE k='pruned'")
	n := now.Unix()
	if !ok || (last <= n && n-last < int64(computePruneEvery/time.Second)) {
		return
	}
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		return // another process writes: it or a later one prunes
	}
	// A bounded number of rows per prune; what is left goes at the next one.
	sql := ""
	for _, t := range computeTables {
		sql += computeVerIndex(t) + computePruneSQL(t, n)
	}
	err := s.c.Exec(sql + "INSERT OR REPLACE INTO meta VALUES ('pruned', " + pyx.Itoa64(n) + ")")
	if err != nil || s.c.Exec("COMMIT") != nil {
		s.rollback()
	}
}

func (s *computeStore) close() {
	if s == nil || s.c == nil {
		return
	}
	if s.commitLocked(); s.c == nil {
		return // a failed commit closed it
	}
	for _, t := range s.tabs {
		for _, st := range []*sqlite3.Stmt{t.get, t.put, t.touch} {
			if st != nil {
				_ = st.Close()
			}
		}
	}
	_ = s.c.Close()
	s.c = nil
}

// lookup returns the deps and data of key in table t when they were made from
// a file of this size and mtime.
func (s *computeStore) lookup(t, key string, size, mtime int64) (deps, data []byte, ok bool) {
	if s == nil {
		return nil, nil, false
	}
	_, dec := computeZ()
	if dec == nil {
		return nil, nil, false
	}
	z, deps, ok := s.lookupRaw(t, key, size, mtime)
	if !ok {
		return nil, nil, false
	}
	// Decompressed outside the lock: other workers' lookups go on meanwhile.
	data, err := dec.DecodeAll(z, make([]byte, 0, 4*len(z)))
	if err != nil {
		return nil, nil, false
	}
	return deps, data, true
}

func (s *computeStore) lookupRaw(t, key string, size, mtime int64) (z, deps []byte, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil, nil, false
	}
	tab := s.tabs[t]
	st := tab.get
	defer func() { _ = st.Reset() }()
	if st.BindText(1, key) != nil || !st.Step() || st.ColumnInt64(0) != size || st.ColumnInt64(1) != mtime {
		return nil, nil, false
	}
	used := st.ColumnInt64(2)
	deps = st.ColumnBlob(3, nil)
	z = st.ColumnBlob(4, nil)
	_ = st.Reset()
	if now := time.Now().Unix(); now-used > 86400 {
		// Keep entries in use from being pruned (once a day is enough).
		if tab.touch.BindInt64(1, now) == nil && tab.touch.BindText(2, key) == nil {
			_ = tab.touch.Exec()
		}
		_ = tab.touch.Reset()
	}
	return z, deps, true
}

// store keeps deps and data as the entry of row in table t (its own
// transaction or the open batch; skipped when another writer holds the
// database too long).
func (s *computeStore) store(t string, row computeRow, size, mtime int64, deps, data []byte) {
	if s == nil {
		return
	}
	enc, _ := computeZ()
	if enc == nil {
		return
	}
	if deps == nil {
		deps = []byte{} // nil binds NULL
	}
	// Compressed before the lock is taken.
	z := enc.EncodeAll(data, make([]byte, 0, len(data)/4+64))
	stored := int64(len(z) + len(deps) + len(row.key) + len(row.path) + 64)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return
	}
	batched, skip := s.beginLocked()
	if skip {
		return
	}
	st := s.tabs[t].put
	if st.BindText(1, row.key) == nil && st.BindText(2, row.kind) == nil && st.BindInt64(3, int64(row.ver)) == nil &&
		st.BindText(4, row.path) == nil && st.BindInt64(5, size) == nil && st.BindInt64(6, mtime) == nil &&
		st.BindInt64(7, time.Now().Unix()) == nil && st.BindInt64(8, stored) == nil &&
		st.BindBlob(9, deps) == nil && st.BindBlob(10, z) == nil {
		_ = st.Exec()
	}
	_ = st.Reset()
	if batched {
		if s.txBytes += stored; s.txBytes >= computeBatchBytes {
			s.commitLocked()
		}
	}
}

// ---- maintenance -------------------------------------------------------------------

// computeCacheMaxBytes is the size cap of compute-cache.db.
func computeCacheMaxBytes() int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("TOKEN_OPTIMIZER_COMPUTE_CACHE_MB")), 10, 64); err == nil && v > 0 {
		return v << 20
	}
	return computeCacheMaxDefault
}

// ComputeCacheMaintain runs the maintenance of the store this process opened
// (a dashboard build opens it while it detects sessions). Only the dashboard
// build calls it: it can take a second or two, which a hook cannot spend.
func ComputeCacheMaintain() {
	if s := ComputeDB; s != nil {
		s.maintain(time.Now(), computeCacheMaxBytes())
	}
}

// computeMaintainStats is what one maintenance pass removed.
type computeMaintainStats struct {
	missing, evicted int
	vacuumed         bool
}

// maintain drops rows of transcripts that no longer exist (at most once per
// computePathsEvery), then the least recently used rows while the cache is
// over maxBytes, then gives free pages back when they are a large share of
// the file.
func (s *computeStore) maintain(now time.Time, maxBytes int64) (st computeMaintainStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitLocked(); s.c == nil {
		return
	}
	n := now.Unix()
	if last, ok := platform.CacheDBInt(s.c, "SELECT v FROM meta WHERE k='paths'"); ok && (last > n || n-last >= int64(computePathsEvery/time.Second)) {
		st.missing = s.dropMissing(n)
	}
	st.evicted = s.evict(maxBytes)
	st.vacuumed = s.vacuum()
	return st
}

// dropMissing deletes the rows whose transcript is gone (moved, renamed or
// deleted: its rows can never be served again).
func (s *computeStore) dropMissing(n int64) int {
	var missing []string
	stmt, _, err := s.c.Prepare("SELECT DISTINCT path FROM results UNION SELECT DISTINCT path FROM projections")
	if err != nil {
		return 0
	}
	deadline := time.Now().Add(2 * time.Second)
	complete := true
	for stmt.Step() {
		if time.Now().After(deadline) {
			complete = false // the rest waits for the next pass
			break
		}
		p := stmt.ColumnText(0)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			missing = append(missing, p)
		}
	}
	_ = stmt.Close()
	// path has no index: the missing paths go into a temp table first, so each
	// table is scanned once under the write lock, not once per path.
	if len(missing) > 0 && !s.stageMissing(missing) {
		return 0
	}
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		return 0
	}
	ok := true
	if len(missing) > 0 {
		for _, t := range computeTables {
			if s.c.Exec("DELETE FROM "+t+" WHERE path IN (SELECT path FROM temp.compute_missing)") != nil {
				ok = false
				break
			}
		}
	}
	if ok && complete {
		ok = s.c.Exec("INSERT OR REPLACE INTO meta VALUES ('paths', "+pyx.Itoa64(n)+")") == nil
	}
	if !ok || s.c.Exec("COMMIT") != nil {
		s.rollback()
		return 0
	}
	return len(missing)
}

// stageMissing fills temp.compute_missing (this connection's own temp
// database: no lock on the shared file) with paths.
func (s *computeStore) stageMissing(paths []string) bool {
	if s.c.Exec("CREATE TEMP TABLE IF NOT EXISTS compute_missing (path TEXT PRIMARY KEY);"+
		"BEGIN;DELETE FROM temp.compute_missing") != nil {
		s.rollback()
		return false
	}
	ins, _, err := s.c.Prepare("INSERT OR IGNORE INTO temp.compute_missing VALUES (?)")
	if err != nil {
		s.rollback()
		return false
	}
	defer func() { _ = ins.Close() }()
	for _, p := range paths {
		err := ins.BindText(1, p)
		if err == nil {
			err = ins.Exec()
		}
		_ = ins.Reset()
		if err != nil {
			s.rollback()
			return false
		}
	}
	if s.c.Exec("COMMIT") != nil {
		s.rollback()
		return false
	}
	return true
}

// evict deletes the least recently used rows (projections before results of
// the same day: a result is small and saves a whole parse) until the stored
// bytes are at 90% of maxBytes.
func (s *computeStore) evict(maxBytes int64) int {
	total, ok := platform.CacheDBInt(s.c, "SELECT (SELECT COALESCE(SUM(bytes), 0) FROM results) + (SELECT COALESCE(SUM(bytes), 0) FROM projections)")
	if !ok || total <= maxBytes {
		return 0
	}
	target := total - maxBytes*9/10
	type victim struct{ table, key string }
	var victims []victim
	stmt, _, err := s.c.Prepare("SELECT 'projections', key, bytes, used, 0 FROM projections UNION ALL " +
		"SELECT 'results', key, bytes, used, 1 FROM results ORDER BY used, 5")
	if err != nil {
		return 0
	}
	freed := int64(0)
	for freed < target && stmt.Step() {
		victims = append(victims, victim{stmt.ColumnText(0), stmt.ColumnText(1)})
		freed += stmt.ColumnInt64(2)
	}
	_ = stmt.Close()
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		return 0
	}
	dels := map[string]*sqlite3.Stmt{}
	defer func() {
		for _, d := range dels {
			_ = d.Close()
		}
	}()
	for _, t := range computeTables {
		d, _, err := s.c.Prepare("DELETE FROM " + t + " WHERE key = ?")
		if err != nil {
			s.rollback()
			return 0
		}
		dels[t] = d
	}
	for _, v := range victims {
		d := dels[v.table]
		err := d.BindText(1, v.key)
		if err == nil {
			err = d.Exec()
		}
		_ = d.Reset()
		if err != nil {
			s.rollback()
			return 0
		}
	}
	if s.c.Exec("COMMIT") != nil {
		s.rollback()
		return 0
	}
	return len(victims)
}

// vacuum gives the free pages back to the disk when they are over
// computeVacuumMinFree and computeVacuumMinShare of the file.
func (s *computeStore) vacuum() bool {
	free, ok1 := platform.CacheDBInt(s.c, "PRAGMA freelist_count")
	pages, ok2 := platform.CacheDBInt(s.c, "PRAGMA page_count")
	size, ok3 := platform.CacheDBInt(s.c, "PRAGMA page_size")
	if !ok1 || !ok2 || !ok3 || pages == 0 || free*size < computeVacuumMinFree ||
		float64(free) < computeVacuumMinShare*float64(pages) {
		return false
	}
	if s.c.Exec("PRAGMA incremental_vacuum") != nil {
		return false
	}
	// The WAL now holds the moved pages; a checkpoint writes them back and
	// truncates the file.
	_ = s.c.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return true
}
