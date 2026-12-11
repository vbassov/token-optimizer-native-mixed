package transcript

// Result cache for "tokopt compute". A dashboard regen sends every transcript
// of its window each time, and a job's result depends only on the job line,
// the scan's version (scan_versions.go) and the parts of the context file the
// job read. Each ok result is a row of the results table of
// <cache>/compute-cache.db (compute_store.go), served again while the source
// still has that size and mtime, the same rule as the projections (the
// projections table, keyed by profile and path). One row per key: a newer
// version of the transcript replaces the older one.
//
// key = sha256(scan version, kind base, job line), where the kind base is what a
// kind reads from the context file as a whole: nothing for "counted" and
// "product", the format version for "turns", the version and the installed
// skills for "session". The price cards and the time-zone table are not in
// the key: they change between runs (Python adds every new model string to
// the context file, and moves the table's end once a day), and keying on
// them made each such change re-run every job. Instead the entry records the
// cards it priced with (model -> card digest) and, for "session", the table
// entries covering the seconds it converted; it is served only while the
// current context gives the same cards and the same entries over that range.
// Results that are not "ok" are never stored.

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ComputeDB *computeStore // nil = cache off

// computeCacheFormat changes when the key or the entry layout does.
const computeCacheFormat = "3"

// legacyCacheDirs held one file per entry before compute-cache.db.
var (
	legacyCacheDirs = []string{"compute", "session", "turns", "product"}
	LegacyCacheOnce sync.Once
)

func InitComputeCache(cacheDir string) {
	if os.Getenv("TOKOPT_COMPUTE_CACHE") == "0" {
		return
	}
	start := time.Now()
	ComputeDB = openComputeStore(cacheDir)
	if os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMING") == "1" {
		fmt.Fprintf(os.Stderr, "timing compute-cache-open %.1fms\n", float64(time.Since(start).Microseconds())/1000)
	}
}

// RemoveLegacyCacheDirs deletes <root>/compute, session, turns and product, the
// file-per-entry caches compute-cache.db replaced; nothing else under root.
// A link or junction in their place is left alone. The dashboard build calls
// it (a running older tokopt may write them again: deleted at the next build).
func RemoveLegacyCacheDirs(root string) {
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

// CloseComputeCache closes the store before the process exits: the last
// connection to close folds the WAL back into the database, so the next
// process to open it does not replay the WAL first (tens of ms).
func CloseComputeCache() {
	if s := ComputeDB; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.close()
	}
}

// ---- projections -----------------------------------------------------------------

// ProjectionOf returns the p projection of src as the file was at size and
// mtime: cached, or built from the file and cached. changed: the file no
// longer has that size and mtime (a running session appended), nothing built.
func ProjectionOf(p profile, src string, size, mtime int64) (data []byte, changed bool, err error) {
	// The format version is part of the key: a tokopt that projects differently
	// bumps FormatVersion and never reads an older projection.
	key := p.name + "|v" + pyx.Itoa64(int64(FormatVersion)) + "|" + src
	if _, b, ok := ComputeDB.lookup("projections", key, size, mtime); ok {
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
		ComputeDB.store("projections", computeRow{key: key, kind: p.name, ver: FormatVersion, path: src},
			size, mtime, nil, data)
	}
	return data, false, nil
}

// prepare fills the context's derived lookups: installed skill names,
// card digests and the per-kind key bases.
func (c *ComputeCtx) Prepare() {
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

func computeCacheKey(c *ComputeCtx, j ComputeJob) string {
	h := sha256.New()
	// The scan's logical version (scan_versions.go) and the projection format
	// it reads, not the binary: a release that leaves the scan alone keeps it.
	fmt.Fprintf(h, "%s\x00%d\x00%d\x00", computeCacheFormat, scanVersion(j.Kind), FormatVersion)
	if c != nil {
		h.Write(c.keyBase[j.Kind])
	}
	h.Write([]byte{0})
	for _, s := range []string{j.Kind, j.Src, j.Reason, j.Ws, j.We} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// computeResultRow is the row a job's result is stored as.
func computeResultRow(c *ComputeCtx, j ComputeJob) computeRow {
	return computeRow{key: computeCacheKey(c, j), kind: j.Kind, ver: int(scanVersion(j.Kind)), path: j.Src}
}

// ---- dependencies --------------------------------------------------------------

// computeDeps is what a job read from the price cards and the time-zone
// table (JobState records it while the job runs).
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
func (c *ComputeCtx) tzRange(lo, hi int64) ([][2]int64, bool) {
	if len(c.TZ) == 0 || lo > hi || lo < c.TZ[0][0] || hi >= c.TZMax {
		return nil, false
	}
	i := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > lo }) - 1
	k := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > hi }) - 1
	return c.TZ[i : k+1], true
}

func encodeDeps(c *ComputeCtx, d *computeDeps) ([]byte, bool) {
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
func depsHold(c *ComputeCtx, b []byte) bool {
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

func cachedResult(c *ComputeCtx, j ComputeJob, size, mtime int64) ([]byte, bool) {
	if ComputeDB == nil {
		return nil, false
	}
	deps, result, ok := ComputeDB.lookup("results", computeCacheKey(c, j), size, mtime)
	if !ok || !depsHold(c, deps) || !pyx.ValidJSON(result) {
		return nil, false
	}
	return result, true
}

// storeResult keeps an ok result; d is what the job read from the context
// (nil for kinds that read none of it).
func storeResult(c *ComputeCtx, j ComputeJob, d *computeDeps, size, mtime int64, result []byte) {
	if ComputeDB == nil || !pyx.ValidJSON(result) {
		return
	}
	deps, ok := encodeDeps(c, d)
	if !ok {
		return
	}
	// Replaces the result of an older version of the same transcript.
	ComputeDB.store("results", computeResultRow(c, j), size, mtime, deps, result)
}
