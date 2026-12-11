//go:build windows

package cmdmisc

// pg_purge_windows.go: `tokopt purge [--confirm] [--force]`, the port of
// measure.py purge (quality_archive._purge_all_data): every Token Optimizer
// data directory, listed by default, deleted with --confirm after the user
// types PURGE. Transcripts, settings.json and hook registrations are never
// touched. Python's platform list on this fork is ~/.claude only.
//
// Discovery, the daemon PID check and every hint are worked out before the
// first line is printed; a value the port cannot judge there hands off
// (exit 75) with nothing printed or changed. Deletion is pg_tree_windows.go:
// a candidate is deleted only when it resolves exactly where it is named
// under its owner (CLAUDE_DIR, or the plugin-data identity), never through a
// link or junction; anything else is reported and left alone.

import (
	"bufio"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

type pgPurgeCand struct {
	path, label string
	details     []string
	owner       string // the root it must resolve inside
	inside      bool   // PgInside(path, owner) at discovery
}

type pgPurgePlan struct {
	cands   []pgPurgeCand
	running int64 // the live daemon PID (0: none)
	ours    bool  // its image name says python, measure, tokopt or LegacyBinName
	killCLI string
}

// pgExistsNotLink is `p.exists() and not p.is_symlink()`.
func pgExistsNotLink(p string) bool { return quality.PtQExists(p) && !pgIsLink(p) }

// pgChildLines is `[f"    - {c.name}" for c in sorted(p.iterdir())]` ([] when it raises).
func pgChildLines(p string) []string {
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.SliceStable(names, func(i, j int) bool { return settings.SsHHealPyLower(names[i]) < settings.SsHHealPyLower(names[j]) })
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, "    - "+n)
	}
	return out
}

// pgHomeDisplay is "~/" + str(p.relative_to(Path.home())), or str(p).
func pgHomeDisplay(p string) string {
	home, _ := platform.UserHome()
	if home == "" || !filepath.IsAbs(home) {
		pyx.PtQFail("Path.home() this port cannot resolve")
	}
	h, q := filepath.Clean(home), filepath.Clean(p)
	prefix := strings.TrimSuffix(h, `\`) + `\` // a drive root already ends with it
	if len(q) > len(prefix) && strings.EqualFold(q[:len(prefix)], prefix) {
		return "~/" + q[len(prefix):]
	}
	if strings.EqualFold(q, h) {
		return "~/."
	}
	return q
}

// pgPurgeDiscover is the plan, ok=false where this port cannot judge a part
// of it (the reason in pyx.AvWhy).
func pgPurgeDiscover(c *settings.SsCtx, force bool) (*pgPurgePlan, bool) {
	plan, err := platform.SkipValue(func() *pgPurgePlan { return pgPurgeFind(c, force) })
	return plan, err == nil
}

func pgPurgeFind(c *settings.SsCtx, force bool) *pgPurgePlan {
	plan := &pgPurgePlan{}
	home, found := platform.ClaudeHome()
	if !found {
		pyx.PtQFail("claude home")
	}
	add := func(path, label string, details []string, owner string) {
		plan.cands = append(plan.cands, pgPurgeCand{path, label, details, owner, PgInside(path, owner)})
	}
	// Primary data directory, then the legacy backup directory.
	if dir := filepath.Join(home, "token-optimizer"); pgExistsNotLink(dir) {
		add(dir, "~/.claude/token-optimizer/", pgChildLines(dir), home)
	}
	if dir := filepath.Join(home, "_backups", "token-optimizer"); pgExistsNotLink(dir) {
		add(dir, "~/.claude/_backups/token-optimizer/", nil, home)
	}
	// Plugin data (trends.db, session-store/, tool-archive/, dashboard, logs, daemon).
	ident, found := platform.PtPluginDataDir()
	if !found {
		pyx.PtQFail("plugin data dir")
	}
	if ident != "" {
		if dir := filepath.Join(ident, "data"); pgExistsNotLink(dir) {
			add(dir, pgHomeDisplay(dir)+"/", pgChildLines(dir), ident)
		}
	}

	// Daemon guard: DAEMON_LOG_DIR/daemon.pid naming a live process.
	if pidFile := filepath.Join(c.Snap, "logs", "daemon.pid"); quality.PtQExists(pidFile) {
		if data, err := os.ReadFile(pidFile); err == nil && utf8.Valid(data) {
			v, valid, sure := pyx.IntStr(analytics.SsPyText(data))
			if !sure {
				pyx.PtQFail("daemon.pid this port cannot parse")
			}
			if valid && v > 0 && sessionstart.SsDmn2WinPidRunning(v) {
				plan.running = v
			}
		}
	}
	plan.killCLI = ledger.SsDmnMeasureCLI(c) + " kill-stale"
	if plan.running != 0 && force {
		if plan.running > 0xFFFFFFFF {
			pyx.PtQFail("daemon PID beyond a DWORD") // os.kill raises OverflowError
		}
		name := ""
		if list, err := platform.Snapshot(); err == nil {
			name = analytics.McProcessNames(list)[uint32(plan.running)].Name
		}
		// tokopt (formerly LegacyBinName) is the native daemon; Python only knew its own two names.
		plan.ours = strings.Contains(name, "python") || strings.Contains(name, "measure") || strings.Contains(name, "tokopt") ||
			strings.Contains(name, platform.LegacyBinName)
	}
	return plan
}

// pgTerminate is os.kill(pid, signal.SIGTERM) on Windows: TerminateProcess(15).
func pgTerminate(pid int64) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 15)
}

// pgReadConfirm is input("> ").strip(): ok=false on EOF or Ctrl+C.
func pgReadConfirm(w io.Writer) (string, bool) {
	_, _ = io.WriteString(w, "> ")
	type res struct {
		s  string
		ok bool
	}
	got := make(chan res, 1)
	go func() {
		s, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && s == "" {
			got <- res{"", false}
			return
		}
		got <- res{pyx.StripSpace(strings.ToValidUTF8(s, "�")), true}
	}()
	intr := make(chan os.Signal, 1)
	signal.Notify(intr, os.Interrupt)
	defer signal.Stop(intr)
	select {
	case r := <-got:
		return r.s, r.ok
	case <-intr:
		return "", false
	}
}

func RunPurge(args []string) int {
	confirm := settings.ContainsStr(args, "--confirm")
	force := settings.ContainsStr(args, "--force")
	c, ok := keepwarm.DmCLIContext("")
	if !ok {
		return keepwarm.DmExitHandoff
	}
	plan, ok := pgPurgeDiscover(c, force)
	if !ok {
		return keepwarm.DmExitHandoff
	}
	w := checkpoint.PtTextStdout(os.Stdout)
	say := func(s string) { _, _ = io.WriteString(w, s+"\n") }
	pid := pyx.Itoa64(plan.running)

	if plan.running != 0 && !force {
		say("WARNING: Dashboard daemon is running (PID " + pid + "). Stop it first with:")
		say("  " + plan.killCLI)
		say("Or re-run with --force to stop it automatically.")
		return 0
	}
	if plan.running != 0 && force {
		if plan.ours {
			if err := pgTerminate(plan.running); err != nil {
				say("[Token Optimizer] Warning: could not stop daemon PID " + pid + ": " + pgPyErr(err))
			} else {
				say("[Token Optimizer] Stopped dashboard daemon (PID " + pid + ").")
			}
		} else {
			say("[Token Optimizer] PID " + pid + " is not a Python/Token Optimizer process (recycled PID). Ignoring stale PID file.")
		}
	}

	say("Token Optimizer Data Purge")
	say("==========================")
	say("")
	if len(plan.cands) == 0 {
		say("Nothing found. Token Optimizer has no local data to remove.")
		return 0
	}
	sizes := make([]int64, len(plan.cands))
	var total int64
	for i, cd := range plan.cands {
		sizes[i] = PgDirSize(cd.path)
		total += sizes[i]
	}
	n := len(plan.cands)
	if confirm {
		word := "ies"
		if n == 1 {
			word = "y"
		}
		say("Deleting " + pyx.Itoa64(int64(n)) + " director" + word + " (" + pgFmtSize(total) + " total):\n")
	} else {
		word := "directories"
		if n == 1 {
			word = "directory"
		}
		say("The following " + word + " will be deleted (" + pgFmtSize(total) + " total):\n")
	}
	for i, cd := range plan.cands {
		say("  " + cd.label + " (" + pgFmtSize(sizes[i]) + ")")
		for _, d := range cd.details[:min(8, len(cd.details))] {
			say(d)
		}
		if len(cd.details) > 8 {
			say("    ... and " + pyx.Itoa64(int64(len(cd.details)-8)) + " more items")
		}
		if !cd.inside {
			say("    NOTE: cannot confirm this path is inside " + cd.owner + " (link or junction on the way); it will NOT be deleted.")
		}
	}
	say("")
	say("NOT deleted (belongs to host platform):")
	say("  - Claude Code transcripts (~/.claude/projects/*/sessions/)")
	say("  - settings.json hook registrations")
	say("")
	if !confirm {
		say("Run with --confirm to delete.")
		return 0
	}

	// Double confirmation: interactive input only.
	say("WARNING: This will permanently delete all Token Optimizer data listed above.")
	say("Type 'PURGE' (all caps) to confirm deletion:")
	response, ok := pgReadConfirm(w)
	if !ok {
		say("\nAborted.")
		return 0
	}
	if response != "PURGE" {
		say("Expected 'PURGE', got '" + response + "'. Aborted.")
		return 0
	}

	deleted, errs := 0, 0
	for _, cd := range plan.cands {
		if pgIsLink(cd.path) {
			say("  Skipped (symlink): " + cd.label)
			continue
		}
		if PgIsReparse(cd.path) {
			say("  Error deleting " + cd.label + ": " + PgRmtreeLink.Error())
			errs++
			continue
		}
		// Checked again now: the user may have taken a while to type PURGE.
		if !PgInside(cd.path, cd.owner) {
			say("  Not deleted (cannot confirm it is inside " + cd.owner + "): " + cd.label)
			errs++
			continue
		}
		if err := PgRemoveTree(cd.path); err != nil {
			say("  Error deleting " + cd.label + ": " + pgPyErr(err))
			errs++
			continue
		}
		say("  Deleted: " + cd.label)
		deleted++
	}
	say("")
	word := "ies"
	if deleted == 1 {
		word = "y"
	}
	if errs == 0 {
		say("Purge complete. " + pyx.Itoa64(int64(deleted)) + " director" + word + " removed (" + pgFmtSize(total) + ").")
	} else {
		say("Purge finished with " + pyx.Itoa64(int64(errs)) + " error(s). " + pyx.Itoa64(int64(deleted)) + " director" + word + " removed.")
	}
	return 0
}
