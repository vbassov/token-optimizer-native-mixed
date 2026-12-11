package collect

// col_bf_drain.go: the upgrade-drain bookkeeping at the end of collect.
//
//   - Port of sessions.py:2688-2694 (installed as colStepDrainEnd).
//   - Port of sessions._upgrade_drain_key / _upgrade_meta_get / _upgrade_meta_set /
//     _upgrade_drain_mark_done / _upgrade_drain_after_pass / _upgrade_drain_claim_lock /
//     _upgrade_drain_release_lock / _spawn_upgrade_drain / _upgrade_drain_days /
//     _run_upgrade_drain (sessions.py:2076-2221).
//   - Port of _measure/upgrade_drain_control.py: _marker, _write_marker,
//     _clean_temporaries, claim, publish_child, release, running, retry_ready,
//     backfill_pending.
//   - Port of trends._log_spawn_failure (trends.py:1423) and
//     baseline_provenance.install_evidence (baseline_provenance.py:26-111).
//
// The drain child is `tokopt upgrade-drain --quiet` (col_upgrade.go), which runs
// `python measure.py upgrade-drain --quiet` itself only when it hands off.
// A spawn that cannot start (no tokopt binary) is what Python's
// _spawn_upgrade_drain does on an exception: a spawn-failures.log line and
// False, never a hand-off (the collect has already committed).

import (
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	colBfDrainMeta         = "upgrade_drain_done"     // measure._UPGRADE_DRAIN_META
	colBfDrainAttemptsMeta = "upgrade_drain_attempts" // measure._UPGRADE_DRAIN_ATTEMPTS_META
	colBfDrainLockName     = "upgrade-drain.lock"     // measure._UPGRADE_DRAIN_LOCK_NAME
	colBfPricingVersion    = "9"                      // measure._COUNTED_PRICING_VERSION
	ColBfAppendLogMax      = 1 << 20                  // measure._APPEND_LOG_MAX_BYTES
	colBfTempChars         = "abcdefghijklmnopqrstuvwxyz0123456789_"
)

func init() { colStepDrainEnd = colUpgradeDrainEnd }

// Seams for the unit tests.
var (
	colBfUnixNow      = func() float64 { return float64(time.Now().UnixNano()) / 1e9 } // time.time()
	colBfOwnerIsGone  = checkpoint.PrrOwnerIsGone
	colBfDrainArgv    = colBfDefaultDrainArgv
	colBfStartDetach  = colBfStartDetached
	colBfExclusiveFor = checkpoint.PrrExclusive
)

// colUpgradeDrainEnd is sessions.py:2688-2694 (never raises).
func colUpgradeDrainEnd(e *store.ColEnv, parseTruncated, dailyTruncated bool, counted int, rebuild bool) {
	backlog := parseTruncated || dailyTruncated || counted != 0
	if e.Drain == "full" && !backlog {
		colUpgradeDrainMarkDone(e.DB)
	} else if e.Drain != "full" && !rebuild {
		colUpgradeDrainAfterPass(e, e.DB, backlog)
	}
}

// colUpgradeDrainKey is _upgrade_drain_key().
func colUpgradeDrainKey() string {
	return "counted" + colBfPricingVersion + "-usage" + strconv.Itoa(colUsageParserVersion)
}

const colBfMetaTable = "CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)"

// colUpgradeMetaGet is _upgrade_meta_get(conn, key): the stored value, nil
// for None (no row, or any sqlite error).
func colUpgradeMetaGet(db *platform.SqlDB, key string) any {
	if _, err := db.Exec(colBfMetaTable); err != nil {
		return nil
	}
	row, err := db.QueryRow("SELECT value FROM token_optimizer_meta WHERE key = ?", key)
	if err != nil || row == nil {
		return nil
	}
	return row[0]
}

// colUpgradeMetaSet is _upgrade_meta_set(conn, key, value) (sqlite errors ignored).
func colUpgradeMetaSet(db *platform.SqlDB, key, value string) {
	if _, err := db.Exec(colBfMetaTable); err != nil {
		return
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES (?, ?)", key, value); err != nil {
		return
	}
	_ = db.Commit()
}

// colUpgradeDrainMarkDone is _upgrade_drain_mark_done(conn).
func colUpgradeDrainMarkDone(db *platform.SqlDB) {
	colUpgradeMetaSet(db, colBfDrainMeta, colUpgradeDrainKey())
}

// colUpgradeDrainAfterPass is _upgrade_drain_after_pass(conn, backlog): true
// when a drain child was started. The steady state (the key already stored)
// reads token_optimizer_meta and writes nothing.
func colUpgradeDrainAfterPass(e *store.ColEnv, db *platform.SqlDB, backlog bool) (started bool) {
	// except Exception: return False (a sqlite error)
	if _, caught := store.CatchSQL(func() { started = colUpgradeDrainAfterPassRaw(e, db, backlog) }); caught {
		return false
	}
	return started
}

func colUpgradeDrainAfterPassRaw(e *store.ColEnv, db *platform.SqlDB, backlog bool) (started bool) {
	key := colUpgradeDrainKey()
	if v, ok := colUpgradeMetaGet(db, colBfDrainMeta).(string); ok && v == key {
		return false
	}
	if !backlog {
		if held, release := colUpgradeDrainRunning(e); held {
			colUpgradeDrainMarkDone(db)
			release()
		}
		return false
	}
	if v, _ := e.LookupEnv("PYTEST_CURRENT_TEST"); v != "" {
		if a, _ := e.LookupEnv("TOKEN_OPTIMIZER_TEST_ALLOW_DRAIN_SPAWN"); a == "" {
			return false
		}
	}
	raw := ""
	if v := colUpgradeMetaGet(db, colBfDrainAttemptsMeta); store.ColTruthy(v) {
		s, ok := v.(string)
		if !ok {
			return false // (raw or "").split on a non-str raises: except -> False
		}
		raw = s
	}
	ready, attempts := colUpgradeDrainRetryReady(raw, key, colBfUnixNow())
	if !ready {
		return false
	}
	if !colUpgradeDrainClaimLock(e) {
		return false
	}
	started = colSpawnUpgradeDrain(e)
	colUpgradeMetaSet(db, colBfDrainAttemptsMeta,
		key+":"+strconv.FormatInt(attempts+1, 10)+":"+pyx.FloatStr(colBfUnixNow()))
	if started {
		return true
	}
	colUpgradeDrainReleaseLock(e)
	return false
}

// colUpgradeDrainRetryReady is upgrade_drain_control.retry_ready(raw, key, now).
func colUpgradeDrainRetryReady(raw, key string, now float64) (bool, int64) {
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || parts[0] != key {
		return true, 0
	}
	a, ok := colBfPyInt(parts[1])
	if !ok {
		return true, 0
	}
	attempts := max(0, a)
	last := 0.0
	if len(parts) > 2 {
		if last, ok = colBfPyFloat(parts[2]); !ok {
			return true, 0
		}
	}
	age := now - last
	delay := math.Min(300, math.Pow(2, float64(min(attempts, 9))))
	return !(0 <= age && age < delay), attempts
}

var (
	colBfIntLiteral   = pyx.LazyRe(`^[+-]?[0-9]+(_[0-9]+)*$`)
	colBfFloatLiteral = pyx.LazyRe(`^[+-]?([0-9](_?[0-9])*\.([0-9](_?[0-9])*)?|\.?[0-9](_?[0-9])*)([eE][+-]?[0-9](_?[0-9])*)?$`)
)

// colBfPyInt is int(s) for a str; a literal beyond int64 is clamped (Python's
// int is unbounded).
func colBfPyInt(s string) (int64, bool) {
	if n, ok := platform.PyParseIntStr(s); ok {
		return n, true
	}
	t := pyx.StripSpace(s)
	if !colBfIntLiteral().MatchString(t) {
		return 0, false
	}
	if strings.HasPrefix(t, "-") {
		return -(1 << 62), true
	}
	return 1 << 62, true
}

// colBfPyFloat is float(s) for a str (decimal literals, inf/infinity/nan).
func colBfPyFloat(s string) (float64, bool) {
	t := pyx.StripSpace(s)
	unsigned := t
	if strings.HasPrefix(t, "+") || strings.HasPrefix(t, "-") {
		unsigned = t[1:]
	}
	switch strings.ToLower(unsigned) {
	case "nan":
		return math.NaN(), true
	case "inf", "infinity":
		if strings.HasPrefix(t, "-") {
			return math.Inf(-1), true
		}
		return math.Inf(1), true
	}
	if !colBfFloatLiteral().MatchString(t) {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(t, "_", ""), 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && ne.Err == strconv.ErrRange {
			return f, true // overflow is inf, underflow 0.0
		}
		return 0, false
	}
	return f, true
}

// ---- the lock marker (upgrade_drain_control.py) --------------------------------

func colBfMarker(e *store.ColEnv) string { return filepath.Join(e.SnapDir, colBfDrainLockName) }

// colUpgradeDrainRunning is `with running(facade) as held`: release must be
// called when held.
func colUpgradeDrainRunning(e *store.ColEnv) (bool, func()) {
	marker := colBfMarker(e)
	if os.MkdirAll(filepath.Dir(marker), 0o777) != nil {
		return false, nil
	}
	return colBfExclusiveFor(marker+".running", 0)
}

// colUpgradeDrainClaimLock is _upgrade_drain_claim_lock() = claim(facade).
func colUpgradeDrainClaimLock(e *store.ColEnv) bool {
	marker := colBfMarker(e)
	if os.MkdirAll(filepath.Dir(marker), 0o777) != nil {
		return false
	}
	held, release := colBfExclusiveFor(marker+".claim", 50*time.Millisecond)
	if !held {
		return false
	}
	defer release()
	colBfCleanTemporaries(marker)
	if st, err := os.Stat(marker); err == nil {
		age := colBfUnixNow() - colBfMtime(st)
		pid := int64(0)
		if b, err := os.ReadFile(marker); err == nil {
			if n, ok := colBfPyInt(string(b)); ok {
				pid = n
			}
		}
		if age < 1 || (pid > 0 && !colBfOwnerIsGone(pid)) {
			return false
		}
		if st.IsDir() || os.Remove(marker) != nil {
			return false // unlink of a directory raises
		}
	}
	return colBfWriteMarker(marker, os.Getpid(), true) == nil
}

// colUpgradeDrainPublishChild is publish_child(facade, child_pid).
func colUpgradeDrainPublishChild(e *store.ColEnv, childPID int) {
	marker := colBfMarker(e)
	held, release := colBfExclusiveFor(marker+".claim", 50*time.Millisecond)
	if !held {
		return
	}
	defer release()
	if b, err := os.ReadFile(marker); err == nil && string(b) == strconv.Itoa(os.Getpid()) {
		_ = colBfWriteMarker(marker, childPID, false)
	}
}

// colUpgradeDrainReleaseLock is _upgrade_drain_release_lock() = release(facade).
func colUpgradeDrainReleaseLock(e *store.ColEnv) {
	marker := colBfMarker(e)
	held, release := colBfExclusiveFor(marker+".claim", 50*time.Millisecond)
	if !held {
		return
	}
	defer release()
	if b, err := os.ReadFile(marker); err == nil && string(b) == strconv.Itoa(os.Getpid()) {
		_ = os.Remove(marker)
	}
}

func colBfMtime(st os.FileInfo) float64 { return float64(st.ModTime().UnixNano()) / 1e9 }

// colBfMkstemp is tempfile.mkstemp(prefix=prefix, dir=dir).
func colBfMkstemp(dir, prefix string) (*os.File, string, error) {
	for i := 0; i < 10000; i++ {
		b := make([]byte, 8)
		for j := range b {
			b[j] = colBfTempChars[rand.IntN(len(colBfTempChars))]
		}
		name := filepath.Join(dir, prefix+string(b))
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, name, nil
		}
		if !os.IsExist(err) {
			return nil, "", err
		}
	}
	return nil, "", &os.PathError{Op: "mkstemp", Path: dir, Err: os.ErrExist}
}

// colBfWriteMarker is _write_marker(marker, pid, exclusive): a temp file
// .<marker>.<our pid>.<8 chars>, then link (exclusive) or replace.
func colBfWriteMarker(marker string, pid int, exclusive bool) error {
	prefix := "." + filepath.Base(marker) + "." + strconv.Itoa(os.Getpid()) + "."
	f, name, err := colBfMkstemp(filepath.Dir(marker), prefix)
	if err != nil {
		return err
	}
	defer os.Remove(name)
	_, err = f.WriteString(strconv.Itoa(pid))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if exclusive {
		return os.Link(name, marker)
	}
	return platform.ReplaceFile(name, marker)
}

// colBfCleanTemporaries is _clean_temporaries(facade, marker): temp files of
// _write_marker older than a day whose writer is gone (25 ms budget).
func colBfCleanTemporaries(marker string) {
	dir := filepath.Dir(marker)
	prefix := "." + filepath.Base(marker) + "."
	deadline := time.Now().Add(25 * time.Millisecond)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !time.Now().Before(deadline) {
			break
		}
		name := ent.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		parts := strings.Split(name[len(prefix):], ".")
		if len(parts) != 2 || !colBfASCIIDigits(parts[0]) || len(parts[1]) != 8 ||
			strings.Trim(parts[1], colBfTempChars) != "" {
			continue
		}
		if !ent.Type().IsRegular() {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		pid, _ := colBfPyInt(parts[0])
		if colBfMtime(info) < colBfUnixNow()-86400 && colBfOwnerIsGone(pid) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func colBfASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ---- the detached drain child ------------------------------------------------

// colBfExc is an exception _spawn_upgrade_drain reports as "Type: message".
type colBfExc struct{ typ, msg string }

func (x colBfExc) Error() string { return x.msg }

// colBfDefaultDrainArgv is the drain child: this tokopt binary with
// `upgrade-drain --quiet` (RunColUpgradeDrain), in place of Python's
// [sys.executable, measure.py, "upgrade-drain", "--quiet"]. Only a binary
// named tokopt is started, so a test binary or another host process that links
// this code can never start a copy of itself.
func colBfDefaultDrainArgv() ([]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, colBfExc{"FileNotFoundError", "tokopt executable: " + err.Error()}
	}
	if real, ok := platform.ResolveExisting(self); ok {
		self = real
	}
	if !strings.EqualFold(strings.TrimSuffix(strings.ToLower(filepath.Base(self)), ".exe"), "tokopt") {
		return nil, colBfExc{"OSError", "not the tokopt binary: " + self}
	}
	return []string{self, "upgrade-drain", "--quiet"}, nil
}

// colSpawnUpgradeDrain is _spawn_upgrade_drain(): true when the child started.
// e.Spawn (tests) replaces the start; it reports no pid, so nothing is published.
func colSpawnUpgradeDrain(e *store.ColEnv) bool {
	argv, err := colBfDrainArgv()
	// Respawn guard: a drain child (TOKEN_OPTIMIZER_UPGRADE_DRAIN=1, drain
	// "full") never reaches this call, since colUpgradeDrainEnd only marks done
	// there. Refuse anyway when the flag is set in this process or this env.
	v1, _ := e.LookupEnv("TOKEN_OPTIMIZER_UPGRADE_DRAIN")
	if pyx.StripSpace(v1) == "1" || pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_UPGRADE_DRAIN")) == "1" {
		argv, err = nil, colBfExc{"OSError", "already inside an upgrade drain"}
	}
	if err == nil {
		env := platform.UnsetEnv(os.Environ(), "TOKEN_OPTIMIZER_HOOK")
		env = platform.SetEnv(env, "TOKEN_OPTIMIZER_UPGRADE_DRAIN", "1")
		env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
		if e.Spawn != nil {
			if e.Spawn(argv, env) {
				return true
			}
			err = colBfExc{"OSError", "spawn refused"}
		} else {
			pid, serr := colBfStartDetach(argv, env)
			if serr == nil {
				colUpgradeDrainPublishChild(e, pid)
				return true
			}
			err = serr
		}
	}
	typ := "OSError"
	var x colBfExc
	if errors.As(err, &x) {
		typ = x.typ
	}
	ColBfLogSpawnFailure(e.SnapDir, "upgrade drain spawn failed: "+typ+": "+err.Error())
	return false
}

// ColBfLogSpawnFailure is trends._log_spawn_failure(msg): one text-mode line
// in DAEMON_LOG_DIR/spawn-failures.log, capped like _cap_append_log.
func ColBfLogSpawnFailure(snap, msg string) {
	dir := filepath.Join(snap, "logs")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	p := filepath.Join(dir, "spawn-failures.log")
	settings.SsCapAppendLog(p, ColBfAppendLogMax)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " " + msg + "\r\n")
	_ = f.Close()
}

// colBackfillPending is upgrade_drain_control.backfill_pending(stats).
func colBackfillPending(stats pyx.JsonObj) bool {
	if store.ColTruthy(ColGet(stats, "pending")) {
		return true
	}
	for _, kv := range stats {
		if o, isDict := kv.V.(pyx.JsonObj); isDict {
			if store.ColTruthy(ColGet(o, "pending")) {
				return true
			}
		} else if strings.HasSuffix(kv.K, "error") && store.ColTruthy(kv.V) {
			return true
		}
	}
	return false
}

// ---- measure.py upgrade-drain (the drain child's body) ---------------------------

// colRunUpgradeDrain is _run_upgrade_drain(days, quiet): one uncapped collect
// under the running lock, then the claim marker released. ran=false is
// Python's None (another drain holds the running lock). days 0 = Python None.
func colRunUpgradeDrain(e *store.ColEnv, days int) (n int, ran bool) {
	prevLookup, prevDrain := e.Lookup, e.Drain
	e.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_UPGRADE_DRAIN" {
			return "1", true
		}
		if prevLookup == nil {
			return "", false
		}
		return prevLookup(k)
	}
	e.Drain = "full"
	defer func() { e.Lookup, e.Drain = prevLookup, prevDrain }()
	defer colUpgradeDrainReleaseLock(e)
	if x, failed := platform.CatchAs[store.ColDBError](func() { n, ran = colUpgradeDrainCollect(e, days) }); failed {
		if !platform.IsOperational(x.Err) || !platform.IsLockedOrBusy(x.Err) {
			panic(x)
		}
		// except sqlite3.OperationalError (locked / busy): the drain waits for the next run
		ColBfLogSpawnFailure(e.SnapDir, "upgrade drain deferred after SQLite contention")
		return 0, true
	}
	return n, ran
}

// colUpgradeDrainCollect is the drain's collect under the running lock
// (ran=false: another drain holds it).
func colUpgradeDrainCollect(e *store.ColEnv, days int) (int, bool) {
	held, release := colUpgradeDrainRunning(e)
	if !held {
		return 0, false
	}
	defer release()
	if days == 0 {
		days = colUpgradeDrainDays(e)
	}
	e.Days = days
	return colCollectSessions(e), true
}

// colUpgradeDrainDays is _upgrade_drain_days(): days since install + 2,
// within [90, 3650]; 3650 with no install date.
func colUpgradeDrainDays(e *store.ColEnv) int {
	d, ok := colBfInstallDate(e)
	if !ok {
		return 3650
	}
	now := ColBfWallNow()
	nowWall := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), time.UTC)
	days := int(math.Floor(nowWall.Sub(d).Hours() / 24))
	return max(90, min(3650, days+2))
}

var colBfDayRe = pyx.LazyRe(`^([0-9]{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12][0-9]|0[1-9]|[1-9]| [1-9])$`)

// ColBfDay is baseline_provenance._day(value) for a str (a naive date as UTC midnight).
func ColBfDay(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	m := colBfDayRe().FindStringSubmatch(pyx.RuneHead(s, 10))
	if m == nil {
		return time.Time{}, false
	}
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(strings.TrimSpace(m[3]))
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d || int(t.Month()) != mo {
		return time.Time{}, false // strptime: day out of range for month
	}
	return t, true
}

// colBfInstallDate is savings._install_date() = install_evidence(...)["date"]:
// the earlier of the first-run snapshot and the first logged event; with
// neither, the earliest session on record.
func colBfInstallDate(e *store.ColEnv) (time.Time, bool) {
	var best time.Time
	found := false
	if raw, err := os.ReadFile(filepath.Join(e.SnapDir, "snapshot_before.json")); err == nil && utf8.Valid(raw) {
		text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
		if d, ok := ColBfDay(colBfSnapshotTimestamp(text)); ok {
			best, found = d, true
		}
	}
	if d, ok := ColBfFirstEventDay(e); ok && (!found || d.Before(best)) {
		best, found = d, true
	}
	if found {
		return best, true
	}
	if platform.IsFileFollow(e.TrendsPath) {
		return colBfEarliestSessionDay(e)
	}
	return time.Time{}, false
}

// colBfHasHugeInt reports a run of more than 4300 digits (Go's regexp rejects
// repeat counts above 1000).
func colBfHasHugeInt(text string) bool {
	run := 0
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			run = 0
		} else if run++; run > 4300 {
			return true
		}
	}
	return false
}

// colBfSnapshotTimestamp is (_read_json(snapshot_before.json) or {}).get("timestamp")
// (nil when the file is not a JSON object). pyx.JsonLoads is unsure about a lone
// surrogate escape (Python decodes it), an int past str_digits_check_threshold
// (Python raises ValueError: None) and deep nesting (RecursionError, swallowed
// by install_evidence: None); the first is read with encoding/json, which
// keeps every other character of a str the same.
func colBfSnapshotTimestamp(text string) any {
	v, err := pyx.JsonLoads(text)
	if err == nil {
		if o, ok := v.(pyx.JsonObj); ok {
			return ColGet(o, "timestamp")
		}
		return nil
	}
	if !errors.Is(err, pyx.ErrPyJSONUnsure) {
		return nil // ValueError
	}
	if colBfHasHugeInt(text) {
		store.ColFail("install_date_snapshot_json_int") // in a string or a number: not told apart here
	}
	depth, maxDepth, inStr, esc := 0, 0, false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inStr && esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case c == '"':
			inStr = !inStr
		case !inStr && (c == '{' || c == '['):
			depth++
			maxDepth = max(maxDepth, depth)
		case !inStr && (c == '}' || c == ']'):
			depth--
		}
	}
	if maxDepth >= pyx.PtJSONMaxDepth {
		store.ColFail("install_date_snapshot_json_depth")
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &m) != nil {
		store.ColFail("install_date_snapshot_json") // NaN / Infinity, or not an object
	}
	var s string
	if raw, has := m["timestamp"]; has && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return nil // missing, or not a str (str() of it never parses as a date)
}

// colBfEarliestSessionDay is baseline_provenance._earliest_session_day: a
// second _init_trends_db connection, the session_activity view, MIN(date).
// Any exception is None.
func colBfEarliestSessionDay(e *store.ColEnv) (d time.Time, ok bool) {
	if _, caught := store.CatchSQL(func() { d, ok = colBfEarliestSessionDayRaw(e) }); caught {
		return time.Time{}, false
	}
	return d, ok
}

func colBfEarliestSessionDayRaw(e *store.ColEnv) (d time.Time, ok bool) {
	db := store.ColStepInit(e)
	defer db.Close()
	if store.ColEnsureActivityView(db) != nil {
		return time.Time{}, false
	}
	row, err := db.QueryRow("SELECT MIN(date) FROM session_activity WHERE date >= '2000'")
	if err != nil || row == nil || !store.ColTruthy(row[0]) {
		return time.Time{}, false
	}
	return ColBfDay(row[0])
}

// ColBfFirstEventDay is baseline_provenance._first_event_day(facade).
func ColBfFirstEventDay(e *store.ColEnv) (time.Time, bool) {
	db, ok := platform.SqlConnectRO(e.TrendsPath, time.Second)
	if !ok {
		return time.Time{}, false
	}
	defer db.Close()
	var best time.Time
	found := false
	for _, table := range []string{"savings_events", "compression_events"} {
		row, err := db.QueryRow("SELECT MIN(timestamp) FROM " + table + " WHERE timestamp >= '2000'")
		if err != nil || row == nil || !store.ColTruthy(row[0]) {
			continue
		}
		if d, ok := ColBfDay(row[0]); ok && (!found || d.Before(best)) {
			best, found = d, true
		}
	}
	return best, found
}
