//go:build windows

package main

// uc_security_windows.go: `toidx security-report [--json]`,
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
)

func runSecurityReport(args []string) int {
	return ucRun(func(c *ssCtx) int { ucSecurityReport(c, containsStr(args, "--json")); return 0 })
}

// ucCustomRedaction is custom_patterns_status(), the status file included.
func ucCustomRedaction() pyObj {
	labels, errs := []any{}, []any{}
	var failure, source, sha any
	var count, rejected, duplicates int64
	st, why := rdCustomLoad()
	switch why {
	case "":
		if !writeRedactStatus(time.Now()) {
			ptQFail("redaction status")
		}
		for _, p := range st.patterns {
			labels = append(labels, p.label)
		}
		for _, e := range st.errors {
			errs = append(errs, e)
		}
		source, count = st.source, int64(len(st.patterns))
		rejected, duplicates = int64(st.rejected), int64(st.duplicates)
		if st.sha != "" {
			sha = st.sha
		}
	case rdWhyCustomFailed:
		failure = "pattern file failed to load"
		if home, w := rdClaudeHome(); w == "" {
			if path, _, w := rdCustomPath(home); w == "" {
				source = path
			}
		}
	default:
		msg, _ := rdCustomProblem()
		root := ptPluginRoot
		if root == "" {
			root = exFindPluginRoot()
		}
		if !rpScriptGone(root, "measure.py") {
			ptQFail(msg) // Python can still run these patterns
		}
		failure = msg
	}
	return pyObj{{"active", why == ""}, {"failure", failure}, {"count", count}, {"labels", labels},
		{"source", source}, {"sha256", sha}, {"errors", errs}, {"rejected", rejected},
		{"duplicates_skipped", duplicates}}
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

func ucDirInfo(path string) pyObj {
	st, ok := ucStat(path)
	if !ok {
		return pyObj{{"exists", false}, {"size_bytes", int64(0)}, {"permissions", nil}}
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
	return pyObj{{"exists", true}, {"size_bytes", size}, {"permissions", ucPerms(st)}}
}

func ucFileInfo(path string) pyObj {
	st, ok := ucStat(path)
	if !ok {
		return pyObj{{"exists", false}, {"size_bytes", int64(0)}, {"permissions", nil}, {"mtime", nil}}
	}
	return pyObj{{"exists", true}, {"size_bytes", st.Size()}, {"permissions", ucPerms(st)},
		{"mtime", ptPyNowISO(st.ModTime().Local())}}
}

func ucSecurityReport(c *ssCtx, asJSON bool) {
	custom := ucCustomRedaction()
	labels := make([]any, len(rdBuiltins))
	for i, p := range rdBuiltins {
		labels[i] = p.label
	}
	state := filepath.Join(c.env.claudeDir, "token-optimizer")
	tokenPath := filepath.Join(c.snap, ssDmn2TokenName)
	logDir := filepath.Join(c.snap, "logs")
	stores := pyObj{
		{"trends_db", ucFileInfo(filepath.Join(c.snap, "trends.db"))},
		{"session_store_dir", ucDirInfo(filepath.Join(c.snap, "session-store"))},
		{"tool_archive_dir", ucDirInfo(filepath.Join(c.snap, "tool-archive"))},
		{"checkpoint_dir", ucDirInfo(filepath.Join(state, "checkpoints"))},
		{"quality_cache_dir", ucDirInfo(state)},
		{"dashboard_html", ucFileInfo(filepath.Join(c.snap, "dashboard.html"))},
		{"daemon_token", ucFileInfo(tokenPath)},
		{"daemon_logs", ucDirInfo(logDir)},
		{"config", ucFileInfo(c.env.configPath())},
		{"checkpoint_events", ucFileInfo(filepath.Join(state, "checkpoint-events.jsonl"))},
	}
	consent := c.readConfigFlag("enterprise_consent_shown", false)
	welcome := c.readConfigFlag("v5_welcome_shown", false)

	var hookCount int
	var hookSource any
	if root := os.Getenv("CLAUDE_PLUGIN_ROOT"); root != "" {
		path := filepath.Join(root, "hooks", "hooks.json")
		hookSource = mtPathStr(path)
		if f := ptQReadJSON(path, false); f.state == ptQFileOK {
			switch v := f.v.(type) {
			case pyObj:
				hookCount = len(v)
			case []any:
				hookCount = len(v)
			}
		}
	}

	period := ptQGet(c.env.readSettingsJSON(), "cleanupPeriodDays", nil)

	var pid any
	running := false
	if raw, err := os.ReadFile(filepath.Join(logDir, "daemon.pid")); err == nil {
		if n, ok := pyParseIntStr(pyStrip(string(raw))); ok {
			pid, running = n, n > 0 && ssDmn2WinPidRunning(n)
		}
	}
	bind := ssDmn2ReadStateFile(filepath.Join(c.snap, ssDmn2HostName))
	if bind == "" {
		bind = "127.0.0.1"
	}
	token := ucFileInfo(tokenPath)
	tokenExists := ptQExists(tokenPath)
	version := ssDmnVersion(c)
	generated := ptPyNowISO(time.Now())

	unlimited := func(days int64, none string) any {
		if days > 0 {
			return days
		}
		return none
	}
	retention := pyObj{
		{"checkpoint_days", c.env.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS", 7)},
		{"checkpoint_max", c.env.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_MAX", 400)},
		{"quality_cache_days", unlimited(c.env.intEnv("TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS", 7), "unlimited")},
		{"archive_hours", c.env.intEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", 24)},
		{"trends_days", unlimited(c.env.intEnv("TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS", 0), "unlimited")},
		{"session_store_hours", int64(48)},
		{"checkpoint_event_max", c.env.intEnv("TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX", 1000)},
	}

	if asJSON {
		c.Print(pyDumpsIndent(pyObj{
			{"report_version", int64(1)}, {"generated_at", generated}, {"token_optimizer_version", version},
			{"runtime", pyObj{{"name", "claude"}, {"label", "Claude Code"},
				{"home", mtPathStr(c.env.claudeDir)}, {"plugin_data", mtPathStr(c.snap)}}},
			{"consent", pyObj{{"enterprise_consent_shown", consent}, {"v5_welcome_shown", welcome}}},
			{"data_stores", stores}, {"retention", retention},
			{"credential_scanning", pyObj{{"pattern_count", int64(len(labels))}, {"types", labels}, {"custom", custom}}},
			{"hooks", pyObj{{"count", int64(hookCount)}, {"source", hookSource}}},
			{"dashboard", pyObj{{"daemon_pid", pid}, {"daemon_running", running}, {"token_file_exists", tokenExists},
				{"token_file_permissions", ptQGet(token, "permissions", nil)}, {"bind_address", bind}}},
			{"transcript_preservation", pyObj{{"cleanup_period_days", period},
				{"note", "Intentional: preserves transcripts for trend analysis. Transcripts are host platform data."}}},
		}, true))
		return
	}

	yes := func(ok bool, a, b string) string {
		if ok {
			return a
		}
		return b
	}
	r := func(k string) string { return ptQStr(ptQGet(retention, k, nil)) }
	c.Print("Token Optimizer Security Report")
	c.Print(strings.Repeat("=", 40))
	c.Print("Generated: " + generated)
	c.Print("Version: " + version)
	c.Print("")
	c.Print("1. RUNTIME ENVIRONMENT")
	c.Print("   Platform: Claude Code (claude)")
	c.Print("   Runtime home: " + mtPathStr(c.env.claudeDir))
	c.Print("   Plugin data: " + mtPathStr(c.snap))
	c.Print("")
	c.Print("2. CONSENT STATUS")
	c.Print("   Enterprise consent: " + yes(ptQTruthy(consent), "GRANTED", "NOT GRANTED"))
	c.Print("   V5 welcome shown: " + yes(ptQTruthy(welcome), "yes", "no"))
	c.Print("")
	c.Print("3. DATA STORES")
	for _, kv := range stores {
		info := kv.v.(pyObj)
		size, _ := ptQGet(info, "size_bytes", int64(0)).(int64)
		text := dbDetectFixed(float64(size)/1024, 1) + " KB"
		if size >= 1048576 {
			text = dbDetectFixed(float64(size)/1048576, 1) + " MB"
		}
		c.Print("   " + kv.k + ": " + yes(ptQGet(info, "exists", nil) == true, "EXISTS", "ABSENT") + " | " +
			ptQStr(ptQGet(info, "permissions", nil)) + " | " + text)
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
	source, _ := ptQGet(custom, "source", nil).(string)
	if ptQGet(custom, "active", nil) == false {
		c.Print("   CUSTOM REDACTION INACTIVE: " + ptQStr(ptQGet(custom, "failure", nil)))
		if source != "" {
			c.Print("     File: " + source)
		}
		c.Print("     Disk writers are skipping redacted writes until this is fixed.")
	} else {
		c.Print("   Custom patterns: " + ptQStr(ptQGet(custom, "count", nil)))
		if source != "" {
			c.Print("     Source: " + source)
		}
		if rejected := ptQGet(custom, "rejected", nil); ptQTruthy(rejected) {
			c.Print("     " + ptQStr(rejected) + " patterns rejected (see below)")
		}
	}
	errs, _ := ptQGet(custom, "errors", nil).([]any)
	for _, e := range errs[:min(5, len(errs))] {
		c.Print("     ! " + ptQStr(e))
	}
	c.Print("")
	c.Print("7. DASHBOARD SECURITY")
	c.Print("   Daemon running: " + yes(running, "yes (PID "+ptQStr(pid)+")", "no"))
	c.Print("   Token file: " + yes(tokenExists, "exists", "absent") + " | " + ptQStr(ptQGet(token, "permissions", nil)))
	c.Print("   Bind address: " + bind + " (" + yes(bind == "0.0.0.0", "LAN (network mode)", "loopback only") + ")")
	c.Print("")
	c.Print("8. TRANSCRIPT PRESERVATION")
	c.Print("   cleanupPeriodDays: " + ptQStr(period))
	c.Print("   Note: Intentional for trend analysis. Transcripts are host platform data.")
	c.Print("")
	c.Print("9. VERSION")
	c.Print("   Token Optimizer: " + version)
	c.Print("   Runtime: Claude Code")
}
