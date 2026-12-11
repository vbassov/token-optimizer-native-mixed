//go:build windows

package cmdmisc

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// DmSchedulerRefusal is measure._SCHEDULER_REFUSAL.
const DmSchedulerRefusal = "refused: HOME is redirected away from this account's real home, or this " +
	"account's existing Token Optimizer job belongs to a different install " +
	"(another CLAUDE_CONFIG_DIR or data dir); scheduler jobs are per account. " +
	"Run `setup-daemon --uninstall` from the install that owns it first, or set " +
	"TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER=1 to override"

// dmSweepDirSafe is _daemon_sweep_dir_is_safe(dir): a real directory whose
// real path is under the plugin-data base (or is this install's own), so a
// linked "data" child cannot redirect the deletions.
func dmSweepDirSafe(dir, snap, base string) bool {
	lst, err := os.Lstat(dir)
	if err != nil || lst.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	resolved, ok := platform.ResolveExisting(dir)
	if !ok {
		return false
	}
	if strings.EqualFold(resolved, platform.ResolveLoose(snap)) {
		return true
	}
	return sessionstart.SsDmn2RelTo(resolved, platform.ResolveLoose(base))
}

// dmIdentityDirs is _daemon_identity_snapshot_dirs(this_install_only).
func dmIdentityDirs(c *settings.SsCtx, only bool) []string {
	if only {
		return []string{c.Snap}
	}
	dirs := []string{c.Snap}
	home, ok := platform.ClaudeHome()
	if !ok {
		pyx.PtQFail("claude home for the uninstall sweep")
	}
	base := filepath.Join(home, "plugins", "data")
	entries, _ := os.ReadDir(base)
	for _, entry := range entries {
		if !strings.HasPrefix(strings.ToLower(entry.Name()), "token-optimizer-") {
			continue
		}
		ident := filepath.Join(base, entry.Name())
		data := filepath.Join(ident, "data")
		if dmSweepDirSafe(ident, c.Snap, base) && dmSweepDirSafe(data, c.Snap, base) {
			dirs = append(dirs, data)
		}
	}
	sort.Strings(dirs)
	seen := map[string]bool{}
	out := dirs[:0]
	for _, d := range dirs {
		key := strings.ToLower(platform.ResolveLoose(d))
		if !seen[key] {
			seen[key] = true
			out = append(out, d)
		}
	}
	return out
}

func dmSchtasksXMLs(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, entry := range entries {
		if ok, _ := filepath.Match("*schtasks-daemon*.xml", strings.ToLower(entry.Name())); ok {
			out = append(out, filepath.Join(dir, entry.Name()))
		}
	}
	return out
}

// dmDaemonFiles are the per-identity artifacts the uninstall deletes.
func dmDaemonFiles(dir string) []string {
	var out []string
	for _, name := range []string{hookmisc.SsDmnScriptName, hookmisc.SsDmnLauncherName, sessionstart.SsDmn2TokenName, sessionstart.SsDmn2HostName} {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// dmTombstone is _write_uninstall_tombstone(dir).
func dmTombstone(c *settings.SsCtx, dir string) {
	path := filepath.Join(dir, sessionstart.SsDmnThrash)
	err := os.MkdirAll(dir, 0o777)
	if err == nil {
		err = os.WriteFile(path, []byte("uninstalled"), 0o666) // _UNINSTALL_TOMBSTONE_MARKER
	}
	if err != nil {
		c.Warn("[Token Optimizer] Warning: could not write uninstall tombstone at " + path + ": " + err.Error() + "\n" +
			"  If the daemon is still running after uninstall, remove the LaunchAgent/task/unit manually.\n")
	}
}

type dmSwept struct {
	dir   string
	items []string
}

// DmUninstallDaemon is _uninstall_task_scheduler_daemon(only, dry).
func DmUninstallDaemon(c *settings.SsCtx, only, dry bool) {
	if dry {
		var would []string
		var per []dmSwept
		for _, dir := range dmIdentityDirs(c, only) {
			var items []string
			for _, p := range dmDaemonFiles(dir) {
				if _, err := os.Stat(p); err == nil {
					items = append(items, p)
				}
			}
			items = append(items, dmSchtasksXMLs(dir)...)
			if len(items) > 0 {
				per = append(per, dmSwept{dir, items})
				would = append(would, items...)
			}
		}
		if len(would) == 0 {
			c.Print("[Token Optimizer] No daemon artifacts found. Nothing to remove.")
			return
		}
		c.Print("[Token Optimizer] Dashboard daemon would be removed.")
		for _, p := range would {
			c.Print("  Would delete: " + p)
		}
		if !only {
			c.Print("  Would sweep all token-optimizer-* identities:")
			for _, s := range per {
				c.Print("    " + s.dir + ": " + strconv.Itoa(len(s.items)) + " file(s)")
			}
		}
		return
	}
	dirs := dmIdentityDirs(c, only) // may hand off: before the first write
	dmTombstone(c, c.Snap)          // first, so a racing respawn exits
	var removed, failed []string
	var per []dmSwept
	sessionstart.SsDmn2Schtasks([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 10*time.Second)
	if p := sessionstart.SsDmn2Schtasks([]string{"/Delete", "/TN", quality.PtQDaemonTaskName, "/F"}, 10*time.Second); p.Err == nil && !p.Missing && p.Rc == 0 {
		removed = append(removed, "Scheduled Task: "+quality.PtQDaemonTaskName)
		analytics.DbHealthTasksForget(c.Snap)
		for _, dir := range dirs {
			analytics.DbHealthTasksForget(dir)
		}
	}
	for _, dir := range dirs {
		var items []string
		for _, p := range dmDaemonFiles(dir) {
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				continue
			}
			if hookmisc.SsDmn2Unlink(p) == nil {
				items = append(items, p)
			} else {
				failed = append(failed, p)
			}
		}
		// The tombstone stays: only a reinstall clears it.
		dmTombstone(c, dir)
		for _, x := range dmSchtasksXMLs(dir) {
			if hookmisc.SsDmn2Unlink(x) == nil {
				items = append(items, x)
			}
		}
		if len(items) > 0 {
			per = append(per, dmSwept{dir, items})
			removed = append(removed, items...)
		}
	}
	// _print_identity_sweep_report
	if len(removed) > 0 {
		c.Print("[Token Optimizer] Dashboard daemon removed.")
		for _, p := range removed {
			c.Print("  Deleted: " + p)
		}
		if len(per) > 0 && !only && len(failed) == 0 {
			c.Print("  Swept all token-optimizer-* identities:")
			for _, s := range per {
				c.Print("    " + s.dir + ": " + strconv.Itoa(len(s.items)) + " file(s)")
			}
		}
	} else if len(failed) == 0 {
		c.Print("[Token Optimizer] No daemon artifacts found. Nothing to remove.")
	}
	if len(failed) > 0 {
		c.Print("  WARNING: " + strconv.Itoa(len(failed)) + " daemon artifact(s) could NOT be removed (permission denied or in use).")
		for _, p := range failed {
			c.Print("    Survived: " + p)
		}
		c.Print("    A surviving daemon-token is a live CSRF secret -- delete these manually, then re-run.")
	}
}
