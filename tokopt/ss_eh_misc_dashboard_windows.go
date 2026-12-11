//go:build windows

package main

// ss_eh_misc_dashboard_windows.go: the dashboard staleness block of
// run_ensure_health (lifecycle.py) with runtime._dashboard_meta_path /
// _dashboard_meta_is_fresh / _parse_semver, and the detached self-heal
// lifecycle._spawn_detached_dashboard_selfheal(force=True, hook_timeout=False)
// with dashboard_heal_claim.claim, selfheal_guard.backoff_active,
// hook_provenance._exclusive, lifecycle._dashboard_selfheal_inflight /
// _dashboard_selfheal_build_lock / _replace_dashboard_heal_pid and
// dashboard_history.selected_days.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssDashShape         = "estimated_volume_transformation_usd" // _DASHBOARD_SHAPE_MARKER
	ssDashHealLock      = "dashboard.heal.lock"                 // _DASHBOARD_HEAL_LOCK_NAME
	ssDashHealLockStale = 60                                    // _DASHBOARD_HEAL_LOCK_STALE_SECONDS
	ssDashBackoffName   = "dashboard.heal.backoff"              // selfheal_guard.BACKOFF_NAME
	ssDashBackoffS      = 24 * 3600                             // selfheal_guard._DEFAULT_BACKOFF_SECONDS
	ssDashHistoryDays   = 30                                    // dashboard_history.DEFAULT_DAYS
)

// ssEHDashboardStale regenerates (in a detached child) a dashboard HTML that
// a different build wrote.
func ssEHDashboardStale(c *settings.SsCtx) {
	html := filepath.Join(c.Snap, "dashboard.html")
	if !settings.SsMiscExists(html) || c.Lean {
		return
	}
	version := ssDmnVersion(c)
	if ssDashFresh(html, version) {
		return
	}
	ssDashSpawnSelfheal(c)
	c.Warn("  [Token Optimizer] Refreshing dashboard to v" + version + " (background)\n")
}

// ssDashFresh is the sidecar check (dashboard.meta.json), or the one-time
// legacy scan of the HTML when there is no sidecar.
func ssDashFresh(html, version string) bool {
	meta := strings.TrimSuffix(html, filepath.Ext(html)) + ".meta.json"
	if settings.SsMiscExists(meta) {
		f := platform.PtQReadJSON(meta, false)
		if f.State != platform.JsonFileOK {
			return false
		}
		return ssDashMetaIsFresh(f.V, version)
	}
	data, err := os.ReadFile(html)
	if err != nil {
		return false
	}
	if strings.ContainsAny(version, "\r\n�") {
		pyx.PtQFail("version text the legacy dashboard scan cannot match byte-wise")
	}
	return bytes.Contains(data, []byte(`"version": "`+version+`"`)) && bytes.Contains(data, []byte(ssDashShape))
}

// ssDashMetaIsFresh is runtime._dashboard_meta_is_fresh(meta).
func ssDashMetaIsFresh(v any, version string) bool {
	meta, ok := v.(pyx.JsonObj)
	if !ok {
		return false
	}
	mv, _ := pyx.JsonObjGet(meta, "version")
	existing, okE := ssParseSemver(mv)
	mine, okM := ssParseSemver(version)
	if okE && okM && ssSemverGreater(existing, mine) {
		return true
	}
	ms, _ := pyx.JsonObjGet(meta, "shape")
	return ledger.SsPyEq(mv, version) && ledger.SsPyEq(ms, ssDashShape)
}

// ssParseSemver is runtime._parse_semver(v): ok=false for None.
func ssParseSemver(v any) ([3]int64, bool) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case nil, bool, []any, pyx.JsonObj:
		return [3]int64{}, false // "None" / "True" / a repr: int() fails
	case json.Number:
		s = pyx.PtQStr(x)
	case float64:
		s = pyx.FloatStr(x)
	default:
		pyx.PtQFail("_parse_semver of an unexpected type")
	}
	core := strings.TrimLeft(pyx.StripSpace(s), "vV")
	core, _, _ = strings.Cut(core, "+")
	core, _, _ = strings.Cut(core, "-")
	parts := append(strings.Split(core, "."), "0", "0", "0")[:3]
	var out [3]int64
	for i, p := range parts {
		n, valid, sure := pyx.IntStr(p)
		if !valid || !sure {
			return [3]int64{}, false
		}
		out[i] = n
	}
	return out, true
}

func ssSemverGreater(a, b [3]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// ssDashSpawnSelfheal is _spawn_detached_dashboard_selfheal(force=True,
// hook_timeout=False); the child is this binary. The argv and --days are
// settled before the launch claim is taken (they only read), so a hand-off
// never leaves a claim behind. True when the child was started.
func ssDashSpawnSelfheal(c *settings.SsCtx) bool {
	days := ssDashSelectedDays(c)
	exe, err := os.Executable()
	if err != nil {
		stLogSpawnFailure(c.Snap, "dashboard self-heal spawn failed: OSError: "+err.Error())
		return false
	}
	argv := []string{exe, "dashboard", "--quiet", "--days", strconv.FormatInt(days, 10), "--force"}
	if !ssDashClaim(c) {
		return false
	}
	env := ledger.SsMiscBaseEnv(c)
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL", "1")
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	marker := filepath.Join(c.Snap, ssDashHealLock)
	me := strconv.Itoa(os.Getpid())
	pid, err := ssMiscSpawnFlags(argv, env, "", uint32(quality.PtQDetachedProcess|quality.PtQCreateNoWindow), nil)
	if err != nil {
		if data, rerr := os.ReadFile(marker); rerr == nil && pyx.StripSpace(string(data)) == me {
			_ = os.Remove(marker)
		}
		stLogSpawnFailure(c.Snap, "dashboard self-heal spawn failed: OSError: "+err.Error())
		return false
	}
	ssDashReplacePid(marker, me, strconv.Itoa(pid))
	return true
}

// ssDashSelectedDays is dashboard_history.selected_days(RUNTIME_DIR, TRENDS_DB).
func ssDashSelectedDays(c *settings.SsCtx) int64 {
	path := filepath.Join(c.Home, "token-optimizer", "dashboard-history.json")
	if platform.IsSymlink(path) {
		return ssDashHistoryDays
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() > 1024 {
		return ssDashHistoryDays
	}
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return ssDashHistoryDays
	}
	o, ok := f.V.(pyx.JsonObj)
	if !ok {
		return ssDashHistoryDays // .get: AttributeError, caught
	}
	v, _ := pyx.JsonObjGet(o, "days")
	switch x := v.(type) {
	case string:
		if x == "all" {
			return ssMisc2DashAllDays(c) // reads trends.db (ss_misc2_dashboard_windows.go)
		}
	case json.Number:
		if pyx.NumberIsInt(x) {
			if n, err := strconv.ParseInt(string(x), 10, 64); err == nil && n >= 1 && n <= 365000 {
				return n
			}
		}
	}
	return ssDashHistoryDays
}

// ssDashBackoffActive is selfheal_guard.backoff_active(SNAPSHOT_DIR).
func ssDashBackoffActive(c *settings.SsCtx) bool {
	st, err := os.Stat(filepath.Join(c.Snap, ssDashBackoffName))
	if err != nil {
		return false
	}
	limit := float64(ssDashBackoffS)
	if raw, _ := c.Env.Getenv("TOKEN_OPTIMIZER_SELFHEAL_BACKOFF_SECONDS"); raw != "" {
		if f, valid, sure := pyx.ParseFloatStr(raw); valid && sure && f > 0 {
			limit = f
		}
	}
	age := ssMiscNowS() - ssMiscMtime(st)
	return -60 <= age && age < limit
}

// ssDashClaim is dashboard_heal_claim.claim(facade): true when this process
// may launch the rebuild (and owns the launch marker, unless it failed open).
func ssDashClaim(c *settings.SsCtx) bool {
	if ssDashBackoffActive(c) {
		return false
	}
	if os.MkdirAll(c.Snap, 0o777) != nil {
		return true
	}
	guardPath := filepath.Join(c.Snap, "dashboard.heal.claim.guard")
	guard := ssExclusive(guardPath, 0.05)
	if guard == nil {
		f, err := os.OpenFile(guardPath, os.O_RDWR, 0)
		if err != nil {
			return true
		}
		_ = f.Close()
		return false
	}
	defer func() {
		ssWinUnlockByte0(guard)
		_ = guard.Close()
	}()
	if ssDashInflight(c) {
		return false
	}
	marker := filepath.Join(c.Snap, ssDashHealLock)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if !os.IsExist(err) {
			return true // the outer `except OSError: return True`
		}
		st, serr := os.Stat(marker)
		if serr != nil || ssMiscNowS()-ssMiscMtime(st) <= ssDashHealLockStale {
			return false
		}
		if os.Remove(marker) != nil {
			return false
		}
		if f, err = os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
			return false
		}
	}
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
	_ = f.Close()
	return true
}

// ssExclusive is hook_provenance._acquire(path, timeout) (busy=None): the
// locked file, or nil on contention past the timeout or unusable storage.
func ssExclusive(path string, timeout float64) *os.File {
	if _, err := os.Lstat(path); err == nil {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			return nil
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for {
		if keepwarm.SsWinLockByte0(f) {
			return f
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ssDashInflight is _dashboard_selfheal_inflight(): the build lock is held
// by a running rebuild.
func ssDashInflight(c *settings.SsCtx) bool {
	path := filepath.Join(c.Snap, "dashboard.selfheal.build.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		stLogSpawnFailure(c.Snap, "dashboard self-heal lock failed: "+err.Error())
		return false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		stLogSpawnFailure(c.Snap, "dashboard self-heal lock failed: [Errno 22] dashboard self-heal lock is not a regular file")
		return false
	}
	if !keepwarm.SsWinLockByte0(f) {
		return true
	}
	ssWinUnlockByte0(f)
	return false
}

// ssDashReplacePid is _replace_dashboard_heal_pid(expected, child_pid).
func ssDashReplacePid(marker, expected, child string) {
	f, err := os.OpenFile(marker, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return
	}
	buf := make([]byte, 64)
	n, _ := f.Read(buf)
	var kept []byte
	for _, b := range buf[:n] {
		if b < 0x80 {
			kept = append(kept, b)
		}
	}
	if pyx.StripSpace(string(kept)) != expected {
		return
	}
	if _, err := f.WriteAt([]byte(child), 0); err != nil {
		return
	}
	_ = f.Truncate(int64(len(child)))
}
