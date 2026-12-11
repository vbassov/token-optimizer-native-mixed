//go:build windows

package sessionstart

// ss_eh_misc_sweep_windows.go: quality_archive.maybe_sweep_stale_leases()
// (the once-a-day stale-lease sweeper of ensure-health) with
// hook_runtime._sweep_stale_leases / _sweep_qlease_is_stale /
// _sweep_mtime_is_stale and lease_candidate_cleanup.sweep / owner_is_gone.

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssSweepThrottleS   = 86400 // _QLEASE_SWEEP_THROTTLE_SECONDS
	ssSweepLeaseGrace  = 3600  // _SWEEP_LEASE_EXPIRED_GRACE
	ssSweepMtimeAge    = 86400 // _SWEEP_MTIME_AGE / lease_candidate_cleanup._AGE
	ssSweepMaxFiles    = 2000
	ssSweepMarkerName  = ".qlease-sweep-throttle" // _QLEASE_SWEEP_MARKER
	ssSweepCandReadCap = 4096
)

var ssSweepCandidateRe = pyx.LazyRe(`^\.\.(?:archive-cleanup\.lease|cohort_tripwire\.lock\.lease)\.candidate-[0-9a-f]{32}$`)

// ssMiscOwnerIsGone is lease_candidate_cleanup.owner_is_gone (tests replace it).
var ssMiscOwnerIsGone = keepwarm.SsWinOwnerIsGone

// ssEHSweepLeases is maybe_sweep_stale_leases(): at most once a day, sweep
// the quality-cache dir's dead lease artifacts and the data dir's orphaned
// lease candidates, then stamp the throttle marker.
func ssEHSweepLeases(c *settings.SsCtx) {
	marker := filepath.Join(c.Env.CacheDir, ssSweepMarkerName)
	if st, err := os.Stat(marker); err == nil && analytics.SsMiscNowS()-hookmisc.SsMiscMtime(st) < ssSweepThrottleS {
		return
	}
	ssSweepStaleLeases(c.Env.CacheDir, analytics.SsMiscNowS())
	ssSweepLeaseCandidates(c.Snap, analytics.SsMiscNowS())
	if os.MkdirAll(filepath.Dir(marker), 0o777) == nil {
		_ = ssMiscTouch(marker)
	}
}

// ssSweepStaleLeases is hook_runtime._sweep_stale_leases(directory, now).
func ssSweepStaleLeases(dir string, now float64) int {
	removed := 0
	if !platform.IsDirFollow(dir) {
		return 0
	}
	leaseCutoff := now - ssSweepLeaseGrace
	mtimeCutoff := now - ssSweepMtimeAge
	entries, err := settings.PtReadDirUnsorted(dir)
	if err != nil {
		return 0
	}
	for seen, e := range entries {
		if seen >= ssSweepMaxFiles {
			break
		}
		name := e.Name()
		if name == "" || e.IsDir() {
			continue
		}
		mtimeStale := func() bool {
			info, err := e.Info()
			return err == nil && hookmisc.SsMiscMtime(info) < mtimeCutoff
		}
		remove := false
		switch {
		case strings.HasSuffix(name, ".qlease"):
			stale, abort := ssSweepQleaseIsStale(filepath.Join(dir, name), leaseCutoff, mtimeStale)
			if abort {
				return removed // an AttributeError reaches the outer except
			}
			remove = stale
		case strings.HasPrefix(name, ".") && (strings.Contains(name, ".candidate-") || strings.Contains(name, ".reclaim-")):
			remove = mtimeStale()
		case strings.HasSuffix(name, ".qlock"):
			remove = mtimeStale()
		}
		if remove && os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}

// ssSweepQleaseIsStale is _sweep_qlease_is_stale: (remove, abort the scan).
func ssSweepQleaseIsStale(path string, leaseCutoff float64, mtimeStale func() bool) (bool, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return mtimeStale(), false
	}
	raw = bytes3TrimBOM(raw)
	if len(raw) >= 4 && (raw[0] == 0 || raw[1] == 0 || raw[2] == 0 || raw[3] == 0) {
		pyx.PtQFail("qlease in a UTF-16/32 encoding")
	}
	if !utf8.Valid(raw) {
		if bytes.IndexByte(raw, 0xED) >= 0 {
			pyx.PtQFail("qlease that may hold surrogatepass bytes")
		}
		return mtimeStale(), false // UnicodeDecodeError is a ValueError: mtime gate
	}
	v, err := pyx.JsonLoads(string(raw))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("qlease JSON this port cannot judge")
	}
	if err != nil {
		return mtimeStale(), false
	}
	owner, ok := v.(pyx.JsonObj)
	if !ok {
		return false, true // owner.get: AttributeError
	}
	expires, _ := pyx.JsonObjGet(owner, "expires_wall")
	if n, isNum := pyx.PtQNumOf(expires); isNum && ssNumPositive(n) {
		return n.Float() < leaseCutoff, false
	}
	return mtimeStale(), false
}

// ssNumPositive is `x > 0` for an int / float.
func ssNumPositive(n pyx.Num) bool {
	if n.IsF {
		return n.F > 0
	}
	return n.I > 0
}

func bytes3TrimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

// ssSweepLeaseCandidates is lease_candidate_cleanup.sweep(directory, now).
func ssSweepLeaseCandidates(dir string, now float64) int {
	cutoff := now - ssSweepMtimeAge
	removed := 0
	entries, err := settings.PtReadDirUnsorted(dir)
	if err != nil {
		return 0
	}
	for index, e := range entries {
		if index >= ssSweepMaxFiles {
			break
		}
		if !ssSweepCandidateRe().MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		// entry.stat(follow_symlinks=False): on Windows the scandir data,
		// cached on the entry. The re-check before the unlink reads that same
		// cache, so it always passes there; the port keeps it a no-op too.
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || hookmisc.SsMiscMtime(info) >= cutoff {
			continue
		}
		if pid, ok := ssSweepCandidatePid(path); !ok {
			continue // open() raised OSError
		} else if pid > 0 && !ssMiscOwnerIsGone(pid) {
			continue
		}
		if os.Remove(path) == nil {
			removed++
		}
	}
	return removed
}

// ssSweepCandidatePid is the owner pid of a candidate file: (pid, opened).
// A file that does not parse (ValueError / TypeError / AttributeError)
// answers pid 0: the candidate is reaped.
func ssSweepCandidatePid(path string) (int64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	if !utf8.Valid(raw) {
		if len(raw) > ssSweepCandReadCap {
			pyx.PtQFail("lease candidate with bad UTF-8 past its 4096-char read")
		}
		return 0, true // UnicodeDecodeError (ValueError): reaped
	}
	// f.read(4096) in text mode: the first 4096 characters after newline
	// translation.
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	if n := 0; len(text) > ssSweepCandReadCap {
		for i := range text {
			if n == ssSweepCandReadCap {
				text = text[:i]
				break
			}
			n++
		}
	}
	v, err := pyx.JsonLoads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("lease candidate JSON this port cannot judge")
	}
	if err != nil {
		return 0, true
	}
	owner, ok := v.(pyx.JsonObj)
	if !ok {
		return 0, true
	}
	p, has := pyx.JsonObjGet(owner, "pid")
	if !has {
		return 0, true
	}
	switch x := p.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				pyx.PtQFail("lease candidate pid outside int64")
			}
			return n, true
		}
		return ssSweepIntOfFloat(pyx.FloatOf(x)), true
	case float64:
		return ssSweepIntOfFloat(x), true
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual pid str")
		}
		if !valid {
			return 0, true
		}
		return n, true
	}
	return 0, true // None / containers: TypeError
}

func ssSweepIntOfFloat(f float64) int64 {
	if math.IsNaN(f) {
		return 0 // ValueError: reaped
	}
	if math.IsInf(f, 0) {
		pyx.PtQFail("int() of an infinite pid") // OverflowError escapes the sweep
	}
	return pyx.TruncInt(f)
}
