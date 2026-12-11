//go:build windows

package keepwarm

// mc_kwtick_windows.go: `tokopt keepwarm-tick [--dry-run] [--quiet]`, the
// port of cli.py "keepwarm-tick" -> cache_policy.keepwarm_tick ->
// keepwarm_safety.scheduler_tick (the production path, gate=None), with
// cache_policy._keepwarm_rotate_log, _keepwarm_emit_tick_observability,
// _keepwarm_scheduler_log_append, _keepwarm_write_tick_stamp,
// _keepwarm_append_line and keepwarm_safety._headless_meters /
// cache_policy._keepwarm_read_meters.
//
// The pause bookkeeping (recover_pending, classify_keepwarm_record,
// compact_keepwarm_sidecar, latest_terminal_arms) is in
// mc_kwtick_state_windows.go, the realized booking
// (keepwarm_detect_realized) in mc_kwtick_book_windows.go. The ping itself is
// dk_kw_headless_windows.go's kwFireHeadless (fire_headless), reused as is.
//
// Hand-off rule: this path can spend money. Exit 75 happens only before the
// first write: the gate of a real tick (evaluated before the log rotation,
// which is the first write), and anything in a --dry-run (which writes
// nothing but the singleton's lock file, taken after the decisions are
// computed). After the first write every value this port cannot judge takes
// the safe branch and the exit code is Python's 0:
//
//   - recover_pending: a Stop file stays for the next tick; a legacy import
//     waits for the next tick;
//   - keepwarm_detect_realized: that pause books nothing this tick;
//   - compact_keepwarm_sidecar: no rewrite this tick;
//   - the per-session loop: the session counts as an error and gets no
//     ping; one the ping step cannot judge also ends the loop (no further
//     ping this tick);
//   - any other panic ends the tick silently, as an exception does in
//     Python (the CLI exits 0).
//
// Differences from Python, all on the conservative side:
//
//   - fire_headless reads the quota meters and runs its live() check with
//     its own time.time() under the writer lock. kwFireHeadless takes the
//     meters as values, so they are read just before the call, and live()
//     classifies with the time of each call. On Windows the branch is
//     unreachable anyway: owner_alive() is always False there (ps is
//     missing), so a terminal arm never classifies as still_paused.
//   - _keepwarm_read_meters' seven_day resets_at is not computed (the tick
//     never uses it).

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	mcKwTickLockName  = ".keepwarm-tick-v2.lock"    // _KEEPWARM_TICK_LOCK_NAME
	McKwtLogName      = "keepwarm-tick.log"         // _KEEPWARM_SCHEDULER_LOG_NAME
	McKwtStampName    = ".keepwarm-tick-stamp.json" // _KEEPWARM_TICK_STAMP_NAME
	McKwtLogMaxBytes  = 1024 * 1024                 // _KEEPWARM_SCHEDULER_LOG_MAX_BYTES
	mcKwtMaxAge       = 14 * 24 * 3600              // _KEEPWARM_MAX_AGE_SECONDS
	mcKwtMeterMaxAge  = 5 * 60                      // _headless_meters' freshness window
	mcKwtRateLimitRel = "token-optimizer\\rate-limits.json"
)

// McKwt is the facade of one tick.
type McKwt struct {
	X    *McScEnv
	Dk   *DkModCtx
	Snap string
	// stamp is the savings row's timestamp when the caller has its own clock (the dashboard
	// build, whose windows end at it); empty means now.
	Stamp string
}

// mcKwtSummary is scheduler_tick's summary dict.
type mcKwtSummary struct {
	allowed                bool
	reason                 string
	decisions              []pyx.JsonObj
	fired, skipped, errors int64
}

func (s *mcKwtSummary) obj(reason string) pyx.JsonObj {
	ds := make([]any, 0, len(s.decisions))
	for _, d := range s.decisions {
		ds = append(ds, d)
	}
	return pyx.JsonObj{{K: "allowed", V: s.allowed}, {K: "reason", V: reason}, {K: "decisions", V: ds},
		{K: "fired", V: s.fired}, {K: "skipped", V: s.skipped}, {K: "errors", V: s.errors}}
}

func RunKeepwarmTick(args []string) int {
	return McScWith(args, McKwTickMain)
}

// mcKwtRun runs fn: exc is the class of the Python exception it raised,
// unsure is true for any other panic (a value this port cannot judge, or a
// fault of the port itself); its reason is left in pyx.AvWhy for a hand-off.
func mcKwtRun(fn func()) (exc string, unsure bool) {
	defer func() {
		if r := recover(); r != nil {
			pyx.AvWhy = McPanicWhy(r)
			unsure = true
		}
	}()
	return DkModTry(fn), false
}

// McKwtCatch is `try: fn() except (<classes caught>): hit = True`; any other
// panic passes.
func McKwtCatch(fn func(), caught func(class string) bool) bool {
	return dkModTryIf(fn, caught) != ""
}

// McKwTickMain is the cli.py branch.
func McKwTickMain(x *McScEnv, rest []string) (code int) {
	k := &McKwt{X: x, Dk: x.Dk, Snap: x.E.SnapDir}
	if settings.ContainsStr(rest, "--dry-run") {
		return k.dry()
	}
	quiet := settings.ContainsStr(rest, "--quiet")

	// The gate first: it reads only, so a value this port cannot judge
	// still hands off here. A Python exception in it ends the tick after
	// the rotation, as in keepwarm_tick.
	var allowed bool
	var reason string
	exc, unsure := mcKwtRun(func() { allowed, reason = k.gate() })
	if unsure {
		return AvNoPort(pyx.AvWhy)
	}
	pyx.AvWhy = "" // later unsure steps do not hand off

	// From here on something has been written: never 75.
	defer func() {
		if r := recover(); r != nil {
			code = 0 // an exception: the CLI exits 0 silently
		}
	}()
	func() {
		defer func() { _ = recover() }() // try: _keepwarm_rotate_log() except Exception: pass
		k.RotateLog()
	}()
	if exc != "" {
		return 0
	}
	now := platform.PtNow()
	s := &mcKwtSummary{allowed: allowed, reason: reason}
	lock := DkModOSLock(filepath.Join(k.Snap, mcKwTickLockName), 0)
	if lock == nil {
		k.report(s, quiet)
		return 0
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, new(windows.Overlapped))
		_ = lock.Close()
	}()

	// recover_pending, keepwarm_detect_realized and compact_keepwarm_sidecar
	// run outside a try in scheduler_tick: an exception ends the tick.
	if exc, _ := mcKwtRun(func() { k.recoverPending(now) }); exc != "" {
		return 0
	}
	booked := k.detectRealized(now)
	if exc, _ := mcKwtRun(func() { k.compactSidecar(now) }); exc != "" {
		return 0
	}
	if allowed {
		if exc, _ := mcKwtRun(func() { k.loop(s, now, false) }); exc != "" {
			return 0
		}
	}
	k.emit(now, allowed, reason, int64(len(s.decisions)), s.fired, s.skipped, booked, s.errors)
	k.report(s, quiet)
	return 0
}

// report is the CLI's line for a real tick: printed only when the gate
// allowed and --quiet is absent.
func (k *McKwt) report(s *mcKwtSummary, quiet bool) {
	if quiet || !s.allowed {
		return
	}
	k.X.Line("[Token Optimizer] keep-warm tick: " + strconv.FormatInt(s.fired, 10) + " pinged, " +
		strconv.FormatInt(s.skipped, 10) + " skipped (" + strconv.Itoa(len(s.decisions)) + " armed)")
}

// dry is keepwarm_tick(dry_run=True) and its print. Nothing is written but
// the singleton's lock file, so every hand-off is still allowed; the
// decisions are computed before that lock is taken.
func (k *McKwt) dry() int {
	var allowed bool
	var reason string
	if exc, unsure := mcKwtRun(func() { allowed, reason = k.gate() }); unsure {
		return AvNoPort(pyx.AvWhy)
	} else if exc != "" {
		return 0
	}
	now := platform.PtNow()
	s := &mcKwtSummary{allowed: allowed, reason: reason}
	if allowed {
		exc, unsure := mcKwtRun(func() { k.loop(s, now, true) })
		if unsure {
			return AvNoPort(pyx.AvWhy)
		}
		if exc != "" {
			return 0 // latest_terminal_arms raised: keepwarm_tick raises, the CLI exits 0
		}
	}
	lock := DkModOSLock(filepath.Join(k.Snap, mcKwTickLockName), 0)
	if lock == nil {
		k.X.Line(pyx.JsonDumps((&mcKwtSummary{allowed: allowed}).obj("tick-already-running"), true, false))
		return 0
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, new(windows.Overlapped))
		_ = lock.Close()
	}()
	k.X.Line(pyx.JsonDumps(s.obj(reason), true, false))
	return 0
}

// gate is keepwarm_safety.scheduler_gate(facade, os.environ).
func (k *McKwt) gate() (bool, string) {
	reason := k.Dk.KwHeadlessDisabled()
	if reason == "" && (SsDmnRemoteLean(k.X.C) || ColDetectRuntime(k.X.E) != "claude") {
		reason = "platform-gap"
	}
	if reason == "" && k.Dk.KwTripwireMode() == "off" {
		reason = "tripwire-off"
	}
	if reason == "" {
		return true, "headless-enabled"
	}
	return false, reason
}

// ---- the per-session loop ----------------------------------------------------------

// loop is scheduler_tick's `for sid, record in latest.items()` with its
// per-record `except Exception: summary['errors'] += 1`. In a dry run a value
// this port cannot judge hands off (nothing is written); in a real tick the
// session counts as an error and gets no ping.
func (k *McKwt) loop(s *mcKwtSummary, now float64, dry bool) {
	for _, arm := range k.latestTerminalArms() {
		var fire bool
		var at float64
		entry := -1
		exc, unsure := mcKwtRun(func() {
			at = now
			if !dry {
				at = platform.PtNow()
			}
			if k.classify(arm.rec, at) != "still_paused" {
				return
			}
			five, week := k.meters(at)
			d := k.Dk.KwHeadlessDecision(arm.rec, at, five, week, k.Dk.LoadLedgerRows())
			action := DkKwGet(d, "action")
			s.decisions = append(s.decisions, pyx.JsonObj{{K: "session_id", V: arm.sid}, {K: "action", V: action},
				{K: "reason", V: DkKwGet(d, "reason")}})
			entry = len(s.decisions) - 1
			fire = DkModStrIs(action, "ping") && !dry
		})
		if unsure && dry {
			pyx.PtQFail("keep-warm dry run: a session this port cannot judge")
		}
		if exc != "" || unsure {
			s.errors++
			continue
		}
		if !fire {
			continue
		}
		var res pyx.JsonObj
		exc, unsure = mcKwtRun(func() {
			rec := arm.rec
			live := func() bool { return k.classify(rec, platform.PtNow()) == "still_paused" }
			five, week := k.meters(platform.PtNow())
			res = k.Dk.kwFireHeadless(rec, live, five, week)
		})
		if unsure {
			s.errors++
			break // a ping may have started: no further ping this tick
		}
		if exc != "" {
			s.errors++
			continue
		}
		if pyx.PtQTruthy(DkKwGet(res, "fired")) {
			s.fired++
		} else {
			s.skipped++
		}
		s.decisions[entry] = append(s.decisions[entry], pyx.JsonKV{K: "fire_reason", V: DkKwGet(res, "reason")})
		if pyx.PtQGet(res, "proof", nil) == false {
			break
		}
	}
}

// meters is keepwarm_safety._headless_meters(facade, now): the 5h / 7d
// utilization of _keepwarm_read_meters(now=now) when its age is 0..300 s.
func (k *McKwt) meters(now float64) (any, any) {
	data, err := os.ReadFile(filepath.Join(k.X.E.ClaudeDir, mcKwtRateLimitRel))
	if err != nil || !utf8.Valid(data) {
		return nil, nil // OSError / UnicodeDecodeError: available=False
	}
	v, jerr := pyx.JsonLoads(DkModUniversal(string(data)))
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("rate-limits.json JSON this port cannot judge")
	}
	d, isD := v.(pyx.JsonObj)
	if jerr != nil || !isD {
		return nil, nil
	}
	pct := func(win any) any {
		w, isD := win.(pyx.JsonObj)
		if !isD {
			return nil
		}
		n, isNum := DkModNumOf(pyx.PtQGet(w, "used_percentage", nil))
		if !isNum || (n.IsF && n.F != n.F) {
			return nil
		}
		f := dkModFloatN(n)
		m := 100.0
		if f < 100.0 {
			m = f
		}
		if m > 0.0 {
			return m
		}
		return 0.0
	}
	five := pct(pyx.PtQGet(d, "five_hour", nil))
	week := pct(pyx.PtQGet(d, "seven_day", nil))
	n, isNum := DkModNumOf(pyx.PtQGet(d, "timestamp", nil))
	if !isNum {
		return nil, nil // age None
	}
	ts := dkModFloatN(n)
	if c, ok := DkModCmpN(n, DkModN{F: 1e12, IsF: true}); ok && c > 0 {
		ts = float64(ts / 1000.0)
	}
	age := float64(now - ts)
	if !(age > 0.0) {
		age = 0.0
	}
	if !(age <= mcKwtMeterMaxAge) {
		return nil, nil
	}
	return five, week
}

// ---- observability --------------------------------------------------------------------

// emit is _keepwarm_emit_tick_observability: one JSON line in the tick log
// and the freshness stamp. Never raises.
func (k *McKwt) emit(now float64, allowed bool, reason string, armed, fired, skipped, booked, errs int64) {
	payload := pyx.JsonObj{{K: "ts", V: now}, {K: "event", V: "tick"}, {K: "allowed", V: allowed}, {K: "reason", V: reason}, {K: "armed", V: armed},
		{K: "fired", V: fired}, {K: "skipped", V: skipped}, {K: "booked", V: booked}, {K: "errors", V: errs}}
	func() {
		defer func() { _ = recover() }()
		k.LogAppend(payload)
	}()
	func() {
		defer func() { _ = recover() }()
		k.writeStamp(payload, now)
	}()
}

// logAppend is _keepwarm_scheduler_log_append(payload).
func (k *McKwt) LogAppend(payload pyx.JsonObj) bool {
	return k.appendLine(filepath.Join(k.Snap, McKwtLogName), pyx.JsonDumps(payload, true, false)+"\n", false)
}

// ledgerAppend is _keepwarm_ledger_append(row).
func (k *McKwt) ledgerAppend(row pyx.JsonObj) bool {
	return k.appendLine(k.Dk.LedgerPath(), pyx.JsonDumps(row, true, false)+"\n", true)
}

// appendLine is _keepwarm_append_line(path, line): under the writer lock for
// the ledger, the pause lock otherwise; text mode ("\n" -> "\r\n"). False,
// never a panic, when the lock is not held, on an OSError, or where this
// port cannot judge the lock (nothing is written then).
func (k *McKwt) appendLine(path, line string, ledger bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	if ledger {
		w := k.Dk.WriterLock()
		defer w.Close()
		if !w.Ok {
			return false
		}
	} else {
		f := k.Dk.StateLock()
		if f == nil {
			return false
		}
		defer f.Close()
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_, werr := f.WriteString(strings.ReplaceAll(line, "\n", "\r\n"))
	cerr := f.Close()
	return werr == nil && cerr == nil
}

// writeStamp is _keepwarm_write_tick_stamp(payload, now): mkstemp in
// SNAPSHOT_DIR, json.dump, os.replace. Never raises.
func (k *McKwt) writeStamp(payload pyx.JsonObj, now float64) {
	record := DkModSet(append(pyx.JsonObj(nil), payload...), "ts", now)
	if os.MkdirAll(k.Snap, 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(filepath.Join(k.Snap, McKwtStampName), pyx.JsonDumps(record, true, false), 0o600)
}

// rotateLog is _keepwarm_rotate_log(1 MiB): past the limit the log keeps
// its last half (from the first full line), rewritten in place.
func (k *McKwt) RotateLog() {
	path := filepath.Join(k.Snap, McKwtLogName)
	const keep = McKwtLogMaxBytes / 2
	if _, err := os.Stat(path); err == nil {
		_ = os.Chmod(path, 0o600)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() <= McKwtLogMaxBytes {
		return
	}
	var tail []byte
	if f, err := os.Open(path); err == nil {
		if _, err := f.Seek(-keep, io.SeekEnd); err == nil {
			if b, err := io.ReadAll(f); err == nil {
				tail = b
			}
		}
		_ = f.Close()
	}
	if nl := bytes.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)-1 {
		tail = tail[nl+1:]
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return
	}
	_, _ = f.Write(tail)
	_ = f.Close()
}
