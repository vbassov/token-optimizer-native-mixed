//go:build windows

package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	flTestUUID  = "0b6f3c1e-2d4a-4f5b-9c8d-7e6f5a4b3c2d"
	flTestNonce = "0123456789abcdef0123456789abcdef"
	flTestOther = "fedcba9876543210fedcba9876543210"
)

// flTestDirs makes an empty data folder and config folder under a temp dir.
func flTestDirs(t *testing.T) (snap, cfg string) {
	t.Helper()
	root := t.TempDir()
	snap, cfg = filepath.Join(root, "data"), filepath.Join(root, "config")
	for _, d := range []string{snap, cfg} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	return snap, cfg
}

// flTestFile writes path and dates it age ago.
func flTestFile(t *testing.T, path, body string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	flTestAge(t, path, age)
}

func flTestAge(t *testing.T, path string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func flTestSweep(snap, cfg string, now time.Time) int {
	return hookmisc.FlSweepLeftovers(snap, cfg, now, time.Now().Add(time.Minute))
}

func flTestGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s was kept, want it deleted (%v)", filepath.Base(p), err)
		}
	}
}

func flTestKept(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was deleted, want it kept (%v)", filepath.Base(p), err)
		}
	}
}

const flTestDay = 24 * time.Hour

func TestFlLeftoversDeletesOldDebris(t *testing.T) {
	snap, cfg := flTestDirs(t)
	var gone []string
	add := func(dir, name string, age time.Duration) {
		p := filepath.Join(dir, name)
		flTestFile(t, p, "x", age)
		gone = append(gone, p)
	}
	add(snap, "dashboard-server.py", 2*flTestDay)
	add(snap, "dashboard-launcher.cmd", 2*flTestDay)
	add(snap, "..keepwarm-history.lease.candidate-"+flTestNonce, 2*flTestDay) // no lease file
	add(snap, "..keepwarm-history.lease.reclaim-"+flTestNonce, 2*flTestDay)
	add(snap, "..keepwarm-history.lease.stale-0123456789abcdef", 2*flTestDay)
	add(cfg, "..config.lease.reclaim-"+flTestNonce, 2*flTestDay)
	add(cfg, ".quality-cache-"+flTestUUID+".qlease.candidate-"+flTestNonce, 2*flTestDay)
	add(cfg, "tmp9av1o17i.json", 2*flTestDay)
	add(cfg, "tmp_abc_123.json", 2*flTestDay)
	add(cfg, "once-quality-"+flTestUUID+".json", 8*flTestDay)
	add(cfg, "once-resume-0123456789abcdef-"+flTestUUID+".json", 8*flTestDay)
	add(cfg, "quality-cache-"+flTestUUID+".json", 8*flTestDay)
	add(cfg, "quality-cache-"+flTestUUID+".qlease", 3*flTestDay)
	add(cfg, "resumable-"+flTestUUID+".json", 8*flTestDay)
	add(cfg, ".quality-cache-throttle-"+flTestUUID, 3*flTestDay)
	add(cfg, "tmp1234567890.json", 2*time.Hour)                   // os.CreateTemp("tmp*.json")
	add(cfg, "hook-status.json.25684.tmp", 2*time.Hour)           // the old hook-status writer
	add(cfg, ".hook-status.json.25684.0a1b2c3d.tmp", 2*time.Hour) // platform.WriteFileAtomic
	add(snap, "tmp42.json", 2*time.Hour)
	add(snap, ".dashboard.html.7.deadbeef.tmp", 2*time.Hour)

	// A candidate whose lease holds another nonce is not the owner.
	add(cfg, "..config.lease.candidate-"+flTestNonce, 2*flTestDay)
	flTestFile(t, filepath.Join(cfg, ".config.lease"), `{"nonce":"`+flTestOther+`"}`, 2*flTestDay)

	if n := flTestSweep(snap, cfg, time.Now()); n != len(gone) {
		t.Errorf("removed %d files, want %d", n, len(gone))
	}
	flTestGone(t, gone...)
	flTestKept(t, filepath.Join(cfg, ".config.lease"), filepath.Join(snap, hookmisc.FlLeftoverMarker))
}

func TestFlLeftoversKeepsTheLiveLeaseOwner(t *testing.T) {
	snap, cfg := flTestDirs(t)
	l := platform.NewPtLease(filepath.Join(cfg, ".config.lease"), 0, false)
	if !l.Acquire() {
		t.Fatal("the lease was not acquired")
	}
	defer l.Release()
	if _, err := os.Lstat(l.Owner); err != nil {
		t.Skip("no hard links here: the lease was created directly, without a candidate")
	}
	flTestAge(t, l.Owner, 2*flTestDay) // the lease file is the same file: dated too

	// Not the same file, but the lease holds its nonce (a lease put back by copy).
	other := filepath.Join(snap, ".x.lease")
	flTestFile(t, other, `{"nonce":"`+flTestNonce+`","released":0}`, 2*flTestDay)
	named := filepath.Join(snap, "..x.lease.candidate-"+flTestNonce)
	flTestFile(t, named, `{"nonce":"`+flTestNonce+`"}`, 2*flTestDay)

	// Still linked elsewhere (the lease moved under another name).
	moved := filepath.Join(snap, "..y.lease.candidate-"+flTestOther)
	flTestFile(t, moved, "x", 2*flTestDay)
	if err := os.Link(moved, filepath.Join(snap, "elsewhere")); err != nil {
		t.Fatal(err)
	}

	// A lease that is not a file keeps its candidates.
	if err := os.Mkdir(filepath.Join(snap, ".z.lease"), 0o777); err != nil {
		t.Fatal(err)
	}
	dirLease := filepath.Join(snap, "..z.lease.candidate-"+flTestNonce)
	flTestFile(t, dirLease, "x", 2*flTestDay)

	if n := flTestSweep(snap, cfg, time.Now()); n != 0 {
		t.Errorf("removed %d files, want 0", n)
	}
	flTestKept(t, l.Owner, l.Path, named, other, moved, dirLease)
}

func TestFlLeftoversKeepsYoungAndUnmatchedFiles(t *testing.T) {
	snap, cfg := flTestDirs(t)
	var kept []string
	add := func(dir, name string, age time.Duration) {
		p := filepath.Join(dir, name)
		flTestFile(t, p, "x", age)
		kept = append(kept, p)
	}
	// Young debris.
	add(snap, "dashboard-server.py", 23*time.Hour)
	add(snap, "..keepwarm-history.lease.stale-0123456789abcdef", time.Hour)
	add(cfg, "..config.lease.candidate-"+flTestNonce, time.Hour)
	add(cfg, "tmpabcdefgh.json", time.Hour)
	add(cfg, "quality-cache-"+flTestUUID+".json", 6*flTestDay)
	add(cfg, "resumable-"+flTestUUID+".json", 6*flTestDay)
	add(cfg, ".quality-cache-throttle-"+flTestUUID, 47*time.Hour)
	add(cfg, "quality-cache-"+flTestUUID+".qlease", 47*time.Hour)
	add(cfg, "once-quality-"+flTestUUID+".json", -time.Hour) // dated in the future
	add(cfg, "tmp1234567890.json", 50*time.Minute)
	add(cfg, "hook-status.json.25684.tmp", 50*time.Minute)
	add(snap, ".dashboard.html.7.deadbeef.tmp", 50*time.Minute)
	// Old, but no rule matches. (Names differ from the ones above in more
	// than case: the folders ignore case.)
	old := 400 * flTestDay
	for _, name := range []string{
		"tmp.json", "tmp12a.json", "tmp123.json.bak", ".x.json.12.tmp.bak", "x.json.12a.tmp", ".x.1.0a1b2c3.tmp",
		".x.1.0A1B2C3D.tmp", "x.1.0a1b2c3d.tmp", "tmpABCDEFGX.json", "tmpabcdefghi.json", "tmpabcdefg.json", "tmpabcdefgh.json.bak",
		"xtmpabcdefgh.json", "tmpabcdefgh.tmp", "tmp-bcdefgh.json",
		"once-audit-offer.json", "quality-cache-abc.json", "resumable-" + flTestUUID + ".json.tmp",
		"resumable-" + strings.ToUpper(flTestUUID) + "x.json", ".quality-cache-throttle",
		"config.json", ".config.lease", ".config.lease.lock", "..config.lease.lock",
		"x.lease.candidate-" + flTestNonce, "..config.lease.candidate-0123", "..config.cand.candidate-" + flTestNonce,
		"..config.lease.reclaim-0123456789abcdef", "..config.lease.stale-0123",
		"dashboard-server.py", "dashboard-launcher.cmd", // data-folder rules only
	} {
		add(cfg, name, old)
	}
	for _, name := range []string{
		"tmpabcdefgh.json",                                   // config-folder rule only
		"once-quality-" + flTestUUID + ".json",               // config-folder rule only
		"kw2-ended-" + strings.Repeat("ab", 32),              // live keep-warm markers
		".schtasks-daemon.xml", "upgrade-drain.lock.running", // still written by tokopt
		".keepwarm-history.lease.lock", "DASHBOARD-SERVER.PY.bak", "trends.db",
		"..x.lease.candidate-" + strings.ToUpper(flTestNonce),
	} {
		add(snap, name, old)
	}
	if err := os.MkdirAll(filepath.Join(snap, "kw2-ends"), 0o777); err != nil {
		t.Fatal(err)
	}
	add(filepath.Join(snap, "kw2-ends"), "dashboard-server.py", old) // no recursion

	// A read-only file is never deleted.
	ro := filepath.Join(snap, "dashboard-launcher.cmd")
	flTestFile(t, ro, "x", old)
	if err := os.Chmod(ro, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o666) })
	kept = append(kept, ro)

	if n := flTestSweep(snap, cfg, time.Now()); n != 0 {
		t.Errorf("removed %d files, want 0", n)
	}
	flTestKept(t, kept...)
}

// A longer quality-cache retention the user set keeps the per-session state
// files that long here too; a shorter or invalid one keeps the 7 days.
func TestFlLeftoversStateFollowsQualityCacheRetention(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"30": 30 * flTestDay, "3": 7 * flTestDay, "0": 7 * flTestDay, "x": 7 * flTestDay, "": 7 * flTestDay,
	} {
		t.Setenv("TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS", v)
		j := hookmisc.FlLeftoverRule(`C:\x`, "resumable-"+flTestUUID+".json", hookmisc.FlLeftoverConfig)
		if j == nil || j.MinAge != want {
			t.Errorf("RETENTION_DAYS=%q: rule %+v, want min age %v", v, j, want)
		}
	}
}

// The temp-file names of tokopt's writers, and near misses.
func TestFlLeftoversTempNames(t *testing.T) {
	for name, want := range map[string]bool{
		"tmp1.json": true, "tmp4294967295.json": true, "hook-status.json.1.tmp": true,
		filepath.Base(platform.PtAtomicTempName(`C:\x\quality-cache-` + flTestUUID + ".json")): true,
		"tmp.json": false, "tmp1.jsonx": false, "xtmp1.json": false, "tmp-1.json": false,
		"hook-status.json..tmp": false, "hook-status.json.1.tmpx": false, "hook-status.json.1": false,
		".hook-status.json.1.0a1b2c3.tmp": false, "hook-status.json.1.0a1b2c3d.tmp": false,
		"..x.lease.candidate-" + flTestNonce: false, "x.lock": false,
	} {
		j := hookmisc.FlLeftoverRule(`C:\x`, name, hookmisc.FlLeftoverData)
		if got := j != nil && j.MinAge == hookmisc.FlLeftoverTempAge; got != want {
			t.Errorf("%q: temp rule %v, want %v", name, got, want)
		}
	}
}

func TestFlLeftoversNeverFollowsLinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o777); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "dashboard-server.py")
	flTestFile(t, target, "x", 2*flTestDay)
	inner := filepath.Join(outside, "tmpabcdefgh.json")
	flTestFile(t, inner, "x", 2*flTestDay)

	// The data folder itself is a junction: nothing is swept.
	snapLink := filepath.Join(root, "data")
	pgTestJunction(t, snapLink, outside)
	if n := flTestSweep(snapLink, "", time.Now()); n != 0 {
		t.Errorf("a junctioned data folder: removed %d files", n)
	}
	// The config folder is a junction: nothing in it is swept.
	snap := filepath.Join(root, "real")
	if err := os.MkdirAll(snap, 0o777); err != nil {
		t.Fatal(err)
	}
	cfgLink := filepath.Join(root, "config")
	pgTestJunction(t, cfgLink, outside)
	if n := flTestSweep(snap, cfgLink, time.Now()); n != 0 {
		t.Errorf("a junctioned config folder: removed %d files", n)
	}
	flTestKept(t, target, inner)

	// Entries that are junctions or symlinks stay, and so do their targets.
	snap2, cfg2 := flTestDirs(t)
	pgTestJunction(t, filepath.Join(snap2, "dashboard-launcher.cmd"), outside)
	links := []string{filepath.Join(snap2, "dashboard-launcher.cmd")}
	if err := os.Symlink(target, filepath.Join(snap2, "dashboard-server.py")); err == nil {
		links = append(links, filepath.Join(snap2, "dashboard-server.py"))
	}
	if err := os.Symlink(inner, filepath.Join(cfg2, "tmpzzzzzzzz.json")); err == nil {
		links = append(links, filepath.Join(cfg2, "tmpzzzzzzzz.json"))
	}
	if n := flTestSweep(snap2, cfg2, time.Now()); n != 0 {
		t.Errorf("links: removed %d files", n)
	}
	flTestKept(t, append(links, target, inner)...)
}

func TestFlLeftoversRunsOnceADayWithinItsBudget(t *testing.T) {
	snap, cfg := flTestDirs(t)
	debris := filepath.Join(snap, "dashboard-server.py")
	now := time.Now()

	// Past its stop time: the day is stamped, nothing is deleted.
	flTestFile(t, debris, "x", 2*flTestDay)
	if n := hookmisc.FlSweepLeftovers(snap, cfg, now, now.Add(-time.Second)); n != 0 {
		t.Errorf("past its stop time: removed %d files", n)
	}
	flTestKept(t, debris)

	// Throttled for a day.
	if n := flTestSweep(snap, cfg, now.Add(23*time.Hour)); n != 0 {
		t.Errorf("throttled: removed %d files", n)
	}
	flTestKept(t, debris)

	// Due again a day later.
	if n := flTestSweep(snap, cfg, now.Add(25*time.Hour)); n != 1 {
		t.Errorf("due: removed %d files, want 1", n)
	}
	flTestGone(t, debris)

	// A marker that is not a plain file stops the sweep.
	snap2, cfg2 := flTestDirs(t)
	if err := os.Mkdir(filepath.Join(snap2, hookmisc.FlLeftoverMarker), 0o777); err != nil {
		t.Fatal(err)
	}
	debris2 := filepath.Join(snap2, "dashboard-server.py")
	flTestFile(t, debris2, "x", 2*flTestDay)
	if n := flTestSweep(snap2, cfg2, now); n != 0 {
		t.Errorf("a marker directory: removed %d files", n)
	}
	flTestKept(t, debris2)
}
