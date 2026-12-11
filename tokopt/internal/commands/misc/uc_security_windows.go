//go:build windows

package cmdmisc

// uc_security_windows.go: `tokopt security-report [--json]`,
// quality_archive._security_report. A custom pattern file Python cannot load is
// reported as inactive with Python's generic text; a state this port cannot
// reproduce hands off.

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunSecurityReport(args []string) int {
	return ucRun(func(c *settings.SsCtx) int { ucSecurityReport(c, settings.ContainsStr(args, "--json")); return 0 })
}

// ucCustomRedaction is custom_patterns_status(), the status file included.
func ucCustomRedaction() pyx.JsonObj {
	labels, errs := []any{}, []any{}
	var failure, source, sha any
	var count, rejected, duplicates int64
	st, why := redact.RdCustomLoad()
	switch why {
	case "":
		if !redact.WriteRedactStatus(time.Now()) {
			pyx.PtQFail("redaction status")
		}
		for _, p := range st.Patterns {
			labels = append(labels, p.Label)
		}
		for _, e := range st.Errors {
			errs = append(errs, e)
		}
		source, count = st.Source, int64(len(st.Patterns))
		rejected, duplicates = int64(st.Rejected), int64(st.Duplicates)
		if st.Sha != "" {
			sha = st.Sha
		}
	case redact.RdWhyCustomFailed:
		failure = "pattern file failed to load"
		if home, w := redact.RdClaudeHome(); w == "" {
			if path, _, w := redact.RdCustomPath(home); w == "" {
				source = path
			}
		}
	default:
		failure, _ = redact.RdCustomProblem()
	}
	return pyx.JsonObj{{K: "active", V: why == ""}, {K: "failure", V: failure}, {K: "count", V: count}, {K: "labels", V: labels},
		{K: "source", V: source}, {K: "sha256", V: sha}, {K: "errors", V: errs}, {K: "rejected", V: rejected},
		{K: "duplicates_skipped", V: duplicates}}
}

// ucStat is path.stat() for a path that exists and is not a link.
func ucStat(path string) (os.FileInfo, bool) {
	l, err := os.Lstat(path)
	if err != nil || l.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	return l, true
}

func ucPerms(st os.FileInfo) string {
	s := "00" + strconv.FormatInt(int64(st.Mode().Perm()), 8)
	return s[len(s)-3:]
}

func ucDirInfo(path string) pyx.JsonObj {
	st, ok := ucStat(path)
	if !ok {
		return pyx.JsonObj{{K: "exists", V: false}, {K: "size_bytes", V: int64(0)}, {K: "permissions", V: nil}}
	}
	var size int64
	_ = filepath.WalkDir(path, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if f, err := os.Stat(p); err == nil && f.Mode().IsRegular() {
				size += f.Size()
			}
		}
		return nil
	})
	return pyx.JsonObj{{K: "exists", V: true}, {K: "size_bytes", V: size}, {K: "permissions", V: ucPerms(st)}}
}

func ucFileInfo(path string) pyx.JsonObj {
	st, ok := ucStat(path)
	if !ok {
		return pyx.JsonObj{{K: "exists", V: false}, {K: "size_bytes", V: int64(0)}, {K: "permissions", V: nil}, {K: "mtime", V: nil}}
	}
	return pyx.JsonObj{{K: "exists", V: true}, {K: "size_bytes", V: st.Size()}, {K: "permissions", V: ucPerms(st)},
		{K: "mtime", V: pyx.PtPyNowISO(st.ModTime().Local())}}
}

func ucSecurityReport(c *settings.SsCtx, asJSON bool) {
	custom := ucCustomRedaction()
	labels := make([]any, len(redact.RdBuiltins))
	for i, p := range redact.RdBuiltins {
		labels[i] = p.Label
	}
	state := filepath.Join(c.Env.ClaudeDir, "token-optimizer")
	tokenPath := filepath.Join(c.Snap, sessionstart.SsDmn2TokenName)
	logDir := filepath.Join(c.Snap, "logs")
	stores := pyx.JsonObj{
		{K: "trends_db", V: ucFileInfo(filepath.Join(c.Snap, "trends.db"))},
		{K: "session_store_dir", V: ucDirInfo(filepath.Join(c.Snap, "session-store"))},
		{K: "tool_archive_dir", V: ucDirInfo(filepath.Join(c.Snap, "tool-archive"))},
		{K: "checkpoint_dir", V: ucDirInfo(filepath.Join(state, "checkpoints"))},
		{K: "quality_cache_dir", V: ucDirInfo(state)},
		{K: "dashboard_html", V: ucFileInfo(filepath.Join(c.Snap, "dashboard.html"))},
		{K: "daemon_token", V: ucFileInfo(tokenPath)},
		{K: "daemon_logs", V: ucDirInfo(logDir)},
		{K: "config", V: ucFileInfo(quality.ConfigPath(c.Env))},
		{K: "checkpoint_events", V: ucFileInfo(filepath.Join(state, "checkpoint-events.jsonl"))},
	}
	consent := c.ReadConfigFlag("enterprise_consent_shown", false)
	welcome := c.ReadConfigFlag("v5_welcome_shown", false)

	var hookCount int
	var hookSource any
	if root := os.Getenv("CLAUDE_PLUGIN_ROOT"); root != "" {
		path := filepath.Join(root, "hooks", "hooks.json")
		hookSource = MtPathStr(path)
		if f := platform.PtQReadJSON(path, false); f.State == platform.JsonFileOK {
			switch v := f.V.(type) {
			case pyx.JsonObj:
				hookCount = len(v)
			case []any:
				hookCount = len(v)
			}
		}
	}

	period := pyx.PtQGet(quality.ReadSettingsJSON(c.Env), "cleanupPeriodDays", nil)

	var pid any
	running := false
	if raw, err := os.ReadFile(filepath.Join(logDir, "daemon.pid")); err == nil {
		if n, ok := platform.PyParseIntStr(pyx.StripSpace(string(raw))); ok {
			pid, running = n, n > 0 && sessionstart.SsDmn2WinPidRunning(n)
		}
	}
	bind := sessionstart.SsDmn2ReadStateFile(filepath.Join(c.Snap, sessionstart.SsDmn2HostName))
	if bind == "" {
		bind = "127.0.0.1"
	}
	token := ucFileInfo(tokenPath)
	tokenExists := quality.PtQExists(tokenPath)
	version := sessionstart.SsDmnVersion(c)
	generated := pyx.PtPyNowISO(time.Now())

	unlimited := func(days int64, none string) any {
		if days > 0 {
			return days
		}
		return none
	}
	retention := pyx.JsonObj{
		{K: "checkpoint_days", V: quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS", 7)},
		{K: "checkpoint_max", V: quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_MAX", 400)},
		{K: "quality_cache_days", V: unlimited(quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS", 7), "unlimited")},
		{K: "archive_hours", V: quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", 24)},
		{K: "trends_days", V: unlimited(quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS", 0), "unlimited")},
		{K: "session_store_hours", V: store.PtStoreRetentionHours()},
		{K: "checkpoint_event_max", V: quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX", 1000)},
	}

	if asJSON {
		c.Print(quality.JsonDumpsIndent(pyx.JsonObj{
			{K: "report_version", V: int64(1)}, {K: "generated_at", V: generated}, {K: "token_optimizer_version", V: version},
			{K: "runtime", V: pyx.JsonObj{{K: "name", V: "claude"}, {K: "label", V: "Claude Code"},
				{K: "home", V: MtPathStr(c.Env.ClaudeDir)}, {K: "plugin_data", V: MtPathStr(c.Snap)}}},
			{K: "consent", V: pyx.JsonObj{{K: "enterprise_consent_shown", V: consent}, {K: "v5_welcome_shown", V: welcome}}},
			{K: "data_stores", V: stores}, {K: "retention", V: retention},
			{K: "credential_scanning", V: pyx.JsonObj{{K: "pattern_count", V: int64(len(labels))}, {K: "types", V: labels}, {K: "custom", V: custom}}},
			{K: "hooks", V: pyx.JsonObj{{K: "count", V: int64(hookCount)}, {K: "source", V: hookSource}}},
			{K: "dashboard", V: pyx.JsonObj{{K: "daemon_pid", V: pid}, {K: "daemon_running", V: running}, {K: "token_file_exists", V: tokenExists},
				{K: "token_file_permissions", V: pyx.PtQGet(token, "permissions", nil)}, {K: "bind_address", V: bind}}},
			{K: "transcript_preservation", V: pyx.JsonObj{{K: "cleanup_period_days", V: period},
				{K: "note", V: "Intentional: preserves transcripts for trend analysis. Transcripts are host platform data."}}},
		}, true))
		return
	}

	yes := func(ok bool, a, b string) string {
		if ok {
			return a
		}
		return b
	}
	r := func(k string) string { return pyx.PtQStr(pyx.PtQGet(retention, k, nil)) }
	c.Print("Token Optimizer Security Report")
	c.Print(strings.Repeat("=", 40))
	c.Print("Generated: " + generated)
	c.Print("Version: " + version)
	c.Print("")
	c.Print("1. RUNTIME ENVIRONMENT")
	c.Print("   Platform: Claude Code (claude)")
	c.Print("   Runtime home: " + MtPathStr(c.Env.ClaudeDir))
	c.Print("   Plugin data: " + MtPathStr(c.Snap))
	c.Print("")
	c.Print("2. CONSENT STATUS")
	c.Print("   Enterprise consent: " + yes(pyx.PtQTruthy(consent), "GRANTED", "NOT GRANTED"))
	c.Print("   V5 welcome shown: " + yes(pyx.PtQTruthy(welcome), "yes", "no"))
	c.Print("")
	c.Print("3. DATA STORES")
	for _, kv := range stores {
		info := kv.V.(pyx.JsonObj)
		size, _ := pyx.PtQGet(info, "size_bytes", int64(0)).(int64)
		text := analytics.DbDetectFixed(float64(size)/1024, 1) + " KB"
		if size >= 1048576 {
			text = analytics.DbDetectFixed(float64(size)/1048576, 1) + " MB"
		}
		c.Print("   " + kv.K + ": " + yes(pyx.PtQGet(info, "exists", nil) == true, "EXISTS", "ABSENT") + " | " +
			pyx.PtQStr(pyx.PtQGet(info, "permissions", nil)) + " | " + text)
	}
	c.Print("")
	c.Print("4. RETENTION CONFIGURATION")
	c.Print("   Checkpoints: " + r("checkpoint_days") + " days / max " + r("checkpoint_max") + " files")
	c.Print("   Quality cache: " + r("quality_cache_days") + " days")
	c.Print("   Tool archives: " + r("archive_hours") + " hours")
	c.Print("   Trends DB: " + r("trends_days"))
	c.Print("   Session stores: " + r("session_store_hours") + " hours")
	c.Print("   Checkpoint events: max " + r("checkpoint_event_max") + " entries")
	c.Print("")
	c.Print("5. HOOK CONFIGURATION")
	c.Print("   Hooks registered: " + strconv.Itoa(hookCount))
	if s, ok := hookSource.(string); ok {
		c.Print("   Source: " + s)
	}
	c.Print("")
	c.Print("6. CREDENTIAL SCANNING")
	c.Print("   Active patterns: " + strconv.Itoa(len(labels)))
	for _, t := range labels[:min(5, len(labels))] {
		c.Print("     - " + t.(string))
	}
	if len(labels) > 5 {
		c.Print("     ... and " + strconv.Itoa(len(labels)-5) + " more")
	}
	source, _ := pyx.PtQGet(custom, "source", nil).(string)
	if pyx.PtQGet(custom, "active", nil) == false {
		c.Print("   CUSTOM REDACTION INACTIVE: " + pyx.PtQStr(pyx.PtQGet(custom, "failure", nil)))
		if source != "" {
			c.Print("     File: " + source)
		}
		c.Print("     Disk writers are skipping redacted writes until this is fixed.")
	} else {
		c.Print("   Custom patterns: " + pyx.PtQStr(pyx.PtQGet(custom, "count", nil)))
		if source != "" {
			c.Print("     Source: " + source)
		}
		if rejected := pyx.PtQGet(custom, "rejected", nil); pyx.PtQTruthy(rejected) {
			c.Print("     " + pyx.PtQStr(rejected) + " patterns rejected (see below)")
		}
	}
	errs, _ := pyx.PtQGet(custom, "errors", nil).([]any)
	for _, e := range errs[:min(5, len(errs))] {
		c.Print("     ! " + pyx.PtQStr(e))
	}
	c.Print("")
	c.Print("7. DASHBOARD SECURITY")
	c.Print("   Daemon running: " + yes(running, "yes (PID "+pyx.PtQStr(pid)+")", "no"))
	c.Print("   Token file: " + yes(tokenExists, "exists", "absent") + " | " + pyx.PtQStr(pyx.PtQGet(token, "permissions", nil)))
	c.Print("   Bind address: " + bind + " (" + yes(bind == "0.0.0.0", "LAN (network mode)", "loopback only") + ")")
	c.Print("")
	c.Print("8. TRANSCRIPT PRESERVATION")
	c.Print("   cleanupPeriodDays: " + pyx.PtQStr(period))
	c.Print("   Note: Intentional for trend analysis. Transcripts are host platform data.")
	c.Print("")
	c.Print("9. VERSION")
	c.Print("   Token Optimizer: " + version)
	c.Print("   Runtime: Claude Code")
}
