package main

// db_statusbar.go: the status-bar cache files under <snapshot dir>/status-bar:
// global.json (+ pending copies), session-<key>.session and the refresh lock.
// No savings math here: unit statusbar-compute passes it in.
// Mirrors _measure/status_bar_refresh.py (write_cache, read_cache, seed_legacy,
// for_session), _measure/status_bar_lock.py and the _status_bar_* path helpers
// of _measure/dashboard.py.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	dbSBSchema       = 1
	dbSBRetention    = 30 * 24 * time.Hour
	dbSBOrphanAge    = 24 * time.Hour
	dbSBSessionReuse = 300 * time.Second
	dbSBSessionRetry = 30 * time.Second
	dbSBLockStale    = 120 * time.Second
)

// dbSBBucket is one session's realized savings (_realized_savings_buckets).
type dbSBBucket func() (tokens int64, usd float64, err error)

func dbSBDir(c *dbCtx) string             { return filepath.Join(c.SnapshotDir, "status-bar") }
func dbSBCachePath(c *dbCtx) string       { return filepath.Join(dbSBDir(c), "global.json") }
func dbSBLockPath(c *dbCtx) string        { return filepath.Join(dbSBDir(c), "global.refresh.lock") }
func dbSBPendingGlob(dir string) []string { return dbSBList(dir, "global-pending-", ".json") }

// dbSBKey is _status_bar_key: a file-name-safe key for a session id.
func dbSBKey(sid string) string {
	if pyStrLen(sid) <= 100 {
		return sid
	}
	sum := sha256.Sum256([]byte(sid))
	return pyHead(sid, 64) + "-" + hex.EncodeToString(sum[:])[:16]
}

// dbSBRetryDelay is retry_delay(failures), in seconds.
func dbSBRetryDelay(failures int) int {
	return min(600, 60<<min(max(0, failures-1), 6))
}

// dbSBFinite is _status_bar_finite: inf and nan become None.
func dbSBFinite(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return nil
		}
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, dbSBFinite(kv.v)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = dbSBFinite(e)
		}
		return out
	}
	return v
}

func dbSBHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails since go1.24
	return hex.EncodeToString(b[:])
}

// dbSBList lists dir/<prefix>*<suffix> (Windows glob: case-insensitive).
func dbSBList(dir, prefix, suffix string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if len(n) >= len(prefix)+len(suffix) && strings.HasPrefix(n, prefix) && strings.HasSuffix(n, suffix) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// dbSBAtomicWrite is atomic_write: three replace attempts while a reader holds
// the target open.
func dbSBAtomicWrite(path string, data pyObj) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+dbSBHex()+".tmp")
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(pyDumps(data, true, false)), 0o666); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err := os.Rename(tmp, path)
		if err == nil || !errors.Is(err, fs.ErrPermission) || attempt == 2 {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
}

// dbSBLoad is json.loads(path.read_text()); ok=false on OSError or ValueError.
func dbSBLoad(path string) (any, bool) {
	f := ptQReadJSON(path, false)
	return f.v, f.state == ptQFileOK
}

// dbSBStamp is data["computed_at"] when it is an int or float.
func dbSBStamp(data any) (float64, bool) {
	v, ok := dbGet(data, "computed_at")
	if !ok {
		return 0, false
	}
	switch v.(type) {
	case nil, string, pyObj, []any, map[string]any:
		return 0, false
	}
	return dbNum(v).float(), true
}

// dbStatusBarReadCache is read_cache: the newest of global.json and the pending
// copies, else the newest legacy per-session cache.
func dbStatusBarReadCache(c *dbCtx) (pyObj, bool) {
	type candidate struct {
		data            pyObj
		stamp, attempt  float64
		writtenUnixNano int64
	}
	var best *candidate
	path := dbSBCachePath(c)
	for _, p := range append([]string{path}, dbSBPendingGlob(filepath.Dir(path))...) {
		v, ok := dbSBLoad(p)
		data, isObj := v.(pyObj)
		if !ok || !isObj {
			continue
		}
		stamp, ok := dbSBStamp(data)
		if !ok {
			continue
		}
		cand := &candidate{data: data, stamp: stamp}
		if a, present := dbGet(data, "last_attempt"); present {
			switch a.(type) {
			case nil, string, pyObj, []any, map[string]any:
			default:
				cand.attempt = dbNum(a).float()
			}
		}
		if st, err := os.Stat(p); err == nil {
			cand.writtenUnixNano = st.ModTime().UnixNano()
		}
		if best == nil || cand.stamp > best.stamp || cand.stamp == best.stamp &&
			(cand.attempt > best.attempt || cand.attempt == best.attempt && cand.writtenUnixNano > best.writtenUnixNano) {
			best = cand
		}
	}
	if best != nil {
		return best.data, true
	}
	return dbSBSeedLegacy(c)
}

func dbSBSeedLegacy(c *dbCtx) (pyObj, bool) {
	var data pyObj
	var newest float64
	for _, p := range dbSBList(dbSBDir(c), "", ".json") {
		name := filepath.Base(p)
		if name == "global.json" || strings.HasPrefix(name, "compactions-") {
			continue
		}
		v, ok := dbSBLoad(p)
		d, isObj := v.(pyObj)
		if !ok || !isObj {
			continue
		}
		savings, _ := dbGet(d, "savings")
		stamp, hasStamp := dbSBStamp(d)
		if _, isDict := savings.(pyObj); !isDict || !hasStamp {
			continue
		}
		if data == nil || stamp > newest {
			data, newest = d, stamp
		}
	}
	if data == nil {
		return nil, false
	}
	data = pyObjSet(data, "stale", true)
	data = pyObjSet(data, "last_attempt", 0)
	data = pyObjSet(data, "failures", 0)
	data = pyObjSet(data, "refresh_failed", false)
	_ = dbSBAtomicWrite(dbSBCachePath(c), data)
	return data, true
}

// dbSBFreshStamp keeps computed_at strictly increasing inside the 1 s tie window.
func dbSBFreshStamp(c *dbCtx, prior pyObj) float64 {
	now := dbEpoch(c.Now())
	previous, ok := dbSBStamp(prior)
	if v, present := dbGet(prior, "computed_at"); !ok && present {
		if s, isStr := v.(string); isStr {
			f, err := strconv.ParseFloat(pyStrip(s), 64)
			previous, ok = f, err == nil
		}
	}
	if ok && now <= previous && previous < now+1.0 {
		return previous + 0.000001
	}
	return now
}

// dbStatusBarWriteCache is write_cache. savings nil = the computation failed;
// extras is poc_commands.status_extras (nil when it raised or has nothing).
func dbStatusBarWriteCache(c *dbCtx, savings any, reason string, extras pyObj) error {
	dir := dbSBDir(c)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	prior, havePrior := dbStatusBarReadCache(c)
	failed := savings == nil
	priorSavings, _ := dbGet(prior, "savings")
	stale := failed && havePrior && priorSavings != nil
	failures := int64(0)
	if failed {
		before := pyI(0)
		if v, ok := dbGet(prior, "failures"); ok {
			before = dbNum(v)
		}
		whole := before.i
		if before.isF {
			whole = int64(before.f)
		}
		failures = min(10, whole+1)
	}
	var computed any
	if stale {
		savings = priorSavings
		computed, _ = dbGet(prior, "computed_at")
	} else {
		computed = dbSBFreshStamp(c, prior)
	}
	noSavings := reason == "no savings recorded yet"
	var friendly any
	if savings == nil {
		friendly = "still counting savings"
		if noSavings {
			friendly = reason
		}
	}
	var lastAttempt any = 0
	if failed {
		lastAttempt = dbEpoch(c.Now())
	}
	data := pyObj{
		{"schema", dbSBSchema}, {"computed_at", computed}, {"savings", savings}, {"reason", friendly},
		{"stale", stale}, {"last_attempt", lastAttempt}, {"failures", failures},
		{"refresh_failed", failed && failures >= 2 && !noSavings},
	}
	for _, kv := range extras {
		data = pyObjSet(data, kv.k, kv.v)
	}
	err := dbSBAtomicWrite(dbSBCachePath(c), data)
	switch {
	case errors.Is(err, fs.ErrPermission):
		if err := dbSBAtomicWrite(filepath.Join(dir, "global-pending-"+dbSBHex()+".json"), data); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		dbSBDropOlderPending(dir, dbNum(computed).float())
	}
	dbSBRetain(c, dir)
	return nil
}

// dbSBDropOlderPending removes pending files no newer than global.json.
func dbSBDropOlderPending(dir string, computedAt float64) {
	for _, p := range dbSBPendingGlob(dir) {
		v, ok := dbSBLoad(p)
		stamp, has := dbSBStamp(v)
		if !ok || !has || stamp <= computedAt {
			_ = os.Remove(p)
		}
	}
}

func dbSBRetain(c *dbCtx, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := c.Now()
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		age := now.Sub(st.ModTime())
		orphan := dbHasAnySuffix(e.Name(), ".tmp", ".stale", ".release") && age > dbSBOrphanAge
		if orphan || dbHasAnySuffix(e.Name(), ".json", ".session") && age > dbSBRetention {
			_ = os.Remove(p)
		}
	}
}

func dbHasAnySuffix(s string, suffixes ...string) bool {
	for _, x := range suffixes {
		if strings.HasSuffix(s, x) {
			return true
		}
	}
	return false
}

// ---- per-session figures -------------------------------------------------------

func dbSBSessionPath(c *dbCtx, sid string) string {
	return filepath.Join(dbSBDir(c), "session-"+dbSBKey(sid)+".session")
}

func dbSBSaveSession(path string, values pyObj) {
	if os.MkdirAll(filepath.Dir(path), 0o777) == nil {
		_ = dbSBAtomicWrite(path, values)
	}
}

// dbSBSessionValues reads both figures; ok=false on OSError, ValueError,
// TypeError or KeyError.
func dbSBSessionValues(path string) (pyObj, bool) {
	v, ok := dbSBLoad(path)
	if !ok {
		return nil, false
	}
	tokens, ok1 := dbGet(v, "session_tokens")
	usd, ok2 := dbGet(v, "session_usd")
	if !ok1 || !ok2 {
		return nil, false
	}
	return pyObj{{"session_tokens", tokens}, {"session_usd", usd}}, true
}

func dbSBMerge(savings, values pyObj) pyObj {
	out := append(pyObj{}, savings...)
	for _, kv := range values {
		out = pyObjSet(out, kv.k, kv.v)
	}
	return out
}

// dbStatusBarForSession is for_session: the shared savings with this session's
// own figures, reused for 300 s. nil savings stay nil.
func dbStatusBarForSession(c *dbCtx, sid string, savings pyObj, bucket dbSBBucket) pyObj {
	if savings == nil {
		return nil
	}
	path := dbSBSessionPath(c, sid)
	if st, err := os.Stat(path); err == nil && c.Now().Sub(st.ModTime()) < dbSBSessionReuse {
		if values, ok := dbSBSessionValues(path); ok {
			return dbSBMerge(savings, values)
		}
	}
	tokens, usd, err := bucket()
	if err == nil {
		values := pyObj{{"session_tokens", tokens}, {"session_usd", usd}}
		dbSBSaveSession(path, values)
		return dbSBMerge(savings, values)
	}
	values, ok := dbSBSessionValues(path)
	if !ok {
		values = pyObj{{"session_tokens", nil}, {"session_usd", nil}}
	}
	// Keep what we have and wait 30 s before querying again.
	dbSBSaveSession(path, values)
	stamp := c.Now().Add(dbSBSessionRetry - dbSBSessionReuse)
	_ = os.Chtimes(path, stamp, stamp)
	return dbSBMerge(savings, values)
}

// ---- refresh lock --------------------------------------------------------------

// dbSBGuard holds one of 16 fixed kernel locks around a marker transition.
func dbSBGuard(lock string) (func(), bool) {
	sum := sha256.Sum256([]byte(filepath.Base(lock)))
	name := ".status-refresh-guard-" + strconv.FormatInt(int64(sum[0]&15), 16)
	return ssResetLock(filepath.Join(filepath.Dir(lock), name), 50*time.Millisecond)
}

// dbSBOwner reads "<token> <pid>" from the marker.
func dbSBOwner(lock string) (string, int64) {
	b, err := os.ReadFile(lock)
	if err != nil {
		return "", 0
	}
	for _, x := range b {
		if x >= utf8.RuneSelf { // UnicodeDecodeError
			return "", 0
		}
	}
	parts := strings.Fields(string(b))
	if len(parts) == 0 {
		return "", 0
	}
	if len(parts) != 2 {
		return parts[0], 0
	}
	pid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", 0
	}
	return parts[0], pid
}

func dbSBPublish(lock, token string) error {
	pid := strconv.Itoa(os.Getpid())
	tmp := filepath.Join(filepath.Dir(lock), ".status-refresh-owner-"+pid+"-"+dbSBHex()+".tmp")
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(token + " " + pid)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return err
	}
	return os.Rename(tmp, lock)
}

// dbSBSweep removes day-old publish temps of dead processes, for at most 10 ms.
func dbSBSweep(dir string) {
	deadline := time.Now().Add(10 * time.Millisecond)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !time.Now().Before(deadline) {
			return
		}
		rest, ok1 := strings.CutPrefix(e.Name(), ".status-refresh-owner-")
		rest, ok2 := strings.CutSuffix(rest, ".tmp")
		pidText, token, ok3 := strings.Cut(rest, "-")
		if !ok1 || !ok2 || !ok3 || len(token) != 32 || strings.Trim(token, "0123456789abcdef") != "" {
			continue
		}
		pid, err := strconv.ParseInt(pidText, 10, 64)
		if err != nil || pid < 0 {
			continue
		}
		info, err := e.Info()
		if err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > dbSBOrphanAge && prrOwnerIsGone(pid) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// dbStatusBarAcquire takes the single refresh marker; "" = somebody else has it.
func dbStatusBarAcquire(c *dbCtx) string {
	lock := dbSBLockPath(c)
	if os.MkdirAll(filepath.Dir(lock), 0o777) != nil {
		return ""
	}
	release, held := dbSBGuard(lock)
	if !held {
		return ""
	}
	defer release()
	dbSBSweep(filepath.Dir(lock))
	if st, err := os.Stat(lock); err == nil {
		_, pid := dbSBOwner(lock)
		if time.Since(st.ModTime()) < dbSBLockStale || pid != 0 && !prrOwnerIsGone(pid) {
			return ""
		}
		if os.Remove(lock) != nil {
			return ""
		}
	}
	token := dbSBHex()
	if dbSBPublish(lock, token) != nil {
		return ""
	}
	return token
}

// dbStatusBarAdopt: a detached child must still own the marker before it starts.
func dbStatusBarAdopt(c *dbCtx, token string) bool {
	return dbSBOwned(c, token, func(lock string) error { return dbSBPublish(lock, token) })
}

// dbStatusBarRelease removes the marker only while token still owns it.
func dbStatusBarRelease(c *dbCtx, token string) bool {
	return dbSBOwned(c, token, os.Remove)
}

func dbSBOwned(c *dbCtx, token string, act func(lock string) error) bool {
	if token == "" {
		return false
	}
	lock := dbSBLockPath(c)
	release, held := dbSBGuard(lock)
	if !held {
		return false
	}
	defer release()
	owner, _ := dbSBOwner(lock)
	return owner == token && act(lock) == nil
}
