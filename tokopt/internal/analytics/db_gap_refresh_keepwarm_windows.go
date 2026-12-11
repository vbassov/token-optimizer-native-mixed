//go:build windows

package analytics

// db_gap_refresh_keepwarm_windows.go: keepwarm_auto.on_savings_refresh, the daily rebuild of the
// return history the automatic keep-warm decision reads (keepwarm_return_history.json) and the
// prune of old kw2 markers.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	keepwarm_auto.on_savings_refresh / refresh_history / prune_markers  below
//	keepwarm_auto._read_history                       keepwarm.DkModCtx.KwReadHistory (dk_kw_policy)
//	keepwarm_economics.load_history(facade, None, True), GapHistory
//	                                                  RpKWTurns / RpKWNewGapHistory (rp_kwreplay)
//	keepwarm_rearm.state_lock(SNAPSHOT_DIR, 0)        keepwarm.DkModOSLock (dk_mod_kw)
//
// The writer reads keepwarm_return_history.json the way keepwarm_auto.decide does (the same
// _read_history), so the shape is the one decide's port (kwDecide) reads back.
//
// Hand-offs: the reused parsers' own (a transcript the native turns compute cannot read), a
// built_at int beyond int64.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const dbGapRfDay = 86400.0

// dbGapRfBuckets is keepwarm_auto.BUCKETS.
var dbGapRfBuckets = []int64{3300, 6900, 10500}

// dbGapRfKeepwarm mirrors keepwarm_auto.on_savings_refresh(facade, summary).
func dbGapRfKeepwarm(c *dbcore.DbCtx) {
	now := dbcore.DbEpoch(c.Now())
	if dbGapRfHistoryFresh(c, now) {
		return
	}
	if os.MkdirAll(c.SnapshotDir, 0o777) != nil {
		dbGapRfRaise("OSError")
	}
	// A critical section only (zero wait; the daily throttle is built_at):
	// the OS lock first, the lease file for 6.0.x binaries (legacy lease:
	// drop after 6.1). Not the keep-warm spend guard.
	lease := platform.NewPtLeaseOS(filepath.Join(c.SnapshotDir, ".keepwarm-history.lease"), 0, false)
	lease.ReclaimReleased = true
	if !lease.Acquire() {
		return
	}
	defer lease.Release()
	if dbGapRfHistoryFresh(c, now) {
		return
	}
	dbGapRfRefreshHistory(c, now)
	dbGapRfPruneMarkers(c, now)
}

// dbGapRfHistoryFresh is `0 <= now - _read_history(facade).get('built_at', 0) < DAY`.
func dbGapRfHistoryFresh(c *dbcore.DbCtx, now float64) bool {
	history, isDict := (&keepwarm.DkModCtx{Snap: c.SnapshotDir}).KwReadHistory().(pyx.JsonObj)
	if !isDict {
		dbGapRfRaise("AttributeError") // .get on a list, str, number or None
	}
	built, isNum := pyx.PtQNumOf(pyx.PtQGet(history, "built_at", int64(0)))
	if !isNum {
		dbGapRfRaise("TypeError")
	}
	age := now - built.Float()
	return 0 <= age && age < dbGapRfDay
}

// dbGapRfRefreshHistory mirrors keepwarm_auto.refresh_history(facade, now).
func dbGapRfRefreshHistory(c *dbcore.DbCtx, now float64) {
	e := dbDetectColEnv(c)
	var sessions [][]float64
	for _, f := range collect.ColFindAllJSONLDays(e, 30) {
		var month []float64
		for _, t := range RpKWTurns(e, f.Path) {
			if ts := quality.KeepwarmEpoch(e.Env, pyx.PtQGet(t, "timestamp", nil)); ts != nil && now-30*dbGapRfDay <= *ts && *ts <= now {
				month = append(month, *ts)
			}
		}
		sessions = append(sessions, month)
	}
	history := RpKWNewGapHistory(sessions)
	buckets := pyx.JsonObj{}
	for _, elapsed := range dbGapRfBuckets {
		atRisk, returned := history.Counts(now, float64(elapsed), 3600)
		buckets = append(buckets, pyx.JsonKV{K: strconv.FormatInt(elapsed, 10),
			V: pyx.JsonObj{{K: "at_risk", V: int64(atRisk)}, {K: "returned", V: int64(returned)}}})
	}
	output := pyx.JsonObj{{K: "built_at", V: now}, {K: "buckets", V: buckets}}
	dbGapRfMustReplace(filepath.Join(c.SnapshotDir, "keepwarm_return_history.json"), ".keepwarm-history-",
		pyx.JsonDumps(output, true, false))
}

// dbGapRfPruneMarkers mirrors keepwarm_auto.prune_markers(facade, now): regular kw2-ended-,
// kw2-owner- and kw2-stop- files older than 14 days, at most 200, under the state lock.
func dbGapRfPruneMarkers(c *dbcore.DbCtx, now float64) {
	snap := c.SnapshotDir
	if st, err := os.Stat(snap); err != nil || !st.IsDir() {
		return
	}
	lock := keepwarm.DkModOSLock(filepath.Join(snap, ".keepwarm-pauses-v2.lock"), 0)
	if lock == nil {
		return
	}
	defer lock.Close()
	names, err := dbGapRfListDir(snap)
	if err != nil {
		dbGapRfRaise("OSError") // SNAPSHOT_DIR.iterdir()
	}
	paths := make([]string, 0, len(names))
	for _, n := range names {
		paths = append(paths, filepath.Join(snap, n))
	}
	// (SNAPSHOT_DIR / 'kw2-ends').glob('kw2-ended-*'): a missing folder yields nothing. The
	// glob ignores case on Windows, the name test below does not.
	ends := filepath.Join(snap, "kw2-ends")
	if names, err := dbGapRfListDir(ends); err == nil {
		for _, n := range names {
			if strings.HasPrefix(strings.ToLower(n), "kw2-ended-") {
				paths = append(paths, filepath.Join(ends, n))
			}
		}
	}
	cutoff := now - 14*dbGapRfDay
	removed := 0
	for _, p := range paths {
		name := filepath.Base(p)
		if !strings.HasPrefix(name, "kw2-ended-") && !strings.HasPrefix(name, "kw2-owner-") &&
			!strings.HasPrefix(name, "kw2-stop-") {
			continue
		}
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		t := info.ModTime()
		if !(float64(t.Unix())+float64(t.Nanosecond())*1e-9 < cutoff) {
			continue
		}
		if info.Mode().Perm()&0o200 == 0 {
			continue // Path.unlink of a read-only file: PermissionError (os.Remove would clear the flag)
		}
		if os.Remove(p) != nil {
			continue
		}
		if removed++; removed == 200 {
			break
		}
	}
}

// dbGapRfListDir is os.scandir's names in directory order (os.ReadDir would sort them).
func dbGapRfListDir(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}
