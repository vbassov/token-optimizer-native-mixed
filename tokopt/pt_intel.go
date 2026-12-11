package main

// pt_intel.go: context_intel.handle_post_tool_use and
// activity_tracker.log_tool_use.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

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
			re, err := pyx.ReCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &ptIntelRegexps{
			path: c(`(?:^|[\s"':=])(/[\w./-]{3,120}(?:\.\w{1,10})?)`, pyx.ReM),
			errLine: c(`^.*(?:error|Error|ERROR|FAIL|FAILED|panic|exception|Exception`+
				`|TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError`+
				`|SyntaxError|RuntimeError|AttributeError|NameError|OSError`+
				`|FileNotFoundError|PermissionError|ConnectionError`+
				`|traceback|Traceback).*$`, pyx.ReM),
			warnLine: c(`^.*(?:warning|Warning|WARNING|WARN|deprecated|DEPRECATED).*$`, pyx.ReM),
			errType: c(`(TypeError|ValueError|KeyError|ImportError|ModuleNotFoundError`+
				`|SyntaxError|RuntimeError|AttributeError|NameError|OSError`+
				`|FileNotFoundError|PermissionError|ConnectionError`+
				`|Error|FAIL|FAILED|panic|exception|Exception`+
				`|warning|Warning|WARNING|WARN|deprecated)`, 0),
			safeTool: c(`[^A-Za-z0-9._:/-]`, 0),
			decision: c(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
				`prefer|better to|should use|will use|picking|opting for|let's use|`+
				`using .+ over|settled on|sticking with)\b`, pyx.ReI),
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

// ptMatchStrs is re.findall for a pattern with at most one group.
func ptMatchStrs(re *regexp2.Regexp, s string, group int) []string {
	var out []string
	for _, m := range pyx.ReFindAll(re, s) {
		if group == 0 {
			out = append(out, m.String())
			continue
		}
		g, _, _, _ := pyx.PyreGroup(m, group)
		out = append(out, g)
	}
	return out
}

var ptSensitiveSegments = []string{"/.ssh/", "/.aws/", "/.gnupg/", "/etc/", "/run/secrets",
	"credentials", "secrets", ".env", "id_rsa", "id_ed25519", ".pem", ".key"}

func ptExtractPaths(re *ptIntelRegexps, text string) []string {
	seen := map[string]bool{}
	var paths []string
	for _, m := range ptMatchStrs(re.path, pyx.RuneHead(text, 50_000), 1) {
		if seen[m] || strings.HasPrefix(m, "/dev/") || strings.HasPrefix(m, "/proc/") {
			continue
		}
		lower := pyx.Lower(m)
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
	if m := pyx.ReSearch(re.errType, line); m != nil {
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
	head := pyx.RuneHead(text, 50_000)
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
	tn := pyx.RuneHead(pyx.ReSub(re.safeTool, toolName, func(*regexp2.Match) string { return "" }, 0), 64)
	lines := pyx.SplitLines(output)
	parts := []string{fmt.Sprintf("%s: %d lines, %d chars", tn, len(lines), pyx.RuneLen(output))}
	// Redact before extracting: the path pattern cuts long paths, and a cut key
	// matches no pattern. The window runs past the 50,000-char sample for the
	// same reason. No redactor: the counts only.
	safe, ok := redact.RdRedactForCut(output, 50_000+ptIntelRedactMargin, redact.RdCutMargin, nil)
	if !ok {
		return strings.Join(parts, "\n")
	}
	safe = pyx.RuneHead(safe, 50_000+ptIntelRedactMargin)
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
	return pyx.RuneHead(strings.Join(parts, "\n"), 600)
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
		case pyx.ReSearch(re.infra, command) != nil:
			return "bash_infra"
		case pyx.ReSearch(re.gitWrite, command) != nil:
			return "bash_git"
		case pyx.ReSearch(re.install, command) != nil:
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
	if !pyx.PyTruthy(sidV) {
		return nil, true
	}
	sid, isStr := sidV.(string)
	if !isStr || !store.PtSessionIDOK(sid) {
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
	job := &ptIntelJob{sid: sid, tool: pyx.RuneHead(tool, 64), fullTool: tool}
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
	if tool == "Bash" && pyx.HookTextUnsure(command) {
		return nil, false
	}
	job.bucket = ptClassifyTool(re, tool, command)
	resp, respIsStr := in["tool_response"].(string)
	if _, present := in["tool_response"]; !present {
		resp, respIsStr = "", true // .get("tool_response", "")
	}
	if respIsStr {
		if pyx.HookTextUnsure(pyx.RuneHead(resp, 50_000)) || pyx.HookTextUnsure(pyx.RuneHead(resp, 6000)) {
			return nil, false
		}
		if pyx.RuneLen(resp) >= 10 {
			job.hasError = pyx.ReSearch(re.errLine, pyx.RuneHead(resp, 20_000)) != nil
		}
		if pyx.RuneLen(resp) > 500 {
			job.decisions, job.redacts = ptExtractDecisions(re, resp)
		}
	}
	tuidV := in["tool_use_id"]
	if pyx.PyTruthy(tuidV) && respIsStr && pyx.RuneLen(resp) >= 8192 {
		tuid, ok := tuidV.(string)
		if !ok {
			return nil, false
		}
		job.toolUseID = tuid
		job.considerIntel = true
		job.summary = ptSummarize(re, tool, resp)
		job.redacts = true // _summarize_output redacts its sample
		job.outputChars = pyx.RuneLen(resp)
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
	if pyx.RuneLen(text) < 50 {
		return nil, false
	}
	sample := pyx.RuneHead(text, 5000)
	if pyx.ReSearch(re.decision, sample) == nil {
		return nil, false
	}
	// path_privacy.redact_for_cut(text, _DECISION_REDACT_WINDOW, strict=True):
	// redacted before the width cuts below. It reads up to ~18,000 characters
	// (the whole text with custom patterns), past the plan's Unicode check.
	red, ok := redact.RdRedactForCutStrict(text, ptDecisionRedactWindow, redact.RdCutMargin, nil)
	if !ok {
		return nil, quality.PtRedactStatusSure()
	}
	sample = pyx.RuneHead(red, 5000)
	if pyx.HookTextUnsure(sample) {
		return nil, true
	}
	var out []string
	for _, s := range pyx.ReSplit(re.sentence, sample) {
		st := pyx.StripSpace(s)
		if n := pyx.RuneLen(st); n < 20 || n > 200 {
			continue
		}
		if pyx.ReSearch(re.decision, st) != nil {
			out = append(out, pyx.RuneHead(pyx.StripSpace(st), 150))
		}
		if len(out) >= 3 {
			break
		}
	}
	return out, true
}

// run performs the writes, in Python's order.
func (j *ptIntelJob) run(r *quality.PtRun) {
	if j == nil {
		return
	}
	s := store.NewPtStore(r.Snap, j.sid)
	defer s.Close()
	has := 0
	if j.hasError {
		has = 1
	}
	_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "activity"}, {K: "tool_name", V: j.tool}, {K: "bucket", V: j.bucket}, {K: "has_error", V: has}, {K: "timestamp", V: platform.PtNow()}})
	if j.redacts {
		r.RedactStatus()
	}
	if len(j.decisions) > 0 {
		_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "decisions"}, {K: "decisions", V: j.decisions}})
	}
	if !j.considerIntel {
		return
	}
	// _check_cooldown: any failure counts as "not cooling down".
	allowed := true
	if db, err := s.Connect(); err == nil {
		if row, err := db.QueryRow("SELECT COUNT(*) FROM context_intel_events WHERE timestamp > ?", platform.PtNow()-300); err == nil && row != nil {
			if n, ok := row[0].(int64); ok {
				allowed = n < 3
			}
		}
	}
	if !allowed {
		return
	}
	_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "intel"}, {K: "tool_name", V: j.fullTool}, {K: "tool_use_id", V: j.toolUseID},
		{K: "summary", V: j.summary}, {K: "output_chars", V: j.outputChars}, {K: "timestamp", V: platform.PtNow()}})
}

// ptSHA256Hex is hashlib.sha256(s.encode("utf-8")).hexdigest().
func ptSHA256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
