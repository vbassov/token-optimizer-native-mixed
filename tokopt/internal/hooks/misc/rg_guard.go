package hookmisc

// rg_guard.go: PreToolUse re-fetch guard (skills/token-optimizer/scripts/
// refetch_guard.py, hooks.json: `run.py ...refetch_guard.py --quiet` on
// `mcp__.*`) in Go.
//
// The guard prints exactly one JSON line and exits 0:
//
//	{"hookSpecificOutput": {"hookEventName": "PreToolUse"}}           allow
//	... plus permissionDecision "deny" and a reason naming the archived
//	    result's `expand` command                                       deny
//
// and, on a deny, writes one savings_events row (event_type
// tool_archive_refetch_block) for the preview the denial displaced, net of the
// denial (rgRefetchCredit), and nothing when that is zero.
//
// A repeated call goes through and returns fresh data. Only a proven loop is
// denied: the third identical call, when the two before it returned the same
// bytes. The decision is a pure read of the session's archive manifest
// (<snap>/tool-archive/<sid>/manifest.jsonl, newest entries first): two
// earlier calls with the same tool name and args_hash
// (refetch_fingerprint.tool_fingerprint), both younger than the window (120 s;
// TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS shortens it, 0 turns the guard
// off) and than the session's last context reset, both whole and still
// renderable. A call that returned anything else in this session reads live
// data and is never denied.
//
// What this port does not judge it skips, allowing the call without output
// (reason in guard-handoffs-<day>.log): a payload that is not a plain JSON
// object, a manifest entry whose tool_use_id is not a plain id, a timestamp in
// a shape other than ISO-8601 with an offset.

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	rgScriptRel     = "skills/token-optimizer/scripts/refetch_guard.py"
	rgStdinCap      = 1_048_576 // refetch_guard._STDIN_MAX_BYTES
	rgManifestLines = 5000      // _MANIFEST_MAX_LINES
	rgEntryMax      = 8 * 1024 * 1024
	rgManifestMax   = 256 << 20 // beyond this the manifest read goes to Python
	rgMaxWindow     = 120       // REFETCH_GUARD_WINDOW_SECONDS
	rgNeutral       = `{"hookSpecificOutput": {"hookEventName": "PreToolUse"}}`
)

func RgEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == rgScriptRel && len(scriptArgs) == 1 && scriptArgs[0] == "--quiet"
}

// RunGuard is the hook for refetch_guard.py.
func RunGuard(plan settings.HookPlan, _ []string) int {
	now := time.Now()
	in := platform.RgNativeStdin(rgStdinCap)
	if in == nil {
		return codemap.RgSkip("guard", "no_stdin", now)
	}
	platform.Why = ""
	if !in.Eof {
		return codemap.RgSkip("guard", "stdin", now)
	}
	if platform.RgSafe(func() bool { return rgNativeTo(in.Buf, now, platform.TextStdout(os.Stdout)) }) {
		platform.HookTrace("guard-native")
		return 0
	}
	return codemap.RgSkip("guard", platform.HandOffReason("plan"), now)
}

// rgNativeTo answers one payload; false = hand off (nothing was written).
func rgNativeTo(data []byte, now time.Time, stdout io.Writer) bool {
	d, ok := rgDecide(data, now)
	if !ok {
		return false
	}
	if !d.deny {
		_, _ = io.WriteString(stdout, rgNeutral+"\n")
		return true
	}
	reason := "Token Optimizer: the last two identical " + d.tool + " calls returned identical results. " +
		"Read the saved result by running this in Bash:\n    " + d.expand
	out := pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: pyx.Dict{
		{K: "hookEventName", V: "PreToolUse"},
		{K: "permissionDecision", V: "deny"},
		{K: "permissionDecisionReason", V: reason},
	}}}, true, false)
	if rgDebugOn() { // refetch_guard._debug
		_, _ = io.WriteString(os.Stderr, "[refetch_guard] denied re-fetch of "+d.tool+"; redirecting to expand "+d.id+"\r\n")
	}
	// The deny is written first and the credit booked only once it reached the
	// host (pt_answer.go's rule); the credit's transcript check then adds no
	// delay before the answer. Its work stays bounded well inside the hook's
	// 10 s hooks.json timeout.
	if _, err := io.WriteString(stdout, out+"\n"); err != nil || d.tokens <= 0 {
		return true
	}
	checkpoint.PtWithin(rgCreditBudget, func() bool {
		defer func() { _ = recover() }() // off codemap.RgSafe's goroutine: a refused credit is no crash
		// The denial goes back into the conversation, so the credit is net of it.
		if credit := rgRefetchCredit(d.snap, d.sid, d.id, d.response, d.tokens, reason); credit > 0 {
			posttool.LogSavingsEvent(d.snap, "tool_archive_refetch_block", credit, d.sid,
				"blocked re-fetch of "+d.tool+" (archived "+d.id+")", d.cost)
		}
		return true
	})
	return true
}

// rgCreditBudget bounds the credit booked after a deny (transcript verify plus
// one savings row).
var rgCreditBudget = 3 * time.Second

// rgDecision is the guard's verdict for one payload.
type rgDecision struct {
	deny   bool
	id     string // the newest archived result of the call
	tokens int64  // the archived size (manifest tokens_est)
	sid    string // the payload's session_id (savings_events.session_id)
	tool   string
	snap   string
	cost   float64
	expand string
	// response is the archived text, for rebuilding the displaced preview.
	response string
}

func rgDebugOn() bool {
	switch strings.ToLower(pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_DEBUG"))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

var rgIDRe = pyx.LazyRe(`^[A-Za-z0-9_-]+$`)

// rgDecide is refetch_guard.refetch_guard() up to its output; ok=false hands
// off.
func rgDecide(data []byte, now time.Time) (*rgDecision, bool) {
	allow := &rgDecision{}
	in, ok := platform.ParsePayload(data)
	if !ok {
		platform.HandOff("payload")
		return nil, false
	}
	if len(in) == 0 {
		return allow, true // `if not hook_input`
	}
	tool, exact := rgTruthyStr(in["tool_name"])
	if !exact {
		platform.HandOff("payload")
		return nil, false
	}
	// Only MCP tools loop this way; live-state and recovery tools never block.
	if !strings.Contains(tool, "__") {
		return allow, true
	}
	if !platform.LocalHost() {
		platform.HandOff("not_local")
		return nil, false
	}
	live, ok := posttool.LiveState(tool)
	if !ok {
		return nil, false
	}
	if live || posttool.IsRecoveryTool(tool) {
		return allow, true
	}
	toolInput, isObj := in["tool_input"].(map[string]any)
	if !isObj {
		return allow, true // with no arguments given, two calls cannot be shown to be the same
	}
	if rgHugeInt(data) {
		platform.HandOff("payload")
		return nil, false
	}
	fp := posttool.ToolFingerprint(tool, toolInput)
	sidv := in["session_id"]
	if !pyx.PyTruthy(sidv) {
		return allow, true
	}
	sid, isStr := sidv.(string)
	if !isStr || pyx.StripSpace(sid) == "" {
		return allow, true // `.strip()` of a non-str raises inside the try: allowed
	}
	if !rgIDRe().MatchString(sid) {
		return allow, true // sanitize_sid gives a random fallback dir that cannot exist
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		platform.HandOff("snap_dir")
		return nil, false
	}
	archiveDir := filepath.Join(snap, "tool-archive", sid)
	manifest := filepath.Join(archiveDir, "manifest.jsonl")
	if len(manifest) >= 240 {
		platform.HandOff("long_path")
		return nil, false
	}
	st, err := os.Lstat(manifest)
	if err != nil {
		if os.IsNotExist(err) {
			return allow, true
		}
		platform.HandOff("manifest_stat")
		return nil, false
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return allow, true // is_symlink()
	}
	if !st.Mode().IsRegular() {
		if st.IsDir() {
			return allow, true // is_file() is False
		}
		platform.HandOff("manifest_irregular")
		return nil, false
	}
	entries, verdict := rgReadManifestTail(manifest, st.Size())
	switch verdict {
	case rgReadUnsure:
		return nil, false
	case rgReadRaises:
		return allow, true
	}
	resetAt, ok := rgContextResetAt(archiveDir)
	if !ok {
		return nil, false
	}
	window, ok := rgWindowSeconds()
	if !ok {
		return nil, false
	}
	nowS := float64(now.UnixNano()) / 1e9
	d := &rgDecision{sid: sid, tool: tool, snap: snap}
	for i := len(entries) - 1; i >= 0; i-- {
		entry, isObj := entries[i].(pyx.Dict)
		if !isObj {
			return allow, true // entry.get(...) raises AttributeError: the lookup gives up
		}
		if et, _ := pyx.DictGet(entry, "tool_name"); et != tool {
			continue
		}
		if eh, _ := pyx.DictGet(entry, "args_hash"); eh != fp {
			continue
		}
		// Two calls inside the window make a loop; the older ones only show
		// whether the answer ever changed.
		if !d.deny {
			tsv, _ := pyx.DictGet(entry, "timestamp")
			within, tsStatus := rgWithinWindow(tsv, nowS, resetAt, window)
			if tsStatus == rgUnsure {
				platform.HandOff("timestamp")
				return nil, false
			}
			if !within {
				return allow, true // too old: so is every older one
			}
		}
		idv, _ := pyx.DictGet(entry, "tool_use_id")
		if !rgTruthy(idv) {
			continue
		}
		id, isStr := idv.(string)
		if !isStr || !rgIDRe().MatchString(id) {
			platform.HandOff("tool_use_id")
			return nil, false
		}
		renderable, response, ok := rgEntryRenderable(archiveDir, id)
		if !ok {
			return nil, false
		}
		if !renderable || id == d.id {
			continue
		}
		if cut, _ := pyx.DictGet(entry, "truncated"); rgTruthy(cut) {
			return allow, true // only the start was saved: the rest may differ
		}
		if d.id != "" {
			if response != d.response {
				return allow, true // the same call answers differently: live data
			}
			d.deny = true
			continue
		}
		tokensv, _ := pyx.DictGet(entry, "tokens_est")
		tokens, verdict := rgTokens(tokensv)
		switch verdict {
		case rgReadUnsure:
			platform.HandOff("tokens_est")
			return nil, false
		case rgReadRaises:
			return allow, true // int(...) raised: caught by the lookup's except
		}
		d.id, d.tokens, d.response = id, tokens, response
	}
	if !d.deny {
		return allow, true
	}
	if d.tokens > 0 {
		if d.cost, ok = posttool.SavingsCostPerMtok(); !ok {
			platform.HandOff("cost")
			return nil, false
		}
	}
	if d.expand, ok = posttool.ExpandCommand(d.id); !ok {
		platform.HandOff("expand_path")
		return nil, false
	}
	return d, true
}

// rgTruthyStr is `value or ""` for a hook field that must be a str: exact is
// false when it is truthy and not a str (the guard's `in` tests would then
// raise or search a container).
func rgTruthyStr(v any) (string, bool) {
	if !pyx.PyTruthy(v) {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

// rgHugeInt: an integer literal of 4300+ digits (json.loads raises).
func rgHugeInt(b []byte) bool {
	run := 0
	for _, c := range b {
		if c >= '0' && c <= '9' {
			run++
			if run >= 4300 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// rgTruthy is bool(v) for a value pyx.Loads built.
func rgTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return pyx.PyTruthy(x)
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case pyx.Dict:
		return len(x) > 0
	}
	return true
}

// ---- manifest ---------------------------------------------------------------------

const (
	rgReadOK     = iota
	rgReadRaises // Python raises inside the lookup: the guard allows
	rgReadUnsure // this port cannot tell: hand off
)

// rgReadManifestTail is _read_manifest_tail: the newest <= 5000 non-empty
// stripped lines, parsed with json.loads. A line that is not JSON is dropped
// (the same exceptions Python swallows); lines are parsed lazily, so only the
// shapes that matter are judged, newest last.
func rgReadManifestTail(path string, size int64) ([]any, int) {
	if size > rgManifestMax {
		platform.HandOff("manifest_big")
		return nil, rgReadUnsure
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, rgReadRaises
		}
		platform.HandOff("manifest_read")
		return nil, rgReadUnsure
	}
	if !utf8.Valid(data) {
		return nil, rgReadRaises // UnicodeDecodeError while iterating the file
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	var lines []string
	for _, ln := range strings.Split(text, "\n") {
		ln = pyx.StripSpace(ln)
		if ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) > rgManifestLines {
		lines = lines[len(lines)-rgManifestLines:]
	}
	out := make([]any, 0, len(lines))
	for _, ln := range lines {
		v, err := pyx.Loads(ln)
		switch err {
		case nil:
			out = append(out, v)
		case pyx.ErrPyJSONUnsure:
			platform.HandOff("manifest_json")
			return nil, rgReadUnsure
		}
	}
	return out, rgReadOK
}

// rgContextResetAt is session_store.context_reset_at for an id that passed
// rgIDRe: the epoch in <archive dir>/context_reset_at, 0 when missing or not a
// number.
func rgContextResetAt(archiveDir string) (float64, bool) {
	p := filepath.Join(archiveDir, "context_reset_at")
	st, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, true
		}
		platform.HandOff("reset_marker")
		return 0, false
	}
	if st.IsDir() {
		return 0, true // read_text raises OSError
	}
	if !st.Mode().IsRegular() || st.Size() > 4096 {
		platform.HandOff("reset_marker")
		return 0, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return 0, true
	}
	if !utf8.Valid(raw) {
		return 0, true // UnicodeDecodeError is a ValueError
	}
	s := pyx.StripSpace(string(raw))
	for _, r := range s {
		if r > 0x7e {
			platform.HandOff("reset_marker")
			return 0, false
		}
	}
	if posttool.CostRe().MatchString(s) {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			if ne, isNum := err.(*strconv.NumError); !isNum || ne.Err != strconv.ErrRange {
				platform.HandOff("reset_marker")
				return 0, false
			}
		}
		return f, true
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "inf") || strings.Contains(low, "nan") || strings.Contains(low, "_") {
		platform.HandOff("reset_marker")
		return 0, false
	}
	return 0, true // float() raises ValueError
}

// rgWindowSeconds is _guard_window_seconds: the variable can only shorten it.
func rgWindowSeconds() (float64, bool) {
	raw := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS"))
	if raw == "" {
		return rgMaxWindow, true
	}
	n, ok := platform.PyParseIntStr(raw)
	if !ok {
		// int() of a non-number is a ValueError (the default), but a non-ASCII
		// digit string is a number to Python: only a plain ASCII text is judged.
		for _, r := range raw {
			if r > 0x7e {
				platform.HandOff("window_env")
				return 0, false
			}
		}
		return rgMaxWindow, true
	}
	return float64(min(rgMaxWindow, max(0, n))), true
}

const (
	rgTSOK = iota
	rgTSInvalid
	rgUnsure
)

// rgWithinWindow is _within_window; the status is rgUnsure when
// datetime.fromisoformat's verdict is not certain.
func rgWithinWindow(ts any, now, resetAt, window float64) (bool, int) {
	s, ok := rgStr(ts)
	if !ok {
		return false, rgUnsure
	}
	epoch, st := rgISOEpoch(s)
	switch st {
	case rgTSInvalid:
		return false, rgTSOK
	case rgUnsure:
		return false, rgUnsure
	}
	if epoch <= resetAt {
		return false, rgTSOK
	}
	d := now - epoch
	return d >= 0 && d <= window, rgTSOK
}

// rgStr is str(v) for the timestamp field; ok=false for a container.
func rgStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "None", true
	case bool:
		if x {
			return "True", true
		}
		return "False", true
	case string:
		return x, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			return pyx.IntRepr(x), true
		}
		return pyx.FloatStr(pyx.FloatOf(x)), true
	}
	return "", false
}

// rgISOEpoch is datetime.fromisoformat(s).timestamp() for
// "YYYY-MM-DD[T ]HH:MM:SS[.f{1,6}](Z|+HH:MM|-HH:MM)" (what the archive writer
// emits); rgTSInvalid where Python certainly raises ValueError, rgUnsure for
// every other shape (Python 3.11+ accepts many forms; a naive value is local
// time).
func rgISOEpoch(s string) (float64, int) {
	if len(s) < 7 {
		return 0, rgTSInvalid // the shortest accepted form is YYYYMMDD / YYYY-Www
	}
	p, st := quality.IsoFixedParse(s, true)
	if st == quality.PtQISOUnsure || !p.Aware {
		return 0, rgUnsure // naive (local time), seconds in the offset, ...
	}
	if st == quality.PtQISOInvalid {
		return 0, rgTSInvalid
	}
	if v, est := p.Epoch(); est == quality.PtQISOOK {
		return v, rgTSOK
	}
	return 0, rgUnsure
}

// rgEntryRenderable is _entry_is_renderable for a plain id; response is the
// archived text when renderable.
func rgEntryRenderable(archiveDir, id string) (renderable bool, response string, ok bool) {
	p := filepath.Join(archiveDir, id+".json")
	st, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, "", true
		}
		platform.HandOff("entry_stat")
		return false, "", false
	}
	if st.Mode()&os.ModeSymlink != 0 || st.IsDir() {
		return false, "", true
	}
	if !st.Mode().IsRegular() {
		platform.HandOff("entry_irregular")
		return false, "", false
	}
	if st.Size() > rgEntryMax {
		platform.HandOff("entry_big")
		return false, "", false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return false, "", true
	}
	if len(raw) == 0 {
		return false, "", true
	}
	// json.loads(bytes) sniffs a BOM and UTF-16/32 by the NUL pattern.
	if raw[0] == 0 || (len(raw) > 1 && raw[1] == 0) || (len(raw) > 1 && (raw[0] == 0xFF || raw[0] == 0xFE)) ||
		(len(raw) > 2 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF) {
		platform.HandOff("entry_encoding")
		return false, "", false
	}
	if !utf8.Valid(raw) {
		for i := 0; i+1 < len(raw); i++ {
			if raw[i] == 0xED && raw[i+1] >= 0xA0 {
				platform.HandOff("entry_surrogate") // surrogatepass decodes it
				return false, "", false
			}
		}
		return false, "", true // UnicodeDecodeError
	}
	v, err := pyx.Loads(string(raw))
	if err == pyx.ErrPyJSONUnsure {
		platform.HandOff("entry_json")
		return false, "", false
	}
	if err != nil {
		return false, "", true
	}
	obj, isObj := v.(pyx.Dict)
	if !isObj {
		return false, "", true
	}
	resp, _ := pyx.DictGet(obj, "response")
	s, isStr := resp.(string)
	if !isStr || s == "" {
		return false, "", true
	}
	return true, s, true
}

// ---- credit -----------------------------------------------------------------------

// rgRefetchCredit is the saving one blocked re-fetch is credited (upstream
// _measure/refetch_credit.credit). The archive hook had already replaced the
// earlier result with a preview, so a repeat call would have put that preview
// back in context, not the full result: the preview is the saving, capped at
// the archived size. Only when the transcript shows the host ignored the
// replacement (archive_verifications verdict 'full') does the full result
// count. The denial the model reads instead comes off; never below zero.
func rgRefetchCredit(snap, sid, id, response string, full int64, denial string) int64 {
	pointer, verdict := rgVerifiedReplacement(snap, sid, id)
	kept := full
	if verdict != "full" {
		chars := pointer
		if chars <= 0 {
			chars = rgRebuiltPreviewChars(response, id)
		}
		kept = min(full, int64(float64(chars)/posttool.CodeCharsPerTok))
	}
	return max(0, kept-int64(float64(pyx.RuneLen(denial))/posttool.CodeCharsPerTok))
}

// rgVerifiedReplacement judges the session's pending replacements against the
// transcript (archive_verify.verify, as the archive hook does) and returns
// the recorded replacement size and verdict for id; 0 and "" when there is no
// record or the ledger cannot be read.
func rgVerifiedReplacement(snap, sid, id string) (int64, string) {
	if verdicts, _, ok := posttool.PlanVerify(snap, sid); ok && len(verdicts) > 0 {
		posttool.RunVerify(snap, sid, verdicts)
	}
	db, exists := platform.SQLConnectRO(filepath.Join(snap, "trends.db"), 500*time.Millisecond)
	if !exists {
		return 0, ""
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT pointer_chars, verdict FROM archive_verifications WHERE session_id=? AND tool_use_id=?", sid, id)
	if err != nil || row == nil {
		return 0, ""
	}
	pointer, _ := row[0].(int64)
	verdict, _ := row[1].(string)
	return pointer, verdict
}

// rgRebuiltPreviewChars is the size of the preview the archive hook would have
// shown for response when no record of it exists: the structured preview and
// a short footer (the real footer is a little longer, so this errs low).
func rgRebuiltPreviewChars(response, id string) int64 {
	if !posttool.MCPRegex() {
		return 0
	}
	expand, _ := posttool.ExpandCommand(id)
	footer := "\n\n[Full result archived: saved to disk, not lost.\n" + expand + "\n]"
	return int64(pyx.RuneLen(posttool.StructuredPreview(response)) + pyx.RuneLen(footer))
}

// rgTokens is int(entry.get("tokens_est") or 0).
func rgTokens(v any) (int64, int) {
	if !rgTruthy(v) {
		return 0, rgReadOK
	}
	switch x := v.(type) {
	case bool:
		return 1, rgReadOK
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				return 0, rgReadUnsure
			}
			return n, rgReadOK
		}
		f := pyx.FloatOf(x)
		if f != f || f > 9.2e18 || f < -9.2e18 {
			if f != f || f > 1e300 || f < -1e300 {
				return 0, rgReadRaises // int(nan) / int(inf)
			}
			return 0, rgReadUnsure
		}
		return int64(f), rgReadOK
	case float64:
		return 0, rgReadRaises // NaN / Infinity
	case string:
		n, ok := platform.PyParseIntStr(x)
		if !ok {
			return 0, rgReadUnsure
		}
		return n, rgReadOK
	}
	return 0, rgReadRaises // int([...]) / int({...}): TypeError
}
