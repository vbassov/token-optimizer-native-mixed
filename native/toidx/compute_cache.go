package main

// Result cache for "toidx compute". A dashboard regen sends every transcript
// of its window each time, and a job's result depends only on the job line,
// this binary and the parts of the context file the job read. Each ok result
// is a row of the results table of <cache>/compute-cache.db (key, size,
// mtime_ns, last use, dependencies, result JSON), served again while the
// source still has that size and mtime, the same rule as the projections
// (the projections table, keyed by profile and path). One row per key: a
// newer version of the transcript replaces the older one.
//
// One SQLite file instead of a file per entry: on Windows each file open
// costs about 2 ms, as much as recomputing many results. It is its own file,
// not dashboard-cache.db, because the dashboard build holds one write
// transaction on that one for the whole build, and hooks store results here
// while a build runs. Every store is its own short transaction; a writer waits
// at most computeCacheBusy for another one, and any SQLite error is a miss
// (lookup) or a skipped store.
//
// key = sha256(binary, kind base, job line), where the kind base is what a
// kind reads from the context file as a whole: nothing for "counted" and
// "product", the format version for "turns", the version and the installed
// skills for "session". The price cards and the time-zone table are not in
// the key: they change between runs (Python adds every new model string to
// the context file, and moves the table's end once a day), and keying on
// them made each such change re-run every job. Instead the entry records the
// cards it priced with (model -> card digest) and, for "session", the table
// entries covering the seconds it converted; it is served only while the
// current context gives the same cards and the same entries over that range.
// Results that are not "ok" are never stored. Results unused for 3 days and
// projections unused for 30 days are removed.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
)

var (
	computeDB      *computeStore // nil = cache off
	computeBinHash []byte
)

const (
	computeCacheTTL = 72 * time.Hour
	projectionTTL   = 30 * 24 * time.Hour
	// projectionCacheMax: a larger projection is rebuilt each time rather than
	// held whole in SQLite (and copied whole out of it by every reader).
	projectionCacheMax = 64 << 20
	computeCacheName   = "compute-cache.db"
	computeCacheBusy   = 250 * time.Millisecond // hooks must not wait longer for a write
	computePruneEvery  = time.Hour
	// computeSchema is the user_version of compute-cache.db.
	computeSchema = 1
)

// computeCacheFormat changes when the key or the entry layout does.
const computeCacheFormat = "2"

// legacyCacheDirs held one file per entry before compute-cache.db.
var (
	legacyCacheDirs = []string{"compute", "session", "turns", "product"}
	legacyCacheOnce sync.Once
)

func initComputeCache(cacheDir string) {
	if os.Getenv("TOIDX_COMPUTE_CACHE") == "0" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		return
	}
	eh := sha256.Sum256(bin)
	computeBinHash = eh[:]
	start := time.Now()
	computeDB = openComputeStore(cacheDir)
	if os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMING") == "1" {
		fmt.Fprintf(os.Stderr, "timing compute-cache-open %.1fms\n", float64(time.Since(start).Microseconds())/1000)
	}
}

// ---- store -----------------------------------------------------------------------

// computeStore is compute-cache.db: the results and projections tables, both
// (key, size, mtime, used, deps, data). A projection's key is
// "<profile>|<path>" and its deps are empty.
type computeStore struct {
	mu   sync.Mutex // one connection: calls from several goroutines take turns
	c    *sqlite3.Conn
	tabs map[string]*computeTable
}

type computeTable struct {
	get, put, touch *sqlite3.Stmt
}

func openComputeStore(root string) *computeStore {
	if root == "" {
		return nil
	}
	c := cacheDBOpen(filepath.Join(root, computeCacheName), computeCacheBusy)
	if c == nil {
		return nil
	}
	s := &computeStore{c: c, tabs: map[string]*computeTable{}}
	if !s.schema() {
		s.close()
		return nil
	}
	for _, t := range []string{"results", "projections"} {
		var tab computeTable
		var err error
		if tab.get, _, err = c.Prepare("SELECT size, mtime, used, deps, data FROM " + t + " WHERE key=?"); err == nil {
			if tab.put, _, err = c.Prepare("INSERT OR REPLACE INTO " + t + " VALUES (?,?,?,?,?,?)"); err == nil {
				tab.touch, _, err = c.Prepare("UPDATE " + t + " SET used=? WHERE key=?")
			}
		}
		s.tabs[t] = &tab
		if err != nil {
			s.close()
			return nil
		}
	}
	s.prune(time.Now())
	return s
}

// schema creates the tables once (user_version tells they exist, so a hook
// that opens the store does not take the write lock).
func (s *computeStore) schema() bool {
	if v, ok := cacheDBInt(s.c, "PRAGMA user_version"); !ok {
		return false
	} else if v == computeSchema {
		return true
	} else if v != 0 {
		return false // a newer tokopt's layout: leave it alone, run without the cache
	}
	const tab = ` (key TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime INTEGER NOT NULL,
		used INTEGER NOT NULL, deps BLOB NOT NULL, data BLOB NOT NULL);`
	err := s.c.Exec("BEGIN IMMEDIATE;" +
		"CREATE TABLE IF NOT EXISTS results" + tab +
		"CREATE TABLE IF NOT EXISTS projections" + tab +
		"CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v INTEGER NOT NULL);" +
		"PRAGMA user_version=" + itoa64(computeSchema) + ";COMMIT")
	if err != nil {
		_ = s.c.Exec("ROLLBACK")
		return false
	}
	return true
}

// prune drops results unused for computeCacheTTL and projections unused for
// projectionTTL, at most once per computePruneEvery across all processes.
func (s *computeStore) prune(now time.Time) {
	last, ok := cacheDBInt(s.c, "SELECT v FROM meta WHERE k='pruned'")
	n := now.Unix()
	if !ok || (last <= n && n-last < int64(computePruneEvery/time.Second)) {
		return
	}
	if s.c.Exec("BEGIN IMMEDIATE") != nil {
		return // another process writes: it or a later one prunes
	}
	// A bounded number of rows per prune: deleting a large blob walks its pages
	// while the write lock is held. What is left goes at the next prune.
	err := s.c.Exec("DELETE FROM results WHERE key IN (SELECT key FROM results WHERE used < " +
		itoa64(n-int64(computeCacheTTL/time.Second)) + " LIMIT 500)" +
		";DELETE FROM projections WHERE key IN (SELECT key FROM projections WHERE used < " +
		itoa64(n-int64(projectionTTL/time.Second)) + " LIMIT 50)" +
		";INSERT OR REPLACE INTO meta VALUES ('pruned', " + itoa64(n) + ")")
	if err != nil || s.c.Exec("COMMIT") != nil {
		_ = s.c.Exec("ROLLBACK")
	}
}

// removeLegacyCacheDirs deletes <root>/compute, session, turns and product, the
// file-per-entry caches compute-cache.db replaced; nothing else under root.
// A link or junction in their place is left alone. The dashboard build calls
// it (a running older tokopt may write them again: deleted at the next build).
func removeLegacyCacheDirs(root string) {
	if root == "" {
		return
	}
	for _, name := range legacyCacheDirs {
		p := filepath.Join(root, name)
		if fi, err := os.Lstat(p); err == nil && fi.Mode().Type() == os.ModeDir {
			_ = os.RemoveAll(p)
		}
	}
}

// closeComputeCache closes the store before the process exits: the last
// connection to close folds the WAL back into the database, so the next
// process to open it does not replay the WAL first (tens of ms).
func closeComputeCache() {
	if s := computeDB; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.close()
	}
}

func (s *computeStore) close() {
	if s == nil || s.c == nil {
		return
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
	data = st.ColumnBlob(4, []byte{})
	_ = st.Reset()
	if now := time.Now().Unix(); now-used > 86400 {
		// Keep entries in use from being pruned (once a day is enough).
		if tab.touch.BindInt64(1, now) == nil && tab.touch.BindText(2, key) == nil {
			_ = tab.touch.Exec()
		}
		_ = tab.touch.Reset()
	}
	return deps, data, true
}

// store keeps deps and data as the entry of key in table t (its own
// transaction; skipped when another writer holds the database too long).
func (s *computeStore) store(t, key string, size, mtime int64, deps, data []byte) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return
	}
	if deps == nil {
		deps = []byte{} // nil binds NULL
	}
	if data == nil {
		data = []byte{}
	}
	st := s.tabs[t].put
	if st.BindText(1, key) == nil && st.BindInt64(2, size) == nil && st.BindInt64(3, mtime) == nil &&
		st.BindInt64(4, time.Now().Unix()) == nil && st.BindBlob(5, deps) == nil && st.BindBlob(6, data) == nil {
		_ = st.Exec()
	}
	_ = st.Reset()
}

// ---- projections -----------------------------------------------------------------

// projectionOf returns the p projection of src as the file was at size and
// mtime: cached, or built from the file and cached. changed: the file no
// longer has that size and mtime (a running session appended), nothing built.
func projectionOf(p profile, src string, size, mtime int64) (data []byte, changed bool, err error) {
	// The format version is part of the key: a tokopt that projects differently
	// bumps formatVersion and never reads an older projection.
	key := p.name + "|v" + itoa64(int64(formatVersion)) + "|" + src
	if _, b, ok := computeDB.lookup("projections", key, size, mtime); ok {
		return b, false, nil
	}
	f, err := os.Open(src)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	// Read exactly the bytes the stat described, so a concurrent append is
	// never half-included.
	data, err = projectReader(p, f, size)
	if err != nil {
		return nil, false, err
	}
	if st, err := os.Stat(src); err != nil || st.Size() != size || st.ModTime().UnixNano() != mtime {
		return nil, true, nil
	}
	if len(data) <= projectionCacheMax {
		computeDB.store("projections", key, size, mtime, []byte{}, data)
	}
	return data, false, nil
}

// prepare fills the context's derived lookups: installed skill names,
// card digests and the per-kind key bases.
func (c *computeCtx) prepare() {
	c.installed = map[string]bool{}
	for _, n := range c.Skills.Names {
		c.installed[n] = true
	}
	c.cardHash = make(map[string]string, len(c.Models))
	for m, card := range c.Models {
		b, err := json.Marshal(card)
		if err != nil {
			continue // never matches: entries priced with it are not served
		}
		sum := sha256.Sum256(b)
		c.cardHash[m] = hex.EncodeToString(sum[:16])
	}
	skills, _ := json.Marshal(c.Skills)
	c.keyBase = map[string][]byte{
		"turns":   []byte(fmt.Sprintf("v=%d", c.V)),
		"session": append([]byte(fmt.Sprintf("v=%d\x00", c.V)), skills...),
	}
}

func computeCacheKey(c *computeCtx, j computeJob) string {
	h := sha256.New()
	h.Write(computeBinHash)
	h.Write([]byte(computeCacheFormat))
	h.Write([]byte{0})
	if c != nil {
		h.Write(c.keyBase[j.kind])
	}
	h.Write([]byte{0})
	for _, s := range []string{j.kind, j.src, j.reason, j.ws, j.we} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// ---- dependencies --------------------------------------------------------------

// computeDeps is what a job read from the price cards and the time-zone
// table (jobState records it while the job runs).
type computeDeps struct {
	cards      map[string]bool
	tzLo, tzHi int64
	tzSet      bool
}

func (d *computeDeps) noteCard(model string) {
	if d.cards == nil {
		d.cards = map[string]bool{}
	}
	d.cards[model] = true
}

func (d *computeDeps) noteSecond(sec int64) {
	if !d.tzSet {
		d.tzLo, d.tzHi, d.tzSet = sec, sec, true
		return
	}
	d.tzLo, d.tzHi = min(d.tzLo, sec), max(d.tzHi, sec)
}

type depsTZ struct {
	Lo int64      `json:"lo"`
	Hi int64      `json:"hi"`
	E  [][2]int64 `json:"e"`
}

type depsRecord struct {
	M  [][2]string `json:"m"`
	TZ *depsTZ     `json:"tz"`
}

// tzRange is the table entries offsetAt can return for a second in [lo, hi],
// or ok=false when part of the range is outside the table.
func (c *computeCtx) tzRange(lo, hi int64) ([][2]int64, bool) {
	if len(c.TZ) == 0 || lo > hi || lo < c.TZ[0][0] || hi >= c.TZMax {
		return nil, false
	}
	i := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > lo }) - 1
	k := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > hi }) - 1
	return c.TZ[i : k+1], true
}

func encodeDeps(c *computeCtx, d *computeDeps) ([]byte, bool) {
	rec := depsRecord{M: [][2]string{}}
	if d != nil {
		names := make([]string, 0, len(d.cards))
		for m := range d.cards {
			names = append(names, m)
		}
		sort.Strings(names)
		for _, m := range names {
			h, ok := c.cardHash[m]
			if !ok {
				return nil, false
			}
			rec.M = append(rec.M, [2]string{m, h})
		}
		if d.tzSet {
			e, ok := c.tzRange(d.tzLo, d.tzHi)
			if !ok {
				return nil, false
			}
			rec.TZ = &depsTZ{d.tzLo, d.tzHi, e}
		}
	}
	b, err := json.Marshal(rec)
	return b, err == nil
}

// depsHold: the current context gives what the stored entry was built with.
func depsHold(c *computeCtx, b []byte) bool {
	var rec depsRecord
	if json.Unmarshal(b, &rec) != nil {
		return false
	}
	if len(rec.M) > 0 && c == nil {
		return false
	}
	for _, mh := range rec.M {
		if h, ok := c.cardHash[mh[0]]; !ok || h != mh[1] {
			return false
		}
	}
	if rec.TZ != nil {
		if c == nil {
			return false
		}
		e, ok := c.tzRange(rec.TZ.Lo, rec.TZ.Hi)
		if !ok || len(e) != len(rec.TZ.E) {
			return false
		}
		for i := range e {
			if e[i] != rec.TZ.E[i] {
				return false
			}
		}
	}
	return true
}

// ---- entries ---------------------------------------------------------------------

func cachedResult(c *computeCtx, j computeJob, size, mtime int64) ([]byte, bool) {
	if computeDB == nil {
		return nil, false
	}
	deps, result, ok := computeDB.lookup("results", computeCacheKey(c, j), size, mtime)
	if !ok || !depsHold(c, deps) || !validJSON(result) {
		return nil, false
	}
	return result, true
}

// storeResult keeps an ok result; d is what the job read from the context
// (nil for kinds that read none of it).
func storeResult(c *computeCtx, j computeJob, d *computeDeps, size, mtime int64, result []byte) {
	if computeDB == nil || !validJSON(result) {
		return
	}
	deps, ok := encodeDeps(c, d)
	if !ok {
		return
	}
	// Replaces the result of an older version of the same transcript.
	computeDB.store("results", computeCacheKey(c, j), size, mtime, deps, result)
}
