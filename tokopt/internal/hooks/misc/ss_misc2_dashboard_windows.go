//go:build windows

package hookmisc

// ss_misc2_dashboard_windows.go: dashboard_history.resolve_days("all",
// TRENDS_DB) (skills/token-optimizer/scripts/_measure/dashboard_history.py)
// for the dashboard self-heal spawn's --days: the earliest session day in
// trends.db (read-only), at least DEFAULT_DAYS.

import (
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssMisc2Abort is an exception that leaves resolve_days' outer try: the scan
// stops, the earliest day found so far stands.
type ssMisc2Abort struct{}

var (
	ssMisc2ISODateRe = pyx.LazyRe(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)
	// The other shapes date.fromisoformat accepts since 3.11 (YYYYMMDD, ISO weeks).
	ssMisc2ISOOtherRe = pyx.LazyRe(`^[0-9]{4}(?:[0-9]{4}|-?W[0-9]{2}(?:-?[0-9])?)$`)
)

// ssMisc2FromISO is date.fromisoformat(s) for a str: ok=false is ValueError.
func ssMisc2FromISO(s string) (time.Time, bool) {
	m := ssMisc2ISODateRe().FindStringSubmatch(s)
	if m == nil {
		if ssMisc2ISOOtherRe().MatchString(s) {
			pyx.PtQFail("date.fromisoformat of a compact or week date")
		}
		return time.Time{}, false
	}
	atoi := func(t string) int {
		n := 0
		for _, ch := range t {
			n = n*10 + int(ch-'0')
		}
		return n
	}
	y, mo, d := atoi(m[1]), atoi(m[2]), atoi(m[3])
	if y < 1 || mo < 1 || mo > 12 || d < 1 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return time.Time{}, false // day out of range for month
	}
	return t, true
}

// ssMisc2DashAllDays is resolve_days("all", TRENDS_DB) with today = date.today().
func ssMisc2DashAllDays(c *settings.SsCtx) int64 {
	var earliest *time.Time
	see := func(d time.Time) {
		if earliest == nil || d.Before(*earliest) {
			earliest = &d
		}
	}
	if path, ok := c.Env.TrendsDB(); !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	} else if db, ok := platform.SqlConnectRO(path, 5*time.Second); ok {
		func() {
			defer db.Close()
			defer platform.SwallowAs[ssMisc2Abort]()
			ssMisc2DashScan(db, see)
		}()
	}
	day := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	if earliest != nil {
		day = *earliest
	}
	now := settings.SsMiscNow()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	days := (today.Unix()-day.Unix())/86400 + 1 // both UTC midnights: exact
	return max(int64(ssDashHistoryDays), days)
}

// ssMisc2DashText is a TEXT cell as sqlite3 hands it to Python: a str, or
// the OperationalError of a non-UTF-8 value (the scan stops).
func ssMisc2DashText(v string) string {
	if !utf8.ValidString(v) {
		panic(ssMisc2Abort{})
	}
	return v
}

// ssMisc2DashScan is the body of resolve_days' `with sqlite3.connect(...)`.
func ssMisc2DashScan(db *platform.SqlDB, see func(time.Time)) {
	stop := func() { panic(ssMisc2Abort{}) }
	info, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		stop()
	}
	columns := map[string]bool{}
	for _, r := range info {
		if len(r) > 1 {
			if s, ok := r[1].(string); ok {
				columns[ssMisc2DashText(s)] = true
			}
		}
	}
	for _, col := range []string{"date", "first_activity_day"} {
		if !columns[col] {
			continue
		}
		row, err := db.QueryRow("SELECT MIN(" + col + ") FROM session_log")
		if err != nil || row == nil {
			stop()
		}
		switch v := row[0].(type) {
		case nil:
		case string:
			v = ssMisc2DashText(v)
			if v == "" {
				continue
			}
			d, ok := ssMisc2FromISO(pyx.RuneHead(v, 10))
			if !ok {
				stop() // ValueError leaves the with block
			}
			see(d)
		case int64:
			if v != 0 {
				stop() // int[:10]: TypeError
			}
		case float64:
			if v != 0 {
				stop()
			}
		case []byte:
			if len(v) > 0 {
				stop() // fromisoformat(bytes): TypeError
			}
		}
	}
	for _, col := range []string{"daily_usage_json", "parent_daily_usage_json", "daily_calls_json"} {
		if !columns[col] {
			continue
		}
		cond := ""
		if columns["first_activity_day"] {
			cond = " WHERE first_activity_day IS NULL"
		}
		rows, err := db.Query("SELECT " + col + " FROM session_log" + cond)
		if err != nil {
			stop()
		}
		for _, r := range rows {
			ssMisc2DashDailyMap(r[0], see)
		}
	}
}

// ssMisc2DashDailyMap is one row of the daily-map loop: json.loads(raw or
// "{}"), then date.fromisoformat of each key until a ValueError / TypeError
// ends the row (the days before it count).
func ssMisc2DashDailyMap(raw any, see func(time.Time)) {
	var text string
	switch v := raw.(type) {
	case nil:
		text = "{}"
	case string:
		text = ssMisc2DashText(v)
	case []byte:
		if !utf8.Valid(v) {
			return // json.loads(bytes) of bad UTF-8: UnicodeDecodeError (a ValueError)
		}
		text = string(v)
	case int64:
		if v != 0 {
			return // json.loads(int): TypeError
		}
		text = "{}"
	case float64:
		if v != 0 {
			return
		}
		text = "{}"
	}
	if text == "" {
		text = "{}"
	}
	val, err := pyx.JsonLoads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("daily usage JSON this port cannot judge")
	}
	if err != nil {
		return
	}
	var keys []any
	switch x := val.(type) {
	case pyx.JsonObj:
		for _, kv := range x {
			keys = append(keys, kv.K)
		}
	case []any:
		keys = x
	case string:
		for _, ch := range x {
			keys = append(keys, string(ch))
		}
	default:
		return // iterating a number / bool / None: TypeError
	}
	for _, k := range keys {
		s, ok := k.(string)
		if !ok {
			return // fromisoformat(non-str): TypeError
		}
		d, ok := ssMisc2FromISO(s)
		if !ok {
			return
		}
		see(d)
	}
}

// DshSpawnSelfheal is _spawn_detached_dashboard_selfheal(days=days, force=True)
// as the armed callback runs it: claim, then the detached unbounded child
// (this binary), the launch marker naming the child.
func DshSpawnSelfheal(c *dbcore.DbCtx, days int) {
	defer func() { _ = recover() }() // the callback's `except Exception: pass`
	sc := &settings.SsCtx{In: map[string]any{}, Now: time.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	exe, err := os.Executable()
	if err != nil || !SsDashClaim(sc) {
		return
	}
	argv := []string{exe, "dashboard", "--quiet", "--days", strconv.Itoa(days), "--force"}
	env := os.Environ()
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL", "1")
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	marker := filepath.Join(c.SnapshotDir, SsDashHealLock)
	me := strconv.Itoa(os.Getpid())
	pid, err := SsMiscSpawnFlags(argv, env, "", uint32(quality.PtQDetachedProcess|quality.PtQCreateNoWindow), nil)
	if err != nil {
		if data, rerr := os.ReadFile(marker); rerr == nil && pyx.StripSpace(string(data)) == me {
			_ = os.Remove(marker)
		}
		analytics.StLogSpawnFailure(c.SnapshotDir, "dashboard self-heal spawn failed: OSError: "+err.Error())
		return
	}
	SsDashReplacePid(marker, me, strconv.Itoa(pid))
}
