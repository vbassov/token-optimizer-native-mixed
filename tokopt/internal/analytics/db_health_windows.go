//go:build windows

package analytics

// db_health_windows.go: the session-health card (unit "health"). Mirrors the
// Windows branch of skills/token-optimizer/scripts/_measure/daemon.py
// _collect_health_data, with _resolve_runtime_bin, _collect_windows_claude_sessions
// (as measure.py binds it: process_name "claude", creation_fallback True),
// _windows_process_creation, _parse_wmi_datetime, _parse_iso_process_datetime,
// _local_start_label, _format_elapsed, session_activity.activity and
// dashboard._measure_cli / runtime_env._windows_hints. The POSIX branches
// (_collect_posix_claude_sessions, _find_session_version_for_pid, launchctl)
// are out of the fork's scope.
//
// The process table, identity classification and schtasks reader are the
// `tokopt health` port's (mc_health_windows.go); this unit adds the injected
// clock (Python's datetime.now / time.time are the build's frozen clock) and
// the full session dicts the dashboard embeds. TOKEN_OPTIMIZER_NO_PROC_SCAN is
// not read by any of these Python functions, so it is not read here either.
//
// On Windows every session's version is None, so _semver_key, the
// detected-version fallback and OUTDATED never change the result; identity is
// never "orphan_cli", so ORPHAN and its recommendation never apply.

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "health", Keys: []string{"health"}, Build: dbHealthBuild})
}

func dbHealthBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_health_plugin_root_unknown") // _measure_cli resolves measure.__file__
	}
	return pyx.JsonObj{{K: "health", V: dbHealthCollect(c)}}, nil
}

type dbHealthSession struct {
	pid       uint32
	image     string // Get-Process ProcessName (no extension)
	started   string
	elapsed   int64
	sessionID int64 // -1: unreadable
	identity  string
}

func dbHealthCollect(c *dbcore.DbCtx) pyx.JsonObj {
	installed, hasInstalled := dbHealthInstalledVersion(c)
	sessions := dbHealthSessions(c)
	now := dbcore.DbEpoch(c.Now())

	running := make([]any, 0, len(sessions))
	var allFlags [][]string
	for _, s := range sessions {
		act, source, status, idle, hasIdle, tmux := dbHealthActivity(c, s.pid, s.elapsed, now)
		var flags []string
		switch {
		case source == "none":
			switch {
			case s.elapsed > 172800:
				flags = append(flags, "ZOMBIE")
			case s.elapsed > 86400:
				flags = append(flags, "STALE")
			case s.elapsed == 0:
				flags = append(flags, "UNKNOWN_AGE")
			}
		case status == "busy":
			flags = append(flags, "ACTIVE")
		case hasIdle && idle >= 172800:
			flags = append(flags, "ZOMBIE")
		case hasIdle && idle >= 86400:
			flags = append(flags, "STALE")
		}
		hasTerminal := s.sessionID != 0
		switch {
		case s.identity == "embedded_session":
			flags = append(flags, "DESKTOP")
		case s.identity == "unknown":
			flags = append(flags, "UNVERIFIED")
		case hasTerminal:
			flags = append(flags, "TERMINAL")
		default:
			flags = append(flags, "HEADLESS")
		}
		if tmux {
			flags = append(flags, "ORCHESTRATED")
		}
		allFlags = append(allFlags, flags)

		elapsedHuman := "unknown"
		if s.elapsed != 0 {
			elapsedHuman = McFormatElapsed(s.elapsed)
		}
		command := s.image
		if !strings.HasSuffix(strings.ToLower(s.image), ".exe") {
			command += ".exe"
		}
		var tty any
		if hasTerminal && s.sessionID > 0 {
			tty = "session-" + strconv.FormatInt(s.sessionID, 10)
		}
		var idleSeconds, idleHuman any
		if hasIdle {
			idleSeconds, idleHuman = idle, McFormatElapsed(idle)
		}
		flagList := make([]any, len(flags))
		for i, f := range flags {
			flagList[i] = f
		}
		running = append(running, pyx.JsonObj{
			{K: "pid", V: int64(s.pid)},
			{K: "started", V: s.started},
			{K: "elapsed_seconds", V: s.elapsed},
			{K: "elapsed_human", V: elapsedHuman},
			{K: "command", V: command},
			{K: "has_terminal", V: hasTerminal},
			{K: "tty", V: tty},
			{K: "identity", V: s.identity},
			{K: "version", V: nil},
			{K: "activity", V: act},
			{K: "idle_seconds", V: idleSeconds},
			{K: "idle_human", V: idleHuman},
			{K: "flags", V: flagList},
		})
	}

	automated := []any{}
	for _, name := range dbHealthAutomatedTasks(c, time.Now()) {
		automated = append(automated, name)
	}

	has := func(flags []string, names ...string) bool {
		for _, f := range flags {
			if settings.ContainsStr(names, f) {
				return true
			}
		}
		return false
	}
	stale, unknownAge := 0, 0
	for _, flags := range allFlags {
		if !has(flags, "DESKTOP", "UNVERIFIED", "ORPHAN") && has(flags, "STALE", "ZOMBIE") {
			stale++
		}
		if has(flags, "UNKNOWN_AGE") {
			unknownAge++
		}
	}
	recommendations := []any{}
	if stale > 0 {
		recommendations = append(recommendations, strconv.Itoa(stale)+" session"+McPlural(stale, "", "s")+
			" running 24+ hours. Check if still needed, long sessions accumulate context bloat.")
	}
	if unknownAge > 0 {
		recommendations = append(recommendations, strconv.Itoa(unknownAge)+" session"+McPlural(unknownAge, "", "s")+
			" missing start time (wmic and PowerShell Get-CimInstance both unavailable). "+
			"Install PowerShell 7+ (winget install Microsoft.PowerShell) or use Task "+
			"Manager to identify orphaned processes; STALE/ZOMBIE detection needs a "+
			"start-time source to work.")
	}
	var installedV any
	if hasInstalled {
		installedV = installed
		if dbHealthBelow2170(installed) {
			recommendations = append(recommendations,
				"Upgrade to Claude Code 2.1.70+ to fix skill listing re-injection on resume (~600 tokens/resume).")
		}
	}

	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	return pyx.JsonObj{
		{K: "installed_version", V: installedV},
		{K: "running_sessions", V: running},
		{K: "automated", V: automated},
		{K: "recommendations", V: recommendations},
		{K: "cli", V: ledger.SsDmnMeasureCLI(sc)},
		{K: "cli_windows", V: true},
	}
}

// dbHealthBelow2170 is `tuple(int(x) for x in v.split(".")[:3]) < (2, 1, 70)`
// under `except (ValueError, TypeError): pass`.
func dbHealthBelow2170(v string) bool {
	parts := strings.Split(v, ".")
	parts = parts[:min(3, len(parts))]
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, valid, sure := pyx.IntStr(p)
		if !sure {
			pyx.PtQFail("db_health_version_part")
		}
		if !valid {
			return false
		}
		if n > math.MaxInt32 || n < math.MinInt32 {
			pyx.PtQFail("db_health_version_part_range")
		}
		nums = append(nums, int(n))
	}
	return McVersionBelow(nums, []int{2, 1, 70})
}

// ---- installed version -----------------------------------------------------------

// dbHealthRuntimeBin is _resolve_runtime_bin("claude").
func dbHealthRuntimeBin(c *dbcore.DbCtx) string {
	if p, err := exec.LookPath("claude"); err == nil || (errors.Is(err, exec.ErrDot) && p != "") {
		return p // shutil.which also searches the current directory on Windows
	}
	home := c.Home
	candidates := []string{
		filepath.Join(home, ".local", "bin", "claude"),
		filepath.Join(home, ".claude", "local", "claude"),
		`\opt\homebrew\bin\claude`, // Path("/opt/homebrew/bin"): the current drive's root
		`\usr\local\bin\claude`,
		filepath.Join(home, ".bun", "bin", "claude"),
	}
	local := filepath.Join(c.ClaudeDir, "local", "claude")
	known := false
	for _, p := range candidates {
		if strings.EqualFold(filepath.Clean(p), filepath.Clean(local)) { // WindowsPath equality ignores case
			known = true
		}
	}
	if !known {
		candidates = append(candidates[:2], append([]string{local}, candidates[2:]...)...)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() { // is_file() and os.access(X_OK)
			return p
		}
	}
	return "claude"
}

// dbHealthInstalledVersion is the `claude --version` probe: stdout's first
// word on exit 0, else None.
func dbHealthInstalledVersion(c *dbcore.DbCtx) (string, bool) {
	out, ok := McHidden(10*time.Second, dbHealthRuntimeBin(c), "--version")
	if !ok {
		return "", false
	}
	for _, r := range out {
		if r >= utf8.RuneSelf {
			pyx.PtQFail("db_health_version_output_not_ascii") // text=True decodes with the ANSI code page
		}
	}
	f := pyx.SplitSpace(out)
	if len(f) == 0 {
		return "", false
	}
	return f[0], true
}

// ---- the process inventory ---------------------------------------------------------

// dbHealthStartLabel is _local_start_label for an aware time: astimezone() to local.
func dbHealthStartLabel(c *dbcore.DbCtx, t time.Time) string {
	return t.In(c.Loc).Format("Mon Jan 02 15:04:05 2006")
}

// dbHealthElapsed is max(0, int((now - started).total_seconds())) with the
// build's clock (microsecond datetimes, truncated toward zero).
func dbHealthElapsed(c *dbcore.DbCtx, started time.Time) int64 {
	d := c.Now().Truncate(time.Microsecond).Sub(started.Truncate(time.Microsecond))
	return max(0, int64(d/time.Second))
}

// dbHealthSessions is _collect_windows_claude_sessions("claude", True).
func dbHealthSessions(c *dbcore.DbCtx) []dbHealthSession {
	list, err := platform.Snapshot()
	if err != nil {
		return nil // the PowerShell listing failed: no sessions
	}
	cim := map[uint32]*McDetail{}
	start := map[uint32]string{}
	electron := map[uint32]bool{}
	var claude []platform.Proc
	for _, p := range list {
		if !strings.HasPrefix(strings.ToLower(p.Name), "claude") {
			continue
		}
		claude = append(claude, p)
		d := &McDetail{Ppid: p.Ppid}
		if h, ok := platform.OpenLimited(p.Pid); ok {
			d.Path, d.Cmdline = pyx.StripSpace(platform.ImagePath(h)), pyx.StripSpace(platform.CommandLine(h))
			start[p.Pid] = platform.StartTimeUTC(h)
			_ = syscall.CloseHandle(h)
		}
		cim[p.Pid] = d
		if d.Ppid != 0 && McHasTypeArg(McOptionArgs(d.Cmdline)) {
			electron[d.Ppid] = true
		}
	}
	var names map[uint32]McName
	if len(cim) > 0 {
		names = McProcessNames(list)
	}
	// Get-Process order: by name without extension, then id.
	sort.SliceStable(claude, func(i, j int) bool {
		a, b := strings.ToLower(platform.Stem(claude[i].Name)), strings.ToLower(platform.Stem(claude[j].Name))
		if a != b {
			return a < b
		}
		return claude[i].Pid < claude[j].Pid
	})
	var out []dbHealthSession
	for _, p := range claude {
		image := platform.Stem(p.Name)
		lower := strings.ToLower(image)
		if lower != "claude" && lower != "claude.exe" && !strings.HasPrefix(lower, "claude.") && !strings.HasPrefix(lower, "claude-") {
			continue
		}
		if p.Pid == 0 {
			continue
		}
		identity := McClassify(image, p.Pid, cim[p.Pid], electron, names)
		// Get-Process StartTime and CIM CreationDate come from one handle here:
		// they agree whenever the start time is readable.
		if identity == "terminal_cli" && start[p.Pid] == "" {
			identity = "unknown"
		}
		if identity == "helper" || identity == "desktop_app" {
			continue
		}
		s := dbHealthSession{pid: p.Pid, image: image, started: "unknown", sessionID: -1, identity: identity}
		if t, err := time.Parse(time.RFC3339, start[p.Pid]); err == nil {
			s.started, s.elapsed = dbHealthStartLabel(c, t), dbHealthElapsed(c, t)
		} else if label, elapsed, ok := dbHealthCreation(c, p.Pid); ok {
			s.started, s.elapsed = label, elapsed
		}
		if sid, ok := platform.SessionID(p.Pid); ok {
			s.sessionID = int64(sid)
		}
		out = append(out, s)
	}
	return out
}

var dbHealthPSCreationRe = pyx.LazyRe(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})?$`)

// dbHealthCreation is _windows_process_creation(pid): wmic, then PowerShell.
func dbHealthCreation(c *dbcore.DbCtx, pid uint32) (string, int64, bool) {
	id := strconv.FormatUint(uint64(pid), 10)
	if out, ok := McHidden(10*time.Second, "wmic", "process", "where", "ProcessId="+id, "get", "CreationDate", "/format:list"); ok {
		for _, line := range pyx.SplitLines(out) {
			v, found := strings.CutPrefix(pyx.StripSpace(line), "CreationDate=")
			if !found {
				continue
			}
			if label, elapsed, ok := dbHealthWMI(c, v); ok {
				return label, elapsed, true
			}
		}
	}
	out, ok := McHidden(10*time.Second, "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command",
		"(Get-CimInstance Win32_Process -Filter 'ProcessId="+id+"').CreationDate | ForEach-Object { $_.ToString('o') }")
	if !ok || pyx.StripSpace(out) == "" {
		return "", 0, false
	}
	m := dbHealthPSCreationRe().FindStringSubmatch(pyx.StripSpace(out))
	if m == nil {
		return "", 0, false
	}
	frac := m[2]
	if frac != "" {
		frac = "." + (frac + "000000")[:6] // _normalize_ps_iso keeps microseconds
	}
	if m[3] == "" {
		t, err := time.ParseInLocation("2006-01-02T15:04:05.999999", m[1]+frac, c.Loc)
		if err != nil {
			return "", 0, false
		}
		// naive: formatted as is, elapsed against the naive local now
		return t.Format("Mon Jan 02 15:04:05 2006"), dbHealthElapsed(c, t), true
	}
	zone := m[3]
	if zone == "Z" {
		zone = "+00:00"
	}
	t, err := time.Parse("2006-01-02T15:04:05.999999Z07:00", m[1]+frac+zone)
	if err != nil {
		return "", 0, false
	}
	return dbHealthStartLabel(c, t), dbHealthElapsed(c, t), true
}

// dbHealthWMI is _parse_wmi_datetime: YYYYMMDDHHMMSS.ffffff<sign><MMM>.
func dbHealthWMI(c *dbcore.DbCtx, v string) (string, int64, bool) {
	if len(v) < 14 {
		return "", 0, false
	}
	for i := 0; i < 14; i++ {
		if v[i] < '0' || v[i] > '9' {
			return "", 0, false
		}
	}
	loc, aware := c.Loc, false
	if len(v) >= 25 && (v[21] == '+' || v[21] == '-') {
		if n, valid, sure := pyx.IntStr(v[22:25]); sure && valid {
			if v[21] == '-' {
				n = -n
			}
			loc, aware = time.FixedZone("", int(n)*60), true
		} else if !sure {
			pyx.PtQFail("db_health_wmi_offset")
		}
	}
	t, err := time.ParseInLocation("20060102150405", v[:14], loc)
	if err != nil {
		return "", 0, false
	}
	if !aware {
		return t.Format("Mon Jan 02 15:04:05 2006"), dbHealthElapsed(c, t), true
	}
	return dbHealthStartLabel(c, t), dbHealthElapsed(c, t), true
}

// ---- session_activity.activity ---------------------------------------------------

var dbHealthNonAlnumRe = pyx.LazyRe(`[^A-Za-z0-9]`)

// dbHealthMs is session_activity._ms: epoch milliseconds to seconds, or ok=false (None).
func dbHealthMs(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case json.Number:
		n, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			if pyx.NumberIsInt(x) {
				return 0, false // float(int) OverflowError
			}
			pyx.PtQFail("db_health_activity_number")
		}
		f = n
	case float64: // NaN / Infinity
		f = x
	default:
		return 0, false // bool, str, None, containers
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		pyx.PtQFail("db_health_activity_non_finite")
	}
	return f / 1000.0, true
}

// dbHealthPidIs is `value == pid` for a JSON value.
func dbHealthPidIs(v any, pid uint32) bool {
	switch x := v.(type) {
	case bool:
		return (x && pid == 1) || (!x && pid == 0)
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return false
		}
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			return err == nil && n == int64(pid)
		}
		return f == float64(pid)
	case float64:
		return x == float64(pid)
	}
	return false
}

// dbHealthActivity is session_activity.activity(pid, now, elapsed_seconds=elapsed)
// as the dashboard reads it: the dict and the fields the flags use.
func dbHealthActivity(c *dbcore.DbCtx, pid uint32, elapsed int64, now float64) (act pyx.JsonObj, source, status string, idle int64, hasIdle, tmux bool) {
	none := func(reason string) (pyx.JsonObj, string, string, int64, bool, bool) {
		return pyx.JsonObj{{K: "status", V: nil}, {K: "last_active_ts", V: nil}, {K: "idle_seconds", V: nil}, {K: "tmux", V: nil},
			{K: "source", V: "none"}, {K: "reason", V: reason}, {K: "verified", V: false}}, "none", "", 0, false, false
	}
	base := c.ClaudeDir
	path := filepath.Join(base, "sessions", strconv.FormatUint(uint64(pid), 10)+".json")
	if !quality.PtQExists(path) {
		return none("missing")
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return none("unreadable")
	}
	v, err := pyx.JsonLoads(pyx.SsDmnUniversalNewlines(string(raw)))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_health_activity_json")
	}
	record, isObj := v.(pyx.JsonObj)
	if err != nil || !isObj {
		return none("unreadable")
	}
	recPID, hasPID := pyx.JsonObjGet(record, "pid")
	if hasPID && recPID != nil && !dbHealthPidIs(recPID, pid) {
		return none("pid_mismatch")
	}
	started, hasStarted := dbHealthMs(pyx.PtQGet(record, "startedAt", nil))
	lifetime := float64(elapsed)
	if hasStarted && math.Abs((now-lifetime)-started) > 10 {
		return none("start_mismatch")
	}
	verified := hasPID && dbHealthPidIs(recPID, pid) && hasStarted

	var stamps []float64
	for _, key := range []string{"statusUpdatedAt", "updatedAt"} {
		if ts, ok := dbHealthMs(pyx.PtQGet(record, key, nil)); ok {
			stamps = append(stamps, ts)
		}
	}
	sid, _ := pyx.PtQGet(record, "sessionId", nil).(string)
	cwd, _ := pyx.PtQGet(record, "cwd", nil).(string)
	if sid != "" && cwd != "" {
		if strings.ContainsRune(sid, 0) || strings.ContainsRune(cwd, 0) {
			pyx.PtQFail("db_health_activity_nul_path") // stat raises ValueError, not OSError
		}
		p := filepath.Join(base, "projects", dbHealthNonAlnumRe().ReplaceAllString(cwd, "-"), sid+".jsonl")
		if st, err := os.Stat(p); err == nil {
			stamps = append(stamps, keepwarm.ColStatMtime(st))
		}
	}
	var lastActive, idleV any
	if len(stamps) > 0 {
		last := stamps[0]
		for _, t := range stamps[1:] {
			last = max(last, t)
		}
		lastActive = last
		idleF := math.Min(math.Max(0, now-last), lifetime)
		idle, hasIdle = int64(idleF), true
		idleV = idle
	}
	var statusV, tmuxV any
	if s, _ := pyx.PtQGet(record, "status", nil).(string); s == "busy" || s == "idle" {
		status, statusV = s, s
	}
	if t, _ := pyx.PtQGet(record, "tmux", nil).(string); t != "" {
		tmux, tmuxV = true, t
	}
	return pyx.JsonObj{{K: "status", V: statusV}, {K: "last_active_ts", V: lastActive}, {K: "idle_seconds", V: idleV}, {K: "tmux", V: tmuxV},
		{K: "source", V: "record"}, {K: "reason", V: "ok"}, {K: "verified", V: verified}}, "record", status, idle, hasIdle, tmux
}

// dbHealthTasksTTL is how long the dashboard reuses the scheduled-task list:
// `schtasks /Query` takes 1-9 s, and the list changes only when the user (or
// the daemon setup) adds or removes a task.
const (
	dbHealthTasksTTL  = time.Hour
	dbHealthTasksFile = "health-schtasks.json"
)

type dbHealthTasksCache struct {
	At    int64    `json:"at"` // unix seconds
	Tasks []string `json:"tasks"`
}

// dbHealthAutomatedTasks is mcAutomatedTasks through a cache in the snapshot
// dir, reused for dbHealthTasksTTL. A failed query is not cached.
func dbHealthAutomatedTasks(c *dbcore.DbCtx, now time.Time) []string {
	path := ""
	if c.SnapshotDir != "" {
		path = filepath.Join(c.SnapshotDir, dbHealthTasksFile)
		if b, err := os.ReadFile(path); err == nil {
			var cached dbHealthTasksCache
			if json.Unmarshal(b, &cached) == nil {
				if age := now.Unix() - cached.At; age >= 0 && age < int64(dbHealthTasksTTL/time.Second) {
					return cached.Tasks
				}
			}
		}
	}
	tasks, ok := McAutomatedTasksOK()
	if ok && path != "" {
		if b, err := json.Marshal(dbHealthTasksCache{At: now.Unix(), Tasks: tasks}); err == nil {
			_ = platform.WriteFileAtomic(path, b, 0o600)
		}
	}
	return tasks
}

// DbHealthTasksForget drops the cached task list in snap: tokopt's own
// schtasks /Create and /Delete call it, so the dashboard sees the change now,
// not up to dbHealthTasksTTL later.
func DbHealthTasksForget(snap string) {
	if snap != "" {
		_ = os.Remove(filepath.Join(snap, dbHealthTasksFile))
	}
}
