//go:build windows

package hookmisc

// fl_leftovers_windows.go: the daily sweep of leftover files in the plugin's
// data folder (SNAPSHOT_DIR) and config folder (the folder of config.json),
// run by the flush worker. It deletes user files, so a file is kept whenever
// a rule is not sure about it.
//
// Only the two folders themselves are listed (no recursion). A file is judged
// and deleted through one handle opened on the entry itself: never a link
// target, never a directory, symlink, junction or other reparse point, never
// a read-only file, and a file put in its place meanwhile is not the one
// deleted. OS lock files (*.lock, pt_oslock_windows.go) are never touched.
//
//	lease debris, both folders   .<lease>.candidate-<32 hex>, .<lease>.reclaim-<32 hex>,
//	                             .<lease>.stale-<8..64 hex> (<lease> ends in .lease or .qlease)
//	                             not modified for a day; a lease lives 10 s or a hook
//	                             deadline. A candidate is kept while it may be the live
//	                             owner (verifySpend stats it): the same file as <lease>,
//	                             linked anywhere else, or named after a nonce <lease> holds.
//	Python daemon files, data    dashboard-server.py, dashboard-launcher.cmd, a day old:
//	                             the server and its task are tokopt now (a task still
//	                             naming the launcher is re-registered by the self-heal).
//	Python tempfiles, config     tmp + 8 of [a-z0-9_] + .json, a day old.
//	tokopt tempfiles, both       an hour old: tmp<digits>.json (os.CreateTemp before
//	                             platform.WriteFileAtomic), <name>.json.<pid>.tmp (the old
//	                             hook-status writer), .<name>.<pid>.<8 hex>.tmp
//	                             (platform.WriteFileAtomic). They live milliseconds; one left
//	                             is a writer killed between create and rename.
//	per-session state, config    once-<tag>-<uuid>.json, quality-cache-<uuid>.json,
//	                             resumable-<uuid>.json, not modified for 7 days (or the
//	                             TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS the quality-cache
//	                             cleanup uses, when longer): what reads them (once-per-session
//	                             notices, the status bar, compact and resume restores) only
//	                             matters while a session may still be resumed, and that
//	                             cleanup already drops them at 7 days.
//	                             quality-cache-<uuid>.qlease and .quality-cache-throttle-<uuid>,
//	                             not modified for 2 days: a lease lives 10 s, a throttle 120 s.

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	flLeftoverEvery      = 24 * time.Hour     // the sweep runs at most once a day
	flLeftoverDebrisAge  = 24 * time.Hour     // crash debris and Python leftovers
	flLeftoverStateAge   = 7 * 24 * time.Hour // per-session state read while a session may resume
	flLeftoverMarkerAge  = 2 * 24 * time.Hour // per-session leases and throttle markers
	FlLeftoverTempAge    = time.Hour          // tokopt's own temp files
	flLeftoverBudget     = 2 * time.Second    // wall time of one sweep
	flLeftoverMaxEntries = 5000               // entries read per folder
	FlLeftoverMarker     = ".leftover-sweep.last"
	flLeftoverLeaseRead  = 1 << 16 // bytes of a lease file searched for a nonce

	FlLeftoverData   = 1 // the rules of the data folder
	FlLeftoverConfig = 2 // the rules of the config folder
)

const flLeftoverUUID = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var (
	flLeaseDebrisRe  = pyx.LazyRe(`^\.(.+\.q?lease)\.(candidate|reclaim|stale)-([0-9a-f]+)$`)
	flPyTempRe       = pyx.LazyRe(`^tmp[a-z0-9_]{8}\.json$`)
	flGoTempRe       = pyx.LazyRe(`^(?:tmp[0-9]+\.json|.+\.json\.[0-9]+\.tmp)$`)
	flSessionStateRe = pyx.LazyRe(`^(?:once-[A-Za-z0-9_-]+-` + flLeftoverUUID + `\.json|quality-cache-` +
		flLeftoverUUID + `\.json|resumable-` + flLeftoverUUID + `\.json)$`)
	flSessionMarkerRe = pyx.LazyRe(`^(?:quality-cache-` + flLeftoverUUID + `\.qlease|\.quality-cache-throttle-` +
		flLeftoverUUID + `)$`)
)

// flLeftoverStateMinAge is the age a per-session state file may go at: 7
// days, or the quality-cache cleanup's own retention when that is longer (a
// user who keeps those files longer keeps them here too).
func flLeftoverStateMinAge() time.Duration {
	age := flLeftoverStateAge
	if v, ok := os.LookupEnv("TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 7 {
			age = time.Duration(min(n, 36500)) * 24 * time.Hour
		}
	}
	return age
}

// leftovers is the flush step of the sweep; errors are swallowed.
func (c *flCtx) leftovers() {
	flSwallow(func() {
		cfg := ""
		flSwallow(func() { cfg = filepath.Dir(quality.ConfigPath(flEnv())) })
		now := time.Now()
		stop := now.Add(flLeftoverBudget)
		if !c.end.IsZero() && c.end.Before(stop) {
			stop = c.end
		}
		FlSweepLeftovers(c.snap, cfg, now, stop)
	})
}

// FlSweepLeftovers sweeps snap (data rules) and cfg (config rules) when the
// daily marker in snap is due, until stop. It returns the files removed.
func FlSweepLeftovers(snap, cfg string, now, stop time.Time) int {
	if snap == "" || !platform.PgIsRealDir(snap) || !flLeftoversDue(filepath.Join(snap, FlLeftoverMarker), now) {
		return 0
	}
	removed := 0
	if cfg != "" && platform.SamePath(cfg, snap) {
		return flSweepLeftoverDir(snap, FlLeftoverData|FlLeftoverConfig, now, stop)
	}
	removed += flSweepLeftoverDir(snap, FlLeftoverData, now, stop)
	if cfg != "" {
		removed += flSweepLeftoverDir(cfg, FlLeftoverConfig, now, stop)
	}
	return removed
}

// flLeftoversDue: the marker is missing, a day old or dated in the future; it
// is stamped with now first, so a sweep that dies waits a day too. A marker
// that is not a plain file stops the sweep.
func flLeftoversDue(marker string, now time.Time) bool {
	if a, err := platform.PgAttrs(marker); err == nil {
		if a&(platform.PgAttrDirectory|platform.PgAttrReparse) != 0 {
			return false
		}
		st, err := os.Stat(marker)
		if err != nil {
			return false
		}
		if age := now.Sub(st.ModTime()); age >= 0 && age < flLeftoverEvery {
			return false
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return false
	}
	_ = f.Close()
	return os.Chtimes(marker, now, now) == nil
}

// flSweepLeftoverDir applies rules to the files directly in dir.
func flSweepLeftoverDir(dir string, rules int, now, stop time.Time) int {
	if !platform.PgIsRealDir(dir) {
		return 0
	}
	d, err := os.Open(dir)
	if err != nil {
		return 0
	}
	entries, _ := d.ReadDir(flLeftoverMaxEntries)
	_ = d.Close()
	removed := 0
	for _, e := range entries {
		if !time.Now().Before(stop) {
			break
		}
		j := FlLeftoverRule(dir, e.Name(), rules)
		if j != nil && flLeftoverRemove(filepath.Join(dir, e.Name()), now, j) {
			removed++
		}
	}
	return removed
}

// flLeftoverJudge is what a name allows: the age before it may go, and a
// last check on the open file (true keeps it).
type flLeftoverJudge struct {
	MinAge time.Duration
	keep   func(fi *windows.ByHandleFileInformation) bool
}

// FlLeftoverRule is the rule for name in dir, nil when no rule deletes it.
func FlLeftoverRule(dir, name string, rules int) *flLeftoverJudge {
	if strings.HasSuffix(strings.ToLower(name), ".lock") {
		return nil // an OS lock file: never
	}
	if m := flLeaseDebrisRe().FindStringSubmatch(name); m != nil {
		lease, kind, nonce := filepath.Join(dir, m[1]), m[2], m[3]
		switch {
		case kind == "candidate" && len(nonce) == 32:
			return &flLeftoverJudge{MinAge: flLeftoverDebrisAge, keep: func(fi *windows.ByHandleFileInformation) bool {
				return fi.NumberOfLinks != 1 || flLeaseOwnerLive(lease, nonce, fi)
			}}
		case kind == "reclaim" && len(nonce) == 32, kind == "stale" && len(nonce) >= 8 && len(nonce) <= 64:
			return &flLeftoverJudge{MinAge: flLeftoverDebrisAge}
		}
		return nil
	}
	if flGoTempRe().MatchString(name) || platform.IsAtomicTempName(name) {
		return &flLeftoverJudge{MinAge: FlLeftoverTempAge}
	}
	if rules&FlLeftoverData != 0 && (name == SsDmnScriptName || name == SsDmnLauncherName) {
		return &flLeftoverJudge{MinAge: flLeftoverDebrisAge}
	}
	if rules&FlLeftoverConfig != 0 {
		if flPyTempRe().MatchString(name) {
			return &flLeftoverJudge{MinAge: flLeftoverDebrisAge}
		}
		if flSessionStateRe().MatchString(name) {
			return &flLeftoverJudge{MinAge: flLeftoverStateMinAge()}
		}
		if flSessionMarkerRe().MatchString(name) {
			return &flLeftoverJudge{MinAge: flLeftoverMarkerAge}
		}
	}
	return nil
}

// flLeaseOwnerLive: the candidate cand (named after nonce) may still be the
// owner of lease. Only a lease that is certainly missing frees it; one that
// cannot be opened or read keeps it.
func flLeaseOwnerLive(lease, nonce string, cand *windows.ByHandleFileInformation) bool {
	h, fi, err := flLeftoverOpen(lease, windows.GENERIC_READ)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	f := os.NewFile(uintptr(h), lease)
	defer f.Close()
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return true
	}
	if fi.VolumeSerialNumber == cand.VolumeSerialNumber && fi.FileIndexHigh == cand.FileIndexHigh &&
		fi.FileIndexLow == cand.FileIndexLow {
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(f, flLeftoverLeaseRead))
	return err != nil || bytes.Contains(raw, []byte(nonce))
}

// flLeftoverOpen opens the entry itself (a link is opened as the link) for
// access, sharing everything so no lease holder is ever blocked.
func flLeftoverOpen(path string, access uint32) (windows.Handle, *windows.ByHandleFileInformation, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, nil, err
	}
	h, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		_ = windows.CloseHandle(h)
		return 0, nil, err
	}
	return h, &fi, nil
}

// flLeftoverRemove deletes path when j allows it: a plain, writable file not
// modified for j.MinAge (a future time keeps it) that j.keep does not keep.
// The file judged is the one deleted (delete-on-close on the same handle).
func flLeftoverRemove(path string, now time.Time, j *flLeftoverJudge) bool {
	h, fi, err := flLeftoverOpen(path, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT|
		windows.FILE_ATTRIBUTE_READONLY) != 0 {
		return false
	}
	mtime := time.Unix(0, fi.LastWriteTime.Nanoseconds())
	if age := now.Sub(mtime); age < j.MinAge {
		return false
	}
	if j.keep != nil && j.keep(fi) {
		return false
	}
	del := byte(1) // FILE_DISPOSITION_INFO{DeleteFile: TRUE}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1) == nil
}
