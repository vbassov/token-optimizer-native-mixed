//go:build windows

package hookmisc

// fl_retention_windows.go: the two opt-in retention steps of a flush,
// plugin_env.reclaim_orphaned_plugin_data_dirs() and
// continuity._prune_trends_db(). Both delete data, so anything unreadable or
// uncertain keeps it.

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// orphans: without TOKEN_OPTIMIZER_RECLAIM_ORPHANED_DATA Python deletes nothing
// and only prints to stderr (NUL for this detached worker).
func (c *flCtx) orphans() {
	switch strings.ToLower(pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_RECLAIM_ORPHANED_DATA"))) {
	case "1", "true", "yes", "on":
		flSwallow(FlReclaimOrphans)
	}
}

// FlReclaimOrphans removes plugin-data identities that are neither active nor
// registered and that nothing touched for the retention window (7 days least).
func FlReclaimOrphans() {
	days := int64(30)
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_ORPHAN_RETENTION_DAYS"); set {
		n, valid, sure := pyx.IntStr(pyx.StripSpace(v))
		if !sure {
			return
		}
		if valid {
			days = n
		}
	}
	days = max(7, days)
	if days > 100_000 {
		return
	}
	cutoff := platform.PtNow() - float64(days)*86400
	home, ok := platform.ClaudeHome()
	if !ok {
		return
	}
	base := filepath.Join(home, "plugins", "data")
	registered, ok := platform.PtRegisteredPluginDataDirs(home)
	if !ok || len(registered) == 0 {
		return
	}
	active, ok := platform.PtPluginDataDir()
	if !ok {
		return
	}
	// protected is re-read on every call: a reinstall can register a name again.
	protected := func(path string) bool {
		reg, ok1 := platform.PtRegisteredPluginDataDirs(home)
		act, ok2 := platform.PtPluginDataDir()
		if !ok1 || !ok2 {
			return true
		}
		target := platform.ResolveLoose(path)
		st, serr := os.Stat(path)
		// Python's resolve() follows junctions and platform.ResolveLoose does not, so
		// the directories themselves are compared too.
		same := func(other string) bool {
			if other == "" {
				return false
			}
			if platform.SamePath(platform.ResolveLoose(other), target) {
				return true
			}
			o, err := os.Stat(other)
			return serr == nil && err == nil && os.SameFile(st, o)
		}
		// The override counts even when only its junction target is under base.
		if same(act) || same(os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA")) {
			return true
		}
		return slices.ContainsFunc(reg, same)
	}
	old := func(path string) bool {
		latest, ok := flLatestTreeMtime(path)
		return ok && latest < cutoff
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, en := range entries {
		name := en.Name()
		if !strings.HasPrefix(strings.ToLower(name), "token-optimizer-") {
			continue
		}
		path := filepath.Join(base, name)
		if !platform.IsSafeSubdir(path, base) || protected(path) || !old(path) {
			continue
		}
		// Claim the tree by rename, then check it again before deleting.
		claimed := filepath.Join(base, fmt.Sprintf(".%s.reclaiming-%d-%d", name, os.Getpid(), time.Now().UnixMilli()))
		if os.Rename(path, claimed) != nil {
			continue
		}
		if !old(claimed) || protected(path) {
			_ = os.Rename(claimed, path)
			continue
		}
		if err := os.RemoveAll(claimed); err != nil {
			flAnnounceReclaim("[Token Optimizer] Could not reclaim orphaned plugin data identity "+name+": OSError", active)
			continue
		}
		flAnnounceReclaim("[Token Optimizer] Reclaimed orphaned plugin data identity: "+name, active)
	}
}

// flLatestTreeMtime is _latest_tree_mtime: ok=false for a link or junction
// anywhere in the tree, or for anything unreadable.
func flLatestTreeMtime(root string) (latest float64, ok bool) {
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := os.Lstat(p) // a directory listing's mtime can lag on NTFS
		if err != nil {
			return err
		}
		if st.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fs.ErrInvalid
		}
		latest = max(latest, float64(st.ModTime().UnixNano())/1e9)
		return nil
	})
	return latest, err == nil
}

// flAnnounceReclaim appends the notice to <active>/data/orphan-reclamation.log.
func flAnnounceReclaim(msg, active string) {
	if active == "" {
		return
	}
	dir := filepath.Join(active, "data")
	if store.MkdirLeafMode(dir, 0o700) != nil {
		return
	}
	_ = platform.PtAppendLog(filepath.Join(dir, "orphan-reclamation.log"),
		[]byte(fmt.Sprintf("%d %s\r\n", time.Now().Unix(), msg)), 0o600, platform.PtLogCapDiagnostic)
}

// trends is _prune_trends_db(): a no-op unless
// TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS asks for a positive window.
func (c *flCtx) trends() {
	const key = "TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS"
	v, set := os.LookupEnv(key)
	if !set || pyx.StripSpace(v) == "" {
		return
	}
	// _int_env: a value int() rejects warns (on the worker's NUL stderr) and
	// is 0, so nothing is pruned. A value this port cannot read (non-ASCII
	// digits, past int64) prunes nothing either: never delete on a guess.
	if _, valid, sure := pyx.IntStr(pyx.StripSpace(v)); !valid || !sure {
		return
	}
	var cutoff time.Time
	if !flSure("trends", func() {
		e := flEnv()
		// A window past year 1 raises in Python and deletes nothing.
		if days := quality.IntEnv(e, key, 0); days > 0 && days <= 700_000 {
			tz, set := e.Getenv("TZ")
			cutoff = time.Unix(platform.MtWall(time.Now().Unix(), tz, set), 0).UTC().AddDate(0, 0, -int(days))
		}
	}) || cutoff.IsZero() {
		return
	}
	path := filepath.Join(c.snap, "trends.db")
	if _, err := os.Stat(path); err != nil {
		return
	}
	iso := cutoff.Format("2006-01-02T15:04:05")
	if us := cutoff.Nanosecond() / 1000; us != 0 {
		iso += fmt.Sprintf(".%06d", us)
	}
	flSwallow(func() { flPruneTrends(path, iso) })
}

// flPruneTrends deletes source rows older than the cutoff; daily closes and
// corrections stay. Any failure leaves the transaction uncommitted.
func flPruneTrends(path, iso string) {
	db, err := platform.SqlConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.Close()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"PRAGMA busy_timeout=5000", nil},
		{"DELETE FROM session_log WHERE substr(collected_at,1,10) < ? AND collected_at IS NOT NULL", []any{iso[:10]}},
		{"DELETE FROM savings_events WHERE timestamp < ?", []any{iso}},
		{"DELETE FROM compression_events WHERE timestamp < ?", []any{iso}},
		{"DELETE FROM counted_reread WHERE session_uuid NOT IN " +
			"(SELECT session_uuid FROM session_log WHERE session_uuid IS NOT NULL)", nil},
	} {
		if _, err := store.ColSchExec(db, q.sql, q.args...); err != nil {
			return
		}
	}
	_ = db.Commit()
}
