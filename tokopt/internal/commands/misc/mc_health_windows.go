//go:build windows

package cmdmisc

// mc_health_windows.go: `tokopt health` and `tokopt kill-stale` (daemon.py
// session_health / kill_stale_sessions, Windows paths only, with
// session_activity.py and heal_report.py). The process table comes straight from
// procs_windows.go instead of the CSV round trip. Windows has no ORPHAN class
// and no per-session version, so OUTDATED never applies.
//
// kill-stale terminates only a session positively identified as an interactive
// terminal CLI, re-verified right before the kill; every doubt keeps it alive.

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"golang.org/x/sys/windows"
)

var mcAncestryRoots = analytics.McSet("explorer.exe winlogon.exe wininit.exe services.exe smss.exe svchost.exe userinit.exe system")

const mcStartTolerance = 10.0

type mcSession struct {
	pid                    uint32
	started, identity      string
	elapsed                int64
	hasTerminal            bool
	idle                   int64
	hasIdle                bool
	source, reason, status string
	tmux                   bool
	flags                  []string
}

// mcStartLabel is _local_start_label and the elapsed seconds.
func mcStartLabel(started time.Time) (string, int64) {
	return started.Local().Format("Mon Jan 02 15:04:05 2006"), max(0, int64(time.Since(started).Seconds()))
}

var mcCreationRe = pyx.LazyRe(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?)(Z|[+-]\d{2}:\d{2})?$`)

// mcCreationFallback is _windows_process_creation: wmic, then PowerShell, for a
// process whose start time cannot be read directly.
func mcCreationFallback(pid uint32) (string, int64, bool) {
	id := strconv.FormatUint(uint64(pid), 10)
	if out, ok := analytics.McHidden(10*time.Second, "wmic", "process", "where", "ProcessId="+id, "get", "CreationDate", "/format:list"); ok {
		for _, line := range pyx.SplitLines(out) {
			v, found := strings.CutPrefix(pyx.StripSpace(line), "CreationDate=")
			if !found || len(v) < 14 {
				continue
			}
			loc := time.Local
			if len(v) >= 25 && (v[21] == '+' || v[21] == '-') {
				if m, err := strconv.Atoi(v[22:25]); err == nil {
					if v[21] == '-' {
						m = -m
					}
					loc = time.FixedZone("", m*60)
				}
			}
			if t, err := time.ParseInLocation("20060102150405", v[:14], loc); err == nil {
				label, elapsed := mcStartLabel(t)
				return label, elapsed, true
			}
		}
	}
	out, ok := analytics.McHidden(10*time.Second, "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command",
		"(Get-CimInstance Win32_Process -Filter 'ProcessId="+id+"').CreationDate | ForEach-Object { $_.ToString('o') }")
	if !ok {
		return "", 0, false
	}
	m := mcCreationRe().FindStringSubmatch(pyx.StripSpace(out))
	if m == nil {
		return "", 0, false
	}
	var t time.Time
	var err error
	if m[2] == "" {
		t, err = time.ParseInLocation("2006-01-02T15:04:05.999999999", m[1], time.Local)
	} else {
		t, err = time.Parse("2006-01-02T15:04:05.999999999Z07:00", m[1]+m[2])
	}
	if err != nil {
		return "", 0, false
	}
	label, elapsed := mcStartLabel(t)
	return label, elapsed, true
}

// McSessions is _collect_windows_claude_sessions.
func McSessions(creationFallback bool) []mcSession {
	list, err := platform.Snapshot()
	if err != nil {
		return nil
	}
	cim := map[uint32]*analytics.McDetail{}
	start := map[uint32]string{}
	electron := map[uint32]bool{}
	var claude []platform.Proc
	for _, p := range list {
		if !strings.HasPrefix(strings.ToLower(p.Name), "claude") {
			continue
		}
		claude = append(claude, p)
		d := &analytics.McDetail{Ppid: p.Ppid}
		if h, ok := platform.OpenLimited(p.Pid); ok {
			d.Path, d.Cmdline = pyx.StripSpace(platform.ImagePath(h)), pyx.StripSpace(platform.CommandLine(h))
			start[p.Pid] = platform.StartTimeUTC(h)
			_ = syscall.CloseHandle(h)
		}
		cim[p.Pid] = d
		if d.Ppid != 0 && analytics.McHasTypeArg(analytics.McOptionArgs(d.Cmdline)) {
			electron[d.Ppid] = true
		}
	}
	var names map[uint32]analytics.McName
	if len(cim) > 0 {
		names = analytics.McProcessNames(list)
	}
	// Get-Process order: by name without extension, then id.
	sort.SliceStable(claude, func(i, j int) bool {
		a, b := strings.ToLower(platform.Stem(claude[i].Name)), strings.ToLower(platform.Stem(claude[j].Name))
		if a != b {
			return a < b
		}
		return claude[i].Pid < claude[j].Pid
	})
	var out []mcSession
	for _, p := range claude {
		image := platform.Stem(p.Name)
		lower := strings.ToLower(image)
		if lower != "claude" && lower != "claude.exe" && !strings.HasPrefix(lower, "claude.") && !strings.HasPrefix(lower, "claude-") {
			continue
		}
		if p.Pid == 0 {
			continue
		}
		identity := analytics.McClassify(image, p.Pid, cim[p.Pid], electron, names)
		if identity == "terminal_cli" && start[p.Pid] == "" {
			identity = "unknown"
		}
		if identity == "helper" || identity == "desktop_app" {
			continue
		}
		s := mcSession{pid: p.Pid, started: "unknown", identity: identity, hasTerminal: true}
		if t, err := time.Parse(time.RFC3339, start[p.Pid]); err == nil {
			s.started, s.elapsed = mcStartLabel(t)
		} else if creationFallback {
			if label, elapsed, ok := mcCreationFallback(p.Pid); ok {
				s.started, s.elapsed = label, elapsed
			}
		}
		if sid, ok := platform.SessionID(p.Pid); ok {
			s.hasTerminal = sid != 0
		}
		out = append(out, s)
	}
	return out
}

func mcMillis(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case float64:
		f = x
	case json.Number:
		n, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			if !strings.ContainsAny(string(x), ".eE") {
				return 0, false // float(int) raises OverflowError: None
			}
			// json.loads reads an out-of-range float literal as +-inf
			// (ParseFloat returns that value with ErrRange).
		}
		f = n
	default:
		return 0, false
	}
	return f / 1000, true
}

var mcNonAlnumRe = pyx.LazyRe(`[^A-Za-z0-9]`)

// mcActivity fills s.source/reason/status/idle from sessions/<pid>.json and
// returns whether the record is verified as this very process's.
func mcActivity(claudeDir string, s *mcSession, now float64) (verified bool) {
	s.source, s.reason, s.status, s.idle, s.hasIdle, s.tmux = "none", "", "", 0, false, false
	path := filepath.Join(claudeDir, "sessions", strconv.FormatUint(uint64(s.pid), 10)+".json")
	if !settings.SsStructExists(path) {
		s.reason = "missing"
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		s.reason = "unreadable"
		return false
	}
	if !utf8.Valid(raw) {
		s.reason = "unreadable" // read_text(encoding="utf-8") raises UnicodeDecodeError
		return false
	}
	// quality.ColTSLoads: a lone surrogate stays a str, a huge int is a ValueError.
	v, err := quality.ColTSLoads(pyx.SsDmnUniversalNewlines(string(raw)))
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("a session record nested deeper than this port reads")
	}
	record, isObj := v.(pyx.Dict)
	if err != nil || !isObj {
		s.reason = "unreadable"
		return false
	}
	recPID := pyx.DictGetOr(record, "pid", nil)
	// Compared as the number itself: (pid/1000)*1000 is not pid for every pid.
	pidMatches := keepwarm.DkModEq(recPID, int64(s.pid))
	if recPID != nil && !pidMatches {
		s.reason = "pid_mismatch"
		return false
	}
	started, hasStarted := mcMillis(pyx.DictGetOr(record, "startedAt", nil))
	lifetime := float64(s.elapsed)
	if hasStarted && math.Abs(now-lifetime-started) > mcStartTolerance {
		s.reason = "start_mismatch"
		return false
	}
	var stamps []float64
	for _, key := range []string{"statusUpdatedAt", "updatedAt"} {
		if ts, ok := mcMillis(pyx.DictGetOr(record, key, nil)); ok {
			stamps = append(stamps, ts)
		}
	}
	sid, _ := pyx.DictGetOr(record, "sessionId", nil).(string)
	cwd, _ := pyx.DictGetOr(record, "cwd", nil).(string)
	if sid != "" && cwd != "" {
		name := mcNonAlnumRe().ReplaceAllString(cwd, "-")
		if st, err := os.Stat(filepath.Join(claudeDir, "projects", name, sid+".jsonl")); err == nil {
			stamps = append(stamps, float64(st.ModTime().UnixNano())/1e9)
		}
	}
	if len(stamps) > 0 {
		last := stamps[0]
		for _, t := range stamps[1:] {
			last = max(last, t)
		}
		s.idle, s.hasIdle = int64(min(max(0, now-last), lifetime)), true
	}
	if status, _ := pyx.DictGetOr(record, "status", nil).(string); status == "busy" || status == "idle" {
		s.status = status
	}
	tmux, _ := pyx.DictGetOr(record, "tmux", nil).(string)
	s.tmux = tmux != ""
	s.source, s.reason = "record", "ok"
	return pidMatches && hasStarted
}

type mcHealth struct {
	installed       string
	Sessions        []mcSession
	automated       []string
	recommendations []string
}

func mcElapsedHuman(seconds int64) string {
	if seconds == 0 {
		return "unknown"
	}
	return analytics.McFormatElapsed(seconds)
}

func mcInstalledVersion(c *settings.SsCtx) string {
	bin, err := exec.LookPath("claude")
	if err != nil {
		bin = "claude"
		home, _ := platform.UserHome()
		for _, p := range []string{
			filepath.Join(home, ".local", "bin", "claude"),
			filepath.Join(home, ".claude", "local", "claude"),
			filepath.Join(c.Env.ClaudeDir, "local", "claude"),
			filepath.Join(home, ".bun", "bin", "claude"),
		} {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				bin = p
				break
			}
		}
	}
	out, ok := analytics.McHidden(10*time.Second, bin, "--version")
	if !ok {
		return ""
	}
	if f := pyx.SplitSpace(out); len(f) > 0 {
		return f[0]
	}
	return ""
}

func mcAutomatedTasks() []string {
	found, _ := analytics.McAutomatedTasksOK()
	return found
}

func mcFlagged(s mcSession, names ...string) bool {
	for _, f := range s.flags {
		if settings.ContainsStr(names, f) {
			return true
		}
	}
	return false
}

func McCollectHealth(c *settings.SsCtx) mcHealth {
	h := mcHealth{installed: mcInstalledVersion(c), Sessions: McSessions(true)}
	now := float64(time.Now().UnixNano()) / 1e9
	for i := range h.Sessions {
		s := &h.Sessions[i]
		mcActivity(c.Env.ClaudeDir, s, now)
		var flags []string
		switch {
		case s.source == "none":
			if s.elapsed > 172800 {
				flags = append(flags, "ZOMBIE")
			} else if s.elapsed > 86400 {
				flags = append(flags, "STALE")
			} else if s.elapsed == 0 {
				flags = append(flags, "UNKNOWN_AGE")
			}
		case s.status == "busy":
			flags = append(flags, "ACTIVE")
		case s.hasIdle && s.idle >= 172800:
			flags = append(flags, "ZOMBIE")
		case s.hasIdle && s.idle >= 86400:
			flags = append(flags, "STALE")
		}
		switch {
		case s.identity == "embedded_session":
			flags = append(flags, "DESKTOP")
		case s.identity == "unknown":
			flags = append(flags, "UNVERIFIED")
		case s.hasTerminal:
			flags = append(flags, "TERMINAL")
		default:
			flags = append(flags, "HEADLESS")
		}
		if s.tmux {
			flags = append(flags, "ORCHESTRATED")
		}
		s.flags = flags
	}
	h.automated = mcAutomatedTasks()
	stale, unknownAge := 0, 0
	for _, s := range h.Sessions {
		if !mcFlagged(s, "DESKTOP", "UNVERIFIED") && mcFlagged(s, "STALE", "ZOMBIE") {
			stale++
		}
		if mcFlagged(s, "UNKNOWN_AGE") {
			unknownAge++
		}
	}
	if stale > 0 {
		h.recommendations = append(h.recommendations, strconv.Itoa(stale)+" session"+analytics.McPlural(stale, "", "s")+
			" running 24+ hours. Check if still needed, long sessions accumulate context bloat.")
	}
	if unknownAge > 0 {
		h.recommendations = append(h.recommendations, strconv.Itoa(unknownAge)+" session"+analytics.McPlural(unknownAge, "", "s")+
			" missing start time (wmic and PowerShell Get-CimInstance both unavailable). "+
			"Install PowerShell 7+ (winget install Microsoft.PowerShell) or use Task "+
			"Manager to identify orphaned processes; STALE/ZOMBIE detection needs a "+
			"start-time source to work.")
	}
	if h.installed != "" {
		parts := strings.Split(h.installed, ".")
		parts = parts[:min(3, len(parts))]
		var v []int
		for _, p := range parts {
			n, err := strconv.Atoi(pyx.StripSpace(p))
			if err != nil {
				break
			}
			v = append(v, n)
		}
		if len(v) == len(parts) && analytics.McVersionBelow(v, []int{2, 1, 70}) {
			h.recommendations = append(h.recommendations,
				"Upgrade to Claude Code 2.1.70+ to fix skill listing re-injection on resume (~600 tokens/resume).")
		}
	}
	return h
}

// mcLastRestore is settings_backup.last_restore_line(facade, max_age_days=14).
func mcLastRestore(c *settings.SsCtx) string {
	raw, err := os.ReadFile(filepath.Join(settings.SsHealDir(c), "heal_log.jsonl"))
	if err != nil || !utf8.Valid(raw) {
		return "" // every exception is swallowed (UnicodeDecodeError included)
	}
	lines := strings.Split(pyx.StripSpace(pyx.SsDmnUniversalNewlines(string(raw))), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if pyx.StripSpace(lines[i]) == "" {
			continue
		}
		v, err := quality.ColTSLoads(lines[i])
		if err == pyx.ErrPyJSONUnsure {
			return "" // RecursionError: also swallowed
		}
		entry, isObj := v.(pyx.Dict)
		if err != nil || !isObj {
			return ""
		}
		if a, _ := pyx.DictGetOr(entry, "action", nil).(string); a != "restore" {
			continue
		}
		ts, _ := pyx.DictGetOr(entry, "timestamp", nil).(string)
		when, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", ts, time.Local)
		if err != nil || time.Since(when) > 14*24*time.Hour {
			return ""
		}
		line, _ := pyx.DictGetOr(entry, "notice", nil).(string)
		if line == "" {
			list, _ := pyx.DictGetOr(entry, "restored_keys", nil).([]any)
			var keys []string
			for _, k := range list {
				s, isStr := k.(string)
				if !isStr {
					return ""
				}
				keys = append(keys, s)
			}
			var ok bool
			if line, ok = settings.SsHHealRestoreNotice(keys, nil); !ok {
				return ""
			}
		}
		return line + " (" + when.Format("2006-01-02 15:04") + ")"
	}
	return ""
}

func mcHealLines(c *settings.SsCtx) []string {
	var lines []string
	if restored := mcLastRestore(c); restored != "" {
		lines = []string{"", "SETTINGS SELF-HEAL", "  " + restored}
	}
	data, ok := settings.SsReadSettingsChecked(c)
	if !ok {
		return lines
	}
	obj, _ := data.(pyx.Dict)
	hooks, isObj := pyx.DictGetOr(obj, "hooks", nil).(pyx.Dict)
	if !isObj {
		return lines
	}
	path := settings.SsSettingsPath(c)
	prov := settings.SsHHealNewProv(c, path)
	seenCtx := map[settings.SsHHealCtx]bool{}
	seen := map[[2]string]bool{}
	var found []string
	for _, ev := range hooks {
		groups, _ := ev.V.([]any)
		for _, g := range groups {
			group, isObj := g.(pyx.Dict)
			if !isObj {
				continue
			}
			list, _ := pyx.DictGetOr(group, "hooks", nil).([]any)
			for _, item := range list {
				hook, isObj := item.(pyx.Dict)
				if !isObj {
					continue
				}
				cmd, isStr := pyx.DictGetOr(hook, "command", nil).(string)
				if !isStr {
					continue
				}
				key, hasCtx := settings.SsHHealEntryContext(ev.K, group, hook)
				if (hasCtx && seenCtx[key]) || (!hasCtx && seen[[2]string{ev.K, cmd}]) {
					continue
				}
				if prov.VerdictEntry(ev.K, group, hook) != settings.SsHHealUnproven || !prov.Reportable(cmd) {
					continue
				}
				if hasCtx {
					seenCtx[key] = true
				} else {
					seen[[2]string{ev.K, cmd}] = true
				}
				found = append(found, "  - "+ev.K+" hook `"+settings.SsHHealEchoCommand(c, cmd, 110)+"` in "+path+
					" looks broken but was not written by Token Optimizer, so Token Optimizer left it alone. "+
					"Delete it there if you don't want it.")
			}
		}
	}
	if len(found) == 0 {
		return lines
	}
	return append(append(lines, "", "HOOKS LEFT ALONE ("+strconv.Itoa(len(found))+")"), found...)
}

// mcWithContext buffers a command's output; a branch the port cannot judge
// exits 75 with nothing printed.
func mcWithContext(fn func(c *settings.SsCtx, out *strings.Builder) int) (code int) {
	var out strings.Builder
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case pyx.Unsure:
				code = keepwarm.AvNoPort(b.Why)
			case keepwarm.McBroken:
				_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: "+b.Why+"\n")
				code = 1
			default:
				panic(r)
			}
			return
		}
		_, _ = io.WriteString(platform.TextStdout(os.Stdout), out.String())
	}()
	c, ok := keepwarm.DmCLIContext("")
	if !ok {
		if _, live := quality.PtQualityEnvLive(time.Now()); !live {
			return keepwarm.AvNoPort(keepwarm.McEnvWhy())
		}
		if _, sure := platform.SnapshotDir(); !sure {
			return keepwarm.AvNoPort("a snapshot directory that does not resolve")
		}
		return keepwarm.AvNoPort("no plugin root found")
	}
	return fn(c, &out)
}

func RunHealth(args []string) int {
	return mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		h := McCollectHealth(c)
		line := func(s string) { out.WriteString(s + "\n") }
		line("\nSESSION HEALTH CHECK")
		line(strings.Repeat("=", 55))
		installed := h.installed
		if installed == "" {
			installed = "unknown (could not run 'claude --version')"
		}
		line("\n  Installed version: " + installed)
		if len(h.Sessions) == 0 {
			line("\n  No running Claude Code CLI sessions found.")
		} else {
			line("\nRUNNING SESSIONS (" + strconv.Itoa(len(h.Sessions)) + ")")
			for _, s := range h.Sessions {
				line("  PID " + McPadRight(strconv.FormatUint(uint64(s.pid), 10), 7) + " Started: " + s.started +
					"  (" + mcElapsedHuman(s.elapsed) + " ago)")
				flags := ""
				if len(s.flags) > 0 {
					flags = "  " + strings.Join(s.flags, "  ")
				}
				line("             Version: unknown" + flags)
			}
			if len(h.recommendations) > 0 {
				line("\nRECOMMENDATIONS")
				for _, r := range h.recommendations {
					line("  - " + r)
				}
			}
		}
		if len(h.automated) > 0 {
			line("\nAUTOMATED PROCESSES")
			for _, p := range h.automated {
				line("  " + p)
			}
		}
		for _, l := range mcHealLines(c) {
			line(l)
		}
		line("")
		return 0
	})
}

// mcAncestors is _windows_ancestor_pids: ok=false when this process cannot be
// proven to be outside a candidate's conversation.
func mcAncestors(pid uint32) (map[uint32]bool, bool) {
	list, err := platform.Snapshot()
	if err != nil {
		return nil, false
	}
	names := analytics.McProcessNames(list)
	if _, has := names[pid]; !has {
		return nil, false
	}
	out := map[uint32]bool{}
	cur, last := pid, pid
	for range 64 {
		entry, ok := names[cur]
		if !ok {
			top, ok := names[last]
			return out, ok && mcAncestryRoots[top.Name]
		}
		if entry.Ppid == 0 || out[entry.Ppid] {
			break
		}
		out[entry.Ppid] = true
		last, cur = cur, entry.Ppid
	}
	return out, true
}

// mcTerminate is os.kill(pid, SIGTERM) on Windows.
func mcTerminate(pid uint32) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, uint32(syscall.SIGTERM))
}

func RunKillStale(args []string) int {
	hours, hrs := int64(12), "12"
	for i, a := range args {
		if a == "--hours" && i+1 < len(args) {
			n, valid, sure := pyx.IntStr(args[i+1]) // int(): whitespace, "_" separators
			if !sure && !pyx.PtQASCII(pyx.StripSpace(args[i+1])) {
				return keepwarm.AvNoPort("an --hours value with non-ASCII characters (int() reads Unicode digits)")
			}
			if !valid {
				continue
			}
			if sure {
				hours, hrs = n, strconv.FormatInt(n, 10)
				continue
			}
			// Beyond int64: Python keeps the exact int. Compare with the
			// nearest int64 (as huge as Python's), print the exact digits.
			b, _ := new(big.Int).SetString(strings.ReplaceAll(pyx.StripSpace(args[i+1]), "_", ""), 10)
			hours, hrs = math.MaxInt64, b.String()
			if b.Sign() < 0 {
				hours = math.MinInt64
			}
		}
	}
	dry := settings.ContainsStr(args, "--dry-run")
	// Not buffered through mcWithContext past the collection: after the first
	// termination there is nothing to hand off.
	var h mcHealth
	var claudeDir string
	if code := mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		if hours < 1 {
			out.WriteString("[Error] --hours must be >= 1\n")
			return 1
		}
		h, claudeDir = McCollectHealth(c), c.Env.ClaudeDir
		return 0
	}); code != 0 {
		return code
	}
	w := platform.TextStdout(os.Stdout)
	line := func(s string) { _, _ = io.WriteString(w, s+"\n") }

	// Capped: an overflow would turn "never" into "every session is stale".
	threshold := min(hours, math.MaxInt64/3600) * 3600
	past := func(s mcSession) bool {
		if s.source != "none" {
			return s.hasIdle && s.idle > threshold
		}
		return s.elapsed > threshold
	}
	me, parent := uint32(os.Getpid()), uint32(os.Getppid())
	ancestors, known := mcAncestors(me)
	protected := 0
	var stale []mcSession
	for _, s := range h.Sessions {
		if !past(s) {
			continue
		}
		if s.identity != "terminal_cli" {
			protected++
			continue
		}
		if s.status != "busy" && s.pid != me && s.pid != parent && !ancestors[s.pid] {
			stale = append(stale, s)
		}
	}
	if protected > 0 {
		line("\n  Skipping " + strconv.Itoa(protected) + " long-running session" + analytics.McPlural(protected, "", "s") +
			" hosted by the Claude desktop app, an IDE or the SDK, or whose identity could not be verified.")
		line("  Process age alone is not evidence that these are abandoned; they are never auto-terminated.")
	}
	if len(stale) == 0 {
		if protected > 0 {
			line("\n  No terminable stale sessions found (threshold: " + hrs + "h).")
			return 0
		}
		line("\n  No stale sessions found (threshold: " + hrs + "h).")
		n := len(h.Sessions)
		line("  " + strconv.Itoa(n) + " active session" + analytics.McPlural(n, "", "s") + ", all within threshold.")
		return 0
	}
	n := len(stale)
	line("\n  Found " + strconv.Itoa(n) + " stale session" + analytics.McPlural(n, "", "s") + " (idle >" + hrs + "h):\n")
	for _, s := range stale {
		human := mcElapsedHuman(s.elapsed)
		if pad := 10 - len(human); pad > 0 {
			human = strings.Repeat(" ", pad) + human
		}
		idle := ""
		if s.hasIdle {
			idle = "  idle " + analytics.McFormatElapsed(s.idle)
		}
		line("    PID " + McPadRight(strconv.FormatUint(uint64(s.pid), 10), 7) + "  " + human + idle +
			"  v" + McPadRight("?", 10) + "  " + strings.Join(s.flags, " "))
	}
	if dry {
		line("\n  Dry run. Would kill " + strconv.Itoa(n) + " process" + analytics.McPlural(n, "", "es") + ".")
		line("  Run without --dry-run to terminate them.\n")
		return 0
	}
	if !known {
		line("\n  Could not read this process's ancestry, so a candidate cannot be ruled out as the")
		line("  conversation this command is running inside of. Nothing was terminated.\n")
		return 0
	}
	killed := 0
	for _, s := range stale {
		pid := strconv.FormatUint(uint64(s.pid), 10)
		same := false
		if s.started != "unknown" {
			for _, now := range McSessions(false) {
				if now.pid == s.pid {
					same = now.identity == "terminal_cli" && now.started == s.started
				}
			}
		}
		if !same {
			line("    PID " + pid + " skipped: identity changed or could not be re-verified.")
			continue
		}
		if mcBusyNow(claudeDir, s, threshold) {
			line("    PID " + pid + " skipped: the session is busy now.")
			continue
		}
		err := mcTerminate(s.pid)
		switch {
		case err == nil:
			killed++
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			line("    PID " + pid + " permission denied (owned by another user).")
		default:
			line("    PID " + pid + " could not be signalled (it may have just exited): " + err.Error())
		}
	}
	line("\n  Terminated " + strconv.Itoa(killed) + " stale session" + analytics.McPlural(killed, "", "s") + ".")
	if killed > 0 {
		line("  These were Claude Code processes idle >" + hrs + "h.")
		line("  Only sessions older than the threshold were targeted. The Windows process list")
		line("  does not record the owning account, so from an elevated shell this can include")
		line("  other accounts' sessions.\n")
	}
	return 0
}

// mcBusyNow re-reads the session record right before the kill and fails closed.
func mcBusyNow(claudeDir string, s mcSession, threshold int64) (busy bool) {
	defer func() {
		if r := recover(); r != nil {
			busy = true
		}
	}()
	fresh := s
	verified := mcActivity(claudeDir, &fresh, float64(time.Now().UnixNano())/1e9)
	if fresh.source == "none" {
		return !(fresh.reason == "missing" && s.source == "none" && s.reason == "missing")
	}
	return !verified || fresh.status != "idle" || !fresh.hasIdle || fresh.idle <= threshold
}
