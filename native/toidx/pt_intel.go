package main

// pt_intel.go: context_intel.handle_post_tool_use and
// activity_tracker.log_tool_use (posttool-spec.md section 3).

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/dlclark/regexp2"
)

type ptIntelRegexps struct {
	path, errLine, warnLine, errType, safeTool, decision, sentence *regexp2.Regexp
	infra, gitWrite, install                                       *regexp2.Regexp
}

var (
	ptIntelOnce sync.Once
	ptIntelRe   *ptIntelRegexps
)

// ptIntelRegex compiles context_intel's and activity_tracker's patterns;
// nil when the Python re layer refuses one (the port then hands off).
func ptIntelRegex() *ptIntelRegexps {
	ptIntelOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := reCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptIntelRegexps{
			path: c(`(?:^|[\s"':=])(/[\w./-]{3,120}(?:\.\w{1,10})?)`, reM),
			errLine: c(`^.*(?:error|Error|ERROR|FAIL|FAILED|panic|exception|Exception`+
				`|TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError`+
				`|SyntaxError|RuntimeError|AttributeError|NameError|OSError`+
				`|FileNotFoundError|PermissionError|ConnectionError`+
				`|traceback|Traceback).*$`, reM),
			warnLine: c(`^.*(?:warning|Warning|WARNING|WARN|deprecated|DEPRECATED).*$`, reM),
			errType: c(`(TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError`+
				`|SyntaxError|RuntimeError|AttributeError|NameError|OSError`+
				`|FileNotFoundError|PermissionError|ConnectionError`+
				`|Error|FAIL|FAILED|panic|exception|Exception`+
				`|warning|Warning|WARNING|WARN|deprecated)`, 0),
			safeTool: c(`[^A-Za-z0-9._:/-]`, 0),
			decision: c(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
				`prefer|better to|should use|will use|picking|opting for|let's use|`+
				`using .+ over|settled on|sticking with)\b`, reI),
			sentence: c(`[.!?\n]+`, 0),
			infra: c(`\b(?:systemctl|nginx|docker|kubectl|service|daemon|launchctl`+
				`|brew|apt|apt-get|yum|dnf|pacman)\b`, 0),
			gitWrite: c(`\bgit\s+(?:push|pull|merge|rebase|cherry-pick|tag)\b`, 0),
			install:  c(`\b(?:pip|npm|pnpm|yarn|bun|cargo|go)\s+(?:install|add|update|upgrade)\b`, 0),
		}
		if firstErr == nil {
			ptIntelRe = r
		}
	})
	return ptIntelRe
}

// splitLines is str.splitlines().
func splitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// ptMatchStrs is re.findall for a pattern with at most one group.
func ptMatchStrs(re *regexp2.Regexp, s string, group int) []string {
	var out []string
	for _, m := range reFindAll(re, s) {
		if group == 0 {
			out = append(out, m.String())
			continue
		}
		g, _, _, _ := pyreGroup(m, group)
		out = append(out, g)
	}
	return out
}

var ptSensitiveSegments = []string{"/.ssh/", "/.aws/", "/.gnupg/", "/etc/", "/run/secrets",
	"credentials", "secrets", ".env", "id_rsa", "id_ed25519", ".pem", ".key"}

func ptExtractPaths(re *ptIntelRegexps, text string) []string {
	seen := map[string]bool{}
	var paths []string
	for _, m := range ptMatchStrs(re.path, runeHead(text, 50_000), 1) {
		if seen[m] || strings.HasPrefix(m, "/dev/") || strings.HasPrefix(m, "/proc/") {
			continue
		}
		lower := pyLower(m)
		sensitive := false
		for _, seg := range ptSensitiveSegments {
			if strings.Contains(lower, seg) {
				sensitive = true
				break
			}
		}
		if sensitive {
			continue
		}
		seen[m] = true
		paths = append(paths, m)
		if len(paths) >= 10 {
			break
		}
	}
	return paths
}

func ptSanitizeSignal(re *ptIntelRegexps, line, prefix string) string {
	typ := "unknown"
	if m := reSearch(re.errType, line); m != nil {
		typ = m.String()
	}
	pathStr := ""
	if ps := ptMatchStrs(re.path, line, 1); len(ps) > 0 {
		pathStr = " in " + ps[0]
	}
	return prefix + ": " + typ + pathStr
}

func ptExtractSignals(re *ptIntelRegexps, text string) []string {
	var signals []string
	seen := map[string]bool{}
	head := runeHead(text, 50_000)
	for _, e := range ptMatchStrs(re.errLine, head, 0) {
		s := ptSanitizeSignal(re, e, "ERR")
		if !seen[s] {
			seen[s] = true
			signals = append(signals, s)
			if len(signals) >= 5 {
				break
			}
		}
	}
	for _, w := range ptMatchStrs(re.warnLine, head, 0) {
		s := ptSanitizeSignal(re, w, "WARN")
		if !seen[s] {
			seen[s] = true
			signals = append(signals, s)
			if len(signals) >= 8 {
				break
			}
		}
	}
	return signals
}

const (
	ptIntelRedactMargin    = 6000 // context_intel._REDACT_MARGIN
	ptDecisionRedactWindow = 6000 // context_intel._DECISION_REDACT_WINDOW
)

// ptSummarize is _summarize_output.
func ptSummarize(re *ptIntelRegexps, toolName, output string) string {
	tn := runeHead(reSub(re.safeTool, toolName, func(*regexp2.Match) string { return "" }, 0), 64)
	lines := splitLines(output)
	parts := []string{fmt.Sprintf("%s: %d lines, %d chars", tn, len(lines), runeLen(output))}
	// Redact before extracting: the path pattern cuts long paths, and a cut key
	// matches no pattern. The window runs past the 50,000-char sample for the
	// same reason. No redactor: the counts only.
	safe, ok := rdRedactForCut(output, 50_000+ptIntelRedactMargin, rdCutMargin, nil)
	if !ok {
		return strings.Join(parts, "\n")
	}
	safe = runeHead(safe, 50_000+ptIntelRedactMargin)
	paths := ptExtractPaths(re, safe)
	if len(paths) > 0 {
		parts = append(parts, "Files: "+strings.Join(paths[:min(5, len(paths))], ", "))
		if len(paths) > 5 {
			parts = append(parts, fmt.Sprintf("  +%d more paths", len(paths)-5))
		}
	}
	signals := ptExtractSignals(re, safe)
	for i, s := range signals {
		if i >= 4 {
			break
		}
		parts = append(parts, s)
	}
	if len(lines) > 20 && len(signals) == 0 {
		parts = append(parts, fmt.Sprintf("Output: %d lines, no errors detected", len(lines)))
	}
	return runeHead(strings.Join(parts, "\n"), 600)
}

// ptClassifyTool is activity_tracker.classify_tool.
func ptClassifyTool(re *ptIntelRegexps, tool, command string) string {
	switch tool {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return "edit"
	case "Read", "Glob", "Grep":
		return "read"
	case "Agent", "TaskCreate", "TaskUpdate", "TaskGet", "TaskList":
		return "agent"
	}
	if strings.HasPrefix(tool, "mcp__") {
		return "mcp"
	}
	if tool == "Bash" {
		switch {
		case reSearch(re.infra, command) != nil:
			return "bash_infra"
		case reSearch(re.gitWrite, command) != nil:
			return "bash_git"
		case reSearch(re.install, command) != nil:
			return "bash_install"
		}
		return "bash_other"
	}
	if tool == "WebSearch" || tool == "WebFetch" {
		return "web"
	}
	return "other"
}

// ptIntelJob is what context_intel will write for one payload, computed
// before anything is written.
type ptIntelJob struct {
	sid           string
	tool          string // tool_name[:64], the activity row
	fullTool      string // tool_name, the intel row
	bucket        string
	hasError      bool
	decisions     []string
	redacts       bool // _extract_decisions or _summarize_output reached the redactor
	toolUseID     string
	summary       string // "" = no intel event considered
	considerIntel bool
	outputChars   int
}

// ptIntelPlan: ok=false hands the call to Python; job=nil means
// context_intel does nothing (no session id).
func ptIntelPlan(in map[string]any) (*ptIntelJob, bool) {
	sidV := in["session_id"]
	if !pyTruthy(sidV) {
		return nil, true
	}
	sid, isStr := sidV.(string)
	if !isStr || !ptSessionIDOK(sid) {
		return nil, false // TypeError or a random fallback store
	}
	re := ptIntelRegex()
	if re == nil {
		return nil, false
	}
	tool := ""
	if v, present := in["tool_name"]; present {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		tool = s
	}
	job := &ptIntelJob{sid: sid, tool: runeHead(tool, 64), fullTool: tool}
	command := ""
	if tool == "Bash" || tool == "PowerShell" {
		if ti, ok := in["tool_input"].(map[string]any); ok {
			if cv, present := ti["command"]; present {
				cs, ok := cv.(string)
				if !ok {
					if tool == "Bash" {
						return nil, false // re.search(None/int) raises: no activity row
					}
				} else {
					command = cs
				}
			}
		} else if _, present := in["tool_input"]; !present {
			// default {} -> no command
		}
	}
	if tool == "Bash" && pyUnicodeRisky(command) {
		return nil, false
	}
	job.bucket = ptClassifyTool(re, tool, command)
	resp, respIsStr := in["tool_response"].(string)
	if _, present := in["tool_response"]; !present {
		resp, respIsStr = "", true // .get("tool_response", "")
	}
	if respIsStr {
		if pyUnicodeRisky(runeHead(resp, 50_000)) || pyUnicodeRisky(runeHead(resp, 6000)) {
			return nil, false
		}
		if runeLen(resp) >= 10 {
			job.hasError = reSearch(re.errLine, runeHead(resp, 20_000)) != nil
		}
		if runeLen(resp) > 500 {
			job.decisions, job.redacts = ptExtractDecisions(re, resp)
		}
	}
	tuidV := in["tool_use_id"]
	if pyTruthy(tuidV) && respIsStr && runeLen(resp) >= 8192 {
		tuid, ok := tuidV.(string)
		if !ok {
			return nil, false
		}
		job.toolUseID = tuid
		job.considerIntel = true
		job.summary = ptSummarize(re, tool, resp)
		job.redacts = true // _summarize_output redacts its sample
		job.outputChars = runeLen(resp)
	}
	return job, true
}

// ptExtractDecisions is _extract_decisions up to the enqueue. A redaction
// that fails (Python's `except Exception: return`), or a redacted sample this
// port cannot split as Python does, skips the decisions alone: the activity
// row and the intel summary still go. redacts: the redactor was reached (its
// status file is written); after a failure only when that write is certain,
// so a broken custom pattern file does not hand the whole run off.
func ptExtractDecisions(re *ptIntelRegexps, text string) (decisions []string, redacts bool) {
	if runeLen(text) < 50 {
		return nil, false
	}
	sample := runeHead(text, 5000)
	if reSearch(re.decision, sample) == nil {
		return nil, false
	}
	// path_privacy.redact_for_cut(text, _DECISION_REDACT_WINDOW, strict=True):
	// redacted before the width cuts below. It reads up to ~18,000 characters
	// (the whole text with custom patterns), past the plan's Unicode check.
	red, ok := rdRedactForCutStrict(text, ptDecisionRedactWindow, rdCutMargin, nil)
	if !ok {
		return nil, ptRedactStatusSure()
	}
	sample = runeHead(red, 5000)
	if pyUnicodeRisky(sample) {
		return nil, true
	}
	var out []string
	for _, s := range reSplit(re.sentence, sample) {
		st := stripSpace(s)
		if n := runeLen(st); n < 20 || n > 200 {
			continue
		}
		if reSearch(re.decision, st) != nil {
			out = append(out, runeHead(stripSpace(st), 150))
		}
		if len(out) >= 3 {
			break
		}
	}
	return out, true
}

// run performs the writes, in Python's order.
func (j *ptIntelJob) run(r *ptRun) {
	if j == nil {
		return
	}
	s := newPtStore(r.snap, j.sid)
	defer s.close()
	has := 0
	if j.hasError {
		has = 1
	}
	_ = s.enqueue(jsonObj{{"kind", "activity"}, {"tool_name", j.tool}, {"bucket", j.bucket}, {"has_error", has}, {"timestamp", ptNow()}})
	if j.redacts {
		r.redactStatus()
	}
	if len(j.decisions) > 0 {
		_ = s.enqueue(jsonObj{{"kind", "decisions"}, {"decisions", j.decisions}})
	}
	if !j.considerIntel {
		return
	}
	// _check_cooldown: any failure counts as "not cooling down".
	allowed := true
	if db, err := s.connect(); err == nil {
		if row, err := db.queryRow("SELECT COUNT(*) FROM context_intel_events WHERE timestamp > ?", ptNow()-300); err == nil && row != nil {
			if n, ok := row[0].(int64); ok {
				allowed = n < 3
			}
		}
	}
	if !allowed {
		return
	}
	_ = s.enqueue(jsonObj{{"kind", "intel"}, {"tool_name", j.fullTool}, {"tool_use_id", j.toolUseID},
		{"summary", j.summary}, {"output_chars", j.outputChars}, {"timestamp", ptNow()}})
}

// ptSHA256Hex is hashlib.sha256(s.encode("utf-8")).hexdigest().
func ptSHA256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
