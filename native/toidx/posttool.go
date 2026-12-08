package main

// tokopt hook, PostToolUse: the PostToolUse and PostToolUseFailure events
// (both keyed hooks/posttooluse_runner.py). A call that certainly needs
// nothing ends at once: exit 0, no output, no writes.
//
// What needs nothing (posttooluse_runner.main, hook_fastpath):
//
//   - PostToolUse whose tool name none of the runner's own matchers find
//     (re.search of Bash, PowerShell, Read, Glob, Grep, Agent, Edit, Write,
//     mcp__), so only the quality-cache throttle tick is pending, and that
//     tick is not due: no session id, or no quality-cache-<sid>.json, or one
//     written less than 120 s ago (hook_fastpath.skip_posttooluse).
//   - PostToolUseFailure that is not a Bash/PowerShell "Exit code N" error
//     with a command (_handle_post_tool_use_failure returns early).
//
// Every Bash, Read, Edit, ... call reaches context_intel (an activity row in
// the session store) and often archive_result, bash_compress (thrash guard,
// coverage row) or read_cache. Those calls go to pt_run.go (pt_*.go,
// posttool-spec in native/README.md). What it cannot judge is left alone and
// logged.
//
// The decision is made only on a payload read to EOF, at most
// postToolAnswerCap bytes, valid UTF-8 that encoding/json accepts as an
// object (duplicate keys: the last wins).

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	postToolRunnerRel = "hooks/posttooluse_runner.py"
	// posttooluse_runner._STDIN_MAX_BYTES (5 MB of result plus JSON overhead);
	// larger payloads are skipped.
	postToolAnswerCap = 5_242_880 + 262_144
	// hook_io._STDIN_TIMEOUT and _STDIN_TOTAL_CAP: no EOF by then, skip.
	hookStdinSilence = 500 * time.Millisecond
	hookStdinTotal   = 5 * time.Second
	// hook_fastpath._QUALITY_THROTTLE_S; a cache within the margin of due is
	// left to the full run.
	qualityThrottleS = 120.0
	qualityMarginS   = 15.0
)

// postToolHandlerNames: every tool name one of the runner's matchers finds
// with re.search (MultiEdit and NotebookEdit contain Edit; "mcp__.*" is a
// substring test for mcp__).
var postToolHandlerNames = []string{"Bash", "PowerShell", "Read", "Glob", "Grep", "Agent", "Edit", "Write", "mcp__"}

// Session ids that are one plain file-name part on every platform.
var safeSessionID = lazyRe(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)

func postToolEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == postToolRunnerRel && len(scriptArgs) == 0
}

// runPostTool is the hook for hooks/posttooluse_runner.py.
func runPostTool(plan hookPlan) int {
	stdin := hookStdin()
	if stdin == nil || os.Getenv("TOKEN_OPTIMIZER_NATIVE_POSTTOOL") == "0" {
		return 0
	}
	in := readHookInput(stdin, postToolAnswerCap, hookStdinSilence, hookStdinTotal)
	if in.eof && postToolNoOp(in.buf, time.Now()) {
		hookTrace("posttool")
		return 0
	}
	ptPluginRoot = plan.root
	now := time.Now()
	switch {
	case !in.eof:
		ptRecordHandOff("stdin", now) // too large, or no EOF in time
	case ptNative(in.buf, now):
		hookTrace("posttool-native")
		return 0
	default:
		ptRecordHandOff(ptHandOffReason("plan"), now)
	}
	rdHandOffNotice(ptTextStdout(os.Stdout))
	return 0
}

// ---- stdin --------------------------------------------------------------------

// hookInput is what was read of stdin.
type hookInput struct {
	buf []byte
	eof bool // buf is the whole stream
}

// readHookInput reads f until EOF, more than capBytes, silence or total.
func readHookInput(f *os.File, capBytes int, silence, total time.Duration) *hookInput {
	ch := make(chan []byte, 8)
	var readErr error
	go func() {
		defer close(ch)
		for {
			b := make([]byte, 64<<10)
			n, err := f.Read(b)
			if n > 0 {
				ch <- b[:n]
			}
			if err != nil {
				readErr = err
				return
			}
		}
	}()
	in := &hookInput{}
	deadline := time.Now().Add(total)
	timer := time.NewTimer(silence)
	defer timer.Stop()
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				in.eof = stdinEOF(readErr) // read after close: no race
				return in
			}
			in.buf = append(in.buf, c...)
			wait := time.Until(deadline)
			if len(in.buf) > capBytes || wait <= 0 {
				return in
			}
			timer.Reset(min(wait, silence)) // Go 1.23+ timers: no stale tick
		case <-timer.C:
			return in
		}
	}
}

// ---- the decision ----------------------------------------------------------------

// postToolNoOp reports whether posttooluse_runner.main, given stdin data,
// certainly exits 0 having printed and written nothing. false = not sure.
func postToolNoOp(data []byte, now time.Time) bool {
	// hook_fastpath never skips with the coverage funnel on.
	if os.Getenv("TOKEN_OPTIMIZER_COVERAGE_FUNNEL") != "" {
		return false
	}
	in, ok := parseHookPayload(data)
	if !ok {
		return false
	}
	if raw, present := in["hook_event_name"]; present {
		s, isStr, ok := jsonString(raw)
		if !ok {
			return false
		}
		if isStr && s == "PostToolUseFailure" {
			return postToolFailureNoOp(in)
		}
	}
	tool, exact := pyStrOr(in, "tool_name")
	if !exact {
		return false
	}
	for _, name := range postToolHandlerNames {
		if strings.Contains(tool, name) {
			return false
		}
	}
	sid, exact := pyStrOr(in, "session_id")
	return exact && qualityTickIdle(sid, now)
}

// postToolFailureNoOp: _handle_post_tool_use_failure returns before the
// thrash guard.
func postToolFailureNoOp(in map[string]json.RawMessage) bool {
	// str() of a non-string is a repr: never "Bash", never "Exit code ...".
	tool, exact := pyStrOr(in, "tool_name")
	if !exact || (tool != "Bash" && tool != "PowerShell") {
		return true
	}
	msg, exact := pyStrOr(in, "error")
	if !exact || !strings.HasPrefix(msg, "Exit code ") {
		return true // _FAILURE_ERROR_RE cannot match
	}
	raw, present := in["tool_input"]
	if !present {
		return true
	}
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) > 0 && t[0] == '{' {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return false
		}
		cmd, exact := pyStrOr(obj, "command")
		return exact && cmd == ""
	}
	// A falsy value becomes {} (no command); a truthy non-dict raises
	// AttributeError on .get, which the handler swallows.
	_, ok := decodeJSONValue(raw)
	return ok
}

// parseHookPayload is hook_io.read_stdin_hook_input's parse, for payloads
// this port reads exactly as json.loads would: ok=false otherwise (and for a
// non-object, where Python warns on stderr).
func parseHookPayload(data []byte) (map[string]json.RawMessage, bool) {
	if len(data) == 0 {
		return map[string]json.RawMessage{}, true // `if not data: return {}`
	}
	if !utf8.Valid(data) {
		return nil, false
	}
	if t := bytes.TrimLeft(data, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func decodeJSONValue(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	return v, true
}

// jsonString decodes raw when it is a JSON string.
func jsonString(raw json.RawMessage) (s string, isStr, ok bool) {
	t := bytes.TrimLeft(raw, " \t\r\n")
	if len(t) == 0 || t[0] != '"' {
		return "", false, true
	}
	if json.Unmarshal(t, &s) != nil {
		return "", false, false
	}
	return s, true, true
}

// pyStrOr is str(d.get(key) or ""): exact=false when the value is a truthy
// non-string (its str() is a repr this port does not build).
func pyStrOr(m map[string]json.RawMessage, key string) (string, bool) {
	raw, present := m[key]
	if !present {
		return "", true
	}
	v, ok := decodeJSONValue(raw)
	if !ok {
		return "", false
	}
	if s, isStr := v.(string); isStr {
		return s, true
	}
	if !pyTruthy(v) {
		return "", true
	}
	return "", false
}

// pyHome is Path.home() as far as this port follows it.
func pyHome() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("USERPROFILE")
	}
	return os.Getenv("HOME")
}

// qualityTickIdle: hook_fastpath._quality_throttle_due(sid,
// _resolve_snapshot_dir()) is certainly False (no tick due).
func qualityTickIdle(sessionID string, now time.Time) bool {
	if sessionID == "" {
		return true
	}
	if !safeSessionID().MatchString(sessionID) {
		return false
	}
	dir := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR"))
	if dir == "" {
		dir = pyStrip(os.Getenv("CLAUDE_PLUGIN_DATA"))
	}
	if dir == "" {
		dir = pyStrip(os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"))
	}
	if dir == "" {
		home := pyHome()
		if home == "" {
			return false
		}
		dir = filepath.Join(home, ".claude", "token-optimizer")
	}
	// Relative and long paths: not judged here.
	if !filepath.IsAbs(dir) {
		return false
	}
	p := filepath.Join(dir, "quality-cache-"+sessionID+".json")
	if len(p) >= 240 {
		return false
	}
	st, err := os.Stat(p)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) // is_file() is False
	}
	if st.IsDir() {
		return true
	}
	if !st.Mode().IsRegular() {
		return false
	}
	return now.Sub(st.ModTime()).Seconds() < qualityThrottleS-qualityMarginS
}
