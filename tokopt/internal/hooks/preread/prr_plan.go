package preread

// prr_plan.go: read_cache.main() / handle_read for a PreToolUse:Read call, as a
// read-only plan. Nothing here writes; the plan looks at the payload, the
// environment, the files and the session store, follows the Python code
// branch by branch, and either returns the job prr_run.go performs or nil:
// the call goes to Python (with a reason in codemap.PrrWhy) whenever a branch is not
// reproduced exactly. Branches reproduced: see prr_hook.go.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	prrNoop         checkpoint.PrrKind = iota // nothing to do (the funnel row, when there is a fun)
	prrSuppress                               // critical context pressure: one stderr line
	prrBinary                                 // a binary extension: maybe an ingestion warning
	prrContextBlock                           // .contextignore: a deny with a savings row, no store
	prrStoreRun                               // the read-cache ledger flow
)

const (
	prrOpFirst         checkpoint.PrrOp = iota // first read of the file
	prrOpDuplicate                             // same tool_use_id twice
	prrOpChanged                               // changed file or an uncovered range
	prrOpNonblocking                           // unchanged re-read Python lets through
	prrOpStructureDeny                         // unchanged re-read answered with its structure map
	prrOpBlock                                 // unchanged re-read blocked (mode=block)
	prrOpDelta                                 // changed file answered with its diff
	prrOpOutlineDeny                           // unchanged re-read answered with its code-map outline
)

const (
	prrCacheNone    checkpoint.PrrCacheOp = iota
	prrCacheAfter                         // upsert the fresh content, verify, clear on a mismatch
	prrCacheClear                         // the new content is too big to keep
	prrCacheReread                        // the cached row did not match: cache the current file
	prrCacheFirstDo                       // first read: cache the content (entry already holds its hash)
)

// prrDenyJSON is _emit_pretool_response("deny", reason, context).
func prrDenyJSON(reason, context string) string {
	out := pyx.Dict{{K: "hookEventName", V: "PreToolUse"}, {K: "permissionDecision", V: "deny"}, {K: "permissionDecisionReason", V: reason}}
	if context != "" {
		out = append(out, pyx.DictItem{K: "additionalContext", V: context})
	}
	return pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: out}}, true, false)
}

func prrNo(reason string) *checkpoint.PrrJob {
	codemap.PrrHandOff(reason)
	return nil
}

// ---- small Python-semantics helpers --------------------------------------------

// prrIntArg is int(d.get(key, 0) or 0) with ValueError and TypeError mapped to
// 0; ok=false for what this port does not follow (a str that is not plain
// digits, an integer beyond int64).
func prrIntArg(v any) (int64, bool) {
	if !pyx.PyTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case bool:
		return 1, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(pyx.IntRepr(x), 10, 64)
			return n, err == nil
		}
		f := pyx.FloatOf(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 9e18 {
			return 0, false
		}
		return int64(f), true
	case string:
		if n, ok := platform.PyParseIntStr(x); ok {
			return n, true
		}
		return 0, false
	}
	return 0, true // a non-empty list or object: TypeError
}

// prrLoadConfigFlag reads <dir>/config.json for _is_read_cache_disabled:
// off = read_cache_enabled is false, set = the key is present. ok=false when
// the file is one this port cannot read as json.loads would.
func prrLoadConfigFlag(p string) (off, set, ok bool) {
	if _, err := os.Stat(p); err != nil {
		return false, false, true // exists() is False
	}
	cfg, ok := platform.LoadJSONObject(p, 64<<20)
	if !ok {
		return false, false, false
	}
	v, present := cfg["read_cache_enabled"]
	b, isBool := v.(bool)
	return present && isBool && !b, present, true
}

// prrDisabled is read_cache._is_read_cache_disabled (a local host: the repo
// layer of project_config only reads in a cloud VM).
func prrDisabled(snap string) (disabled, ok bool) {
	if v, present := os.LookupEnv("TOKEN_OPTIMIZER_READ_CACHE"); present {
		return v == "0", true
	}
	for _, dir := range []string{snap, filepath.Join(snap, "read-cache")} {
		off, _, ok := prrLoadConfigFlag(filepath.Join(dir, "config.json"))
		if !ok {
			return false, false
		}
		if off {
			return true, true
		}
	}
	return false, true
}

// prrMode is the TOKEN_OPTIMIZER_READ_CACHE_MODE selection.
func prrMode() (string, bool) {
	v, present := os.LookupEnv("TOKEN_OPTIMIZER_READ_CACHE_MODE")
	if !present {
		return "soft_block", true
	}
	if !pyx.ASCII(v) {
		return "", false
	}
	switch m := strings.ToLower(v); m {
	case "shadow", "warn", "soft_block", "block":
		return m, true
	}
	return "soft_block", true
}

// prrPressureCritical is `not context_pressure.should_inject(session_id=...,
// priority="token-saving")`: only a fill of 90% or more suppresses.
func prrPressureCritical(in map[string]any) (critical, ok bool) {
	v := in["session_id"]
	sid := ""
	if pyx.PyTruthy(v) {
		s, isStr := v.(string)
		if !isStr || !pyx.ASCII(s) {
			return false, false
		}
		sid = s
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return false, false
	}
	name := "quality-cache.json"
	if sid != "" {
		var b strings.Builder
		for _, c := range sid {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
				b.WriteRune(c)
			}
		}
		safe := b.String()
		if safe == "" {
			safe = "unknown"
		}
		name = "quality-cache-" + safe + ".json"
	}
	raw, err := os.ReadFile(filepath.Join(home, "token-optimizer", name))
	if err != nil {
		return false, true // any error: normal
	}
	if !checkpoint.BytesValidUTF8(raw) {
		return false, true // UnicodeDecodeError: normal
	}
	// The cache can be close to 1 MB and only fill_pct is read: when Loads
	// would take its fast path, only that value is built (the same value
	// Loads holds there; a root that is no object reads as a missing key,
	// which ends the same way). Anything else goes through Loads as before.
	text := string(raw)
	fv, _, decided := pyx.JSONFastValueAt(text, "fill_pct")
	if !decided {
		parsed, err := pyx.Loads(text)
		if err == pyx.ErrPyJSONUnsure {
			return false, false
		}
		obj, isObj := parsed.(pyx.Dict)
		if err != nil || !isObj {
			return false, true
		}
		fv, _ = pyx.DictGet(obj, "fill_pct")
	}
	if !pyx.TruthyAny(fv) {
		return false, true // 0
	}
	switch x := fv.(type) {
	case bool:
		return false, true // 1.0
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			return false, true // OverflowError: normal
		}
		return f >= 90, true
	case float64:
		return x >= 90, true // inf is a float literal Python reads too
	case string:
		return false, false // float(str)
	}
	return false, true // list / object: TypeError
}

// prrContextIgnored is _is_contextignored: hit=true when a pattern of the
// project or home .contextignore matches the path; ok=false when a pattern
// file or the match cannot be judged exactly.
func prrContextIgnored(filePath string) (hit, ok bool) {
	var patterns []string
	read := func(p string) bool {
		st, err := os.Stat(p)
		if err != nil {
			return true // exists() is False
		}
		if st.IsDir() {
			return true // read_text raises OSError, which is swallowed
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return true
		}
		if !checkpoint.BytesValidUTF8(data) {
			return false // UnicodeDecodeError is not swallowed
		}
		for _, line := range pyx.SplitLines(string(data)) {
			line = pyx.StripSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				patterns = append(patterns, line)
			}
		}
		return true
	}
	if !read(".contextignore") {
		return false, false
	}
	home, hok := platform.ClaudeHome()
	if !hok {
		return false, false
	}
	if !read(filepath.Join(home, ".contextignore")) {
		return false, false
	}
	if len(patterns) > 200 {
		patterns = patterns[:200]
	}
	name := codesum.PrrBaseName(filePath)
	for _, pat := range patterns {
		m1, ok1 := posttool.Fnmatch(filePath, pat)
		if !ok1 {
			return false, false
		}
		if m1 {
			return true, true
		}
		m2, ok2 := posttool.Fnmatch(name, pat)
		if !ok2 {
			return false, false
		}
		if m2 {
			return true, true
		}
	}
	return false, true
}

var prrBinaryExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true, ".ico": true, ".webp": true, ".svg": true,
	".pdf": true, ".wasm": true, ".zip": true, ".tar": true, ".gz": true, ".bz2": true, ".7z": true, ".rar": true,
	".exe": true, ".dll": true, ".so": true, ".dylib": true, ".o": true, ".a": true,
	".mp3": true, ".mp4": true, ".wav": true, ".avi": true, ".mov": true, ".mkv": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true, ".eot": true,
	".pyc": true, ".pyo": true, ".class": true, ".jar": true,
	".sqlite": true, ".db": true, ".sqlite3": true,
}

// prrBinaryFinding is detectors.pdf_ingestion.detect_pdf_ingestion_inline;
// the message is read_cache's context line.
func prrBinaryFinding(filePath, ext string, size int64) (msg string, tokens int64, found bool) {
	media := map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true, ".webp": true}
	docs := map[string]bool{".pdf": true, ".docx": true, ".xlsx": true, ".pptx": true}
	if !media[ext] && !docs[ext] || size < 1024 {
		return "", 0, false
	}
	sizeMB := float64(size) / (1024 * 1024)
	tpm := 1500.0
	if docs[ext] {
		tpm = 2500
	}
	est := int64(sizeMB * tpm)
	suggestion := "Consider extracting text content first, or describe what you need from this file."
	if ext == ".pdf" {
		suggestion = "Extract text first (`pdftotext`), read specific pages (pages: param), or summarize externally."
	}
	msg = "[Token Optimizer] " + redact.SafePath(codesum.PrrBaseName(filePath)) + " is a " + ext + " file (" +
		strconv.FormatFloat(sizeMB, 'f', 1, 64) + "MB, ~" + codemap.PrrThousands(est) + " estimated tokens). " + suggestion
	return msg, est, true
}

func prrDecisionExtra(mode, language string, eligible bool, reasonCode string, offset, limit int64, replType any,
	fileTokens, replTokens, netSaved int64, fp any, repeat int64, saveCtx bool, confidence *float64) pyx.Dict {
	o := pyx.Dict{
		{K: "mode", V: mode}, {K: "actual_substitution", V: false}, {K: "eligible", V: eligible}, {K: "language", V: language},
		{K: "reason_code", V: reasonCode}, {K: "offset", V: offset}, {K: "limit", V: limit}, {K: "replacement_type", V: replType},
		{K: "file_tokens_est", V: fileTokens}, {K: "replacement_tokens_est", V: replTokens}, {K: "net_saved_tokens_est", V: netSaved},
		{K: "replacement_fingerprint", V: fp}, {K: "repeat_replacement_count", V: repeat},
		{K: "save_hook_additional_context_enabled", V: saveCtx},
	}
	if confidence != nil {
		o = append(o, pyx.DictItem{K: "confidence", V: *confidence})
	}
	return o
}

// ---- the store view --------------------------------------------------------------

func prrNoTable(err error) bool { return err != nil && strings.Contains(err.Error(), "no such table") }

// prrReadView looks at the session store without creating or changing it.
func prrReadView(path, filePath string) (*checkpoint.PrrView, bool) {
	v := &checkpoint.PrrView{}
	db, exists := platform.SQLConnectRO(path, 50*time.Millisecond)
	if !exists {
		return v, !platform.IsFileFollow(path)
	}
	defer db.Close()
	v.Exists = true
	// claim_hint_follow credits an uncredited hint of THIS file served in the last 4 hours.
	row, err := db.QueryRow("SELECT 1 FROM hint_serves WHERE credited = 0 AND served_at >= ? LIMIT 1", platform.Now()-4*60*60)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	var hintOK bool
	if v.Hint, v.HintKeys, hintOK = prrHintMatch(db, filePath, row != nil); !hintOK {
		return nil, false
	}
	row, err = db.QueryRow("SELECT value FROM session_meta WHERE key = ?", "compact_scan_cursor")
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	if row != nil {
		v.Cursor, v.HaveCursor = row[0], true
	}
	row, err = db.QueryRow("SELECT value FROM session_meta WHERE key = ?", "reset_epoch")
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	if row != nil && row[0] != nil {
		switch x := row[0].(type) {
		case string:
			n, ok := platform.PyParseIntStr(x)
			if !ok {
				return nil, false // a corrupt epoch: the guarded write drops
			}
			v.Epoch = n
		case int64:
			v.Epoch = x
		default:
			return nil, false
		}
	}
	m, err := db.QueryRowMap("SELECT * FROM file_reads WHERE file_path = ?", filePath)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	v.Entry = m
	m, err = db.QueryRowMap("SELECT * FROM cached_content WHERE file_path = ?", filePath)
	if err != nil && !prrNoTable(err) {
		return nil, false
	}
	v.Cached = m
	return v, true
}

// prrEntryFromRow is get_file_entry + _ensure_entry_defaults for a row whose
// columns hold what the schema says; ok=false otherwise.
func prrEntryFromRow(row map[string]any) (*checkpoint.PrrEntry, bool) {
	e := &checkpoint.PrrEntry{}
	iv := func(k string, nullOK bool) (int64, bool) {
		switch x := row[k].(type) {
		case int64:
			return x, true
		case nil:
			return 0, nullOK
		}
		return 0, false
	}
	sv := func(k string, nullOK bool) (string, bool) {
		switch x := row[k].(type) {
		case string:
			return x, true
		case nil:
			return "", nullOK
		}
		return "", false
	}
	var ok bool
	if e.MtimeNS, ok = iv("mtime_ns", false); !ok {
		return nil, false
	}
	if e.SizeBytes, ok = iv("size_bytes", false); !ok {
		return nil, false
	}
	if e.TokensEst, ok = iv("tokens_est", false); !ok {
		return nil, false
	}
	if e.ReadCount, ok = iv("read_count", false); !ok {
		return nil, false
	}
	if e.Repeat, ok = iv("repeat_replacement_count", true); !ok {
		return nil, false
	}
	if e.DeltaDebit, ok = iv("delta_debit_tokens", true); !ok {
		return nil, false
	}
	switch x := row["content_hash"].(type) {
	case nil:
	case string:
		e.ContentHash = x
	default:
		return nil, false
	}
	switch x := row["last_access"].(type) {
	case float64:
		e.LastAccess = x
	case int64:
		e.LastAccess = float64(x)
	default:
		return nil, false
	}
	switch x := row["last_structure_confidence"].(type) {
	case float64:
		e.StructConf = x
	case int64:
		e.StructConf = float64(x)
	case nil:
	default:
		return nil, false
	}
	if e.Fingerprint, ok = sv("last_replacement_fingerprint", false); !ok {
		return nil, false
	}
	if e.ReplType, ok = sv("last_replacement_type", false); !ok {
		return nil, false
	}
	if e.StructReason, ok = sv("last_structure_reason", false); !ok {
		return nil, false
	}
	if e.LastToolUseID, ok = sv("last_tool_use_id", true); !ok {
		return nil, false
	}
	switch x := row["ranges_seen"].(type) {
	case string:
		if x != "" {
			v, err := pyx.Loads(x)
			if err == pyx.ErrPyJSONUnsure {
				return nil, false
			}
			if err == nil {
				list, isList := v.([]any)
				if !isList {
					return nil, false
				}
				for _, item := range list {
					pair, isPair := item.([]any)
					if !isPair || len(pair) != 2 {
						return nil, false
					}
					a, ok1 := pair[0].(json.Number)
					b, ok2 := pair[1].(json.Number)
					if !ok1 || !ok2 || !pyx.NumberIsInt(a) || !pyx.NumberIsInt(b) {
						return nil, false
					}
					ai, err1 := strconv.ParseInt(pyx.IntRepr(a), 10, 64)
					bi, err2 := strconv.ParseInt(pyx.IntRepr(b), 10, 64)
					if err1 != nil || err2 != nil {
						return nil, false
					}
					e.Ranges = append(e.Ranges, [2]int64{ai, bi})
				}
			}
		}
	default:
		return nil, false
	}
	return e, true
}

func rangesJSON(e *checkpoint.PrrEntry) string {
	list := make([]any, 0, len(e.Ranges))
	for _, r := range e.Ranges {
		list = append(list, []any{r[0], r[1]})
	}
	return pyx.Dumps(list, true, false)
}

// resetReplacement is _reset_replacement_state.
func resetReplacement(e *checkpoint.PrrEntry) {
	e.Fingerprint, e.ReplType, e.Repeat, e.StructReason, e.StructConf = "", "", 0, "", 0.0
}

// ---- the plan --------------------------------------------------------------------

func prrHookContextSaved() bool {
	v := strings.ToLower(pyx.StripSpace(os.Getenv("CLAUDE_CODE_SAVE_HOOK_ADDITIONAL_CONTEXT")))
	switch v {
	case "", "0", "false", "no":
		return false
	}
	return true
}

// prrPlan decides; nil means "hand off" (codemap.PrrWhy says why).
func prrPlan(data []byte) *checkpoint.PrrJob {
	if !platform.LocalHost() {
		return prrNo("not_local")
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		return prrNo("snap_dir")
	}
	disabled, ok := prrDisabled(snap)
	if !ok {
		return prrNo("config")
	}
	if disabled {
		return &checkpoint.PrrJob{Kind: prrNoop}
	}
	mode, ok := prrMode()
	if !ok {
		return prrNo("mode")
	}
	in, ok := platform.ParsePayload(data)
	if !ok {
		return prrNo("payload")
	}
	if len(in) == 0 {
		return &checkpoint.PrrJob{Kind: prrNoop}
	}
	if tn, isStr := in["tool_name"].(string); !isStr || tn != "Read" {
		if pyx.PyTruthy(in["tool_name"]) {
			if !isStr {
				return prrNo("tool_name") // json.dumps of a non-str name
			}
			return &checkpoint.PrrJob{Kind: prrNoop, Snap: snap, UnexpectedTool: tn} // _log_unexpected_tool
		}
		return &checkpoint.PrrJob{Kind: prrNoop}
	}
	critical, ok := prrPressureCritical(in)
	if !ok {
		return prrNo("pressure")
	}
	if critical {
		return &checkpoint.PrrJob{Kind: prrSuppress, StderrLine: "[Token Optimizer] Suppressed read_cache (context pressure: critical)\n"}
	}

	// handle_read
	sessionStr, ok1 := pyx.StrOrEmpty(in, "session_id")
	agentStr, ok2 := pyx.StrOrEmpty(in, "agent_id")
	toolUseStr, ok3 := pyx.StrOrEmpty(in, "tool_use_id")
	if !ok1 || !ok2 || !ok3 {
		return prrNo("payload")
	}
	job := &checkpoint.PrrJob{Snap: snap, Fun: newPrrFunnel(sessionStr, agentStr, toolUseStr, mode), ParentSID: sessionStr, ToolUseID: toolUseStr}

	var ti map[string]any
	if tiV, present := in["tool_input"]; !present {
		ti = map[string]any{}
	} else if m, isMap := tiV.(map[string]any); isMap {
		ti = m
	} else {
		return prrNo("tool_input") // AttributeError
	}
	rawV := ti["file_path"]
	if !pyx.PyTruthy(rawV) {
		job.Kind = prrNoop
		return job
	}
	raw, isStr := rawV.(string)
	if !isStr {
		return prrNo("tool_input")
	}
	filePath, ok := platform.ResolveExisting(raw)
	if !ok {
		filePath, ok = posttool.PrrResolveMissing(raw) // prr_gone.go: a file that is not there (any more)
	}
	if !ok {
		return prrNo("path")
	}
	sid, ok := prrStoreID(in)
	if !ok {
		return prrNo("session_id")
	}
	offset, ok1 := prrIntArg(ti["offset"])
	limit, ok2 := prrIntArg(ti["limit"])
	if !ok1 || !ok2 {
		return prrNo("range")
	}
	ext, ok := codesum.PrrSuffix(filePath)
	if !ok {
		return prrNo("suffix")
	}
	language, ok := posttool.StructureLanguage(filePath)
	if !ok {
		return prrNo("suffix")
	}
	saveCtx := prrHookContextSaved()

	job.FilePath, job.SessionID = filePath, sid
	if hit, ok := prrContextIgnored(filePath); !ok {
		return prrNo("contextignore")
	} else if hit {
		// A fully denied read: the file's tokens are saved (0 when it cannot be stat'ed).
		job.Kind = prrContextBlock
		exit(job.Fun, "contextignore")
		var tokens int64
		if st, err := os.Stat(filePath); err == nil {
			tokens = codemap.PtTokensFromBytes(st.Size())
		}
		name := redact.SafePath(codesum.PrrBaseName(filePath))
		sv, ok := codemap.PrrPlanSavings("contextignore_block", tokens, sid, name)
		if !ok {
			return nil
		}
		job.Savings = sv
		job.DecName, job.DecReason = "block", "contextignore"
		job.Decision = prrDecisionExtra(mode, language, false, "contextignore", offset, limit, nil, tokens, 0, tokens, nil, 0, saveCtx, nil)
		job.StdoutJSON = prrDenyJSON("Blocked by .contextignore: "+name, "")
		if !prrNeedRedaction(job) { // _emit_pretool_response loads the custom redaction state
			return nil
		}
		return job
	}

	if prrBinaryExts[ext] {
		job.Kind = prrBinary
		exit(job.Fun, "binary")
		st, err := os.Stat(filePath)
		if err != nil {
			return job
		}
		msg, tokens, found := prrBinaryFinding(filePath, ext, st.Size())
		if !found {
			return job
		}
		job.DecName, job.DecReason = "allow", "binary_ingestion_warning"
		job.Decision = prrDecisionExtra(mode, language, false, "binary_ingestion", offset, limit, nil, tokens, 0, 0, nil, 0, saveCtx, nil)
		job.StdoutJSON = pyx.Dumps(pyx.Dict{{K: "hookSpecificOutput", V: pyx.Dict{{K: "hookEventName", V: "PreToolUse"}, {K: "additionalContext", V: msg}}}}, true, false)
		if !prrNeedRedaction(job) { // _emit_pretool_response loads the custom redaction state
			return nil
		}
		return job
	}

	// _codemap("note_read"): a pending code-map lookup records the read.
	note, ok := prrPlanCodemap(snap, filePath)
	if !ok {
		return prrNo("codemap_pending")
	}
	job.Codemap = note
	if !store.PtSessionIDOK(sid) {
		return prrNo("session_id")
	}
	return prrPlanStore(job, in, mode, language, saveCtx, filePath, sid, offset, limit, toolUseStr)
}

// prrStoreID is str(agent_id or session_id or "unknown").
func prrStoreID(in map[string]any) (string, bool) {
	for _, k := range []string{"agent_id", "session_id"} {
		if v := in[k]; pyx.PyTruthy(v) {
			s, ok := pyx.StrScalar(v)
			return s, ok
		}
	}
	return "unknown", true
}

func prrNeedRedaction(job *checkpoint.PrrJob) bool {
	job.NeedStat = true
	if !redact.StatusSure() {
		codemap.PrrHandOff(redact.StatusWhy())
		return false
	}
	return true
}

func prrPlanStore(job *checkpoint.PrrJob, in map[string]any, mode, language string, saveCtx bool, filePath, sid string, offset, limit int64, toolUseID string) *checkpoint.PrrJob {
	job.Kind = prrStoreRun
	job.Sid = sid
	store := store.NewPtStore(job.Snap, sid)
	view, ok := prrReadView(store.DbPath, filePath)
	if !ok {
		return prrNo("store_view")
	}
	if view.Hint && !prrPlanHint(job, view, filePath) { // claim_hint_follow (prr_hint.go)
		return nil
	}
	// Compaction scan and the reset a boundary triggers (prr_compact.go).
	transcript := ""
	if tv := in["transcript_path"]; pyx.PyTruthy(tv) {
		var isStr bool
		transcript, isStr = tv.(string)
		if !isStr {
			return prrNo("transcript")
		}
		cursor, found, ok := checkpoint.PrrScanCompaction(view.Cursor, view.HaveCursor, transcript)
		if !ok {
			return prrNo("compact_scan")
		}
		job.Cursor = cursor
		job.PrevCursor, job.HadCursor = view.Cursor, view.HaveCursor
		if found {
			checkpoint.PrrPlanReset(job, view, in)
		}
	}
	// A /rewind takes earlier reads out of the conversation. The rows dropped
	// with it are recognised by the last read of this file; a subagent has its
	// own transcript and cannot be rewound.
	if last, _ := view.Entry["last_tool_use_id"].(string); last != "" && last != toolUseID &&
		transcript != "" && !pyx.PyTruthy(in["agent_id"]) {
		switch rewound, known := checkpoint.Rewound(transcript, last); {
		case rewound:
			checkpoint.PrrPlanReset(job, view, in)
		case !known:
			view.Entry = nil // nothing proves the model still has it: a first read
		}
	}
	job.Epoch = view.Epoch

	delta, ok := codemap.PtV5Flag("v5_delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", true)
	if !ok {
		return prrNo("flag")
	}
	now := platform.Now()
	st, err := os.Stat(filePath)
	if err != nil {
		return prrPlanGone(job, view, mode, language, saveCtx, filePath, offset, limit, toolUseID) // prr_gone.go
	}

	if view.Entry == nil {
		return prrPlanFirst(job, mode, language, saveCtx, filePath, offset, limit, toolUseID, delta, st, now)
	}
	e, ok := prrEntryFromRow(view.Entry)
	if !ok {
		return prrNo("entry_shape")
	}
	job.Fun.State = prrBoolp(true)
	// A repeated tool-use id is the same call, not a reread.
	if toolUseID != "" && e.LastToolUseID == toolUseID {
		job.Op = prrOpDuplicate
		job.ExitName = "duplicate_tool_use"
		job.DecName, job.DecReason = "allow", "same_tool_use_id"
		job.Decision = prrDecisionExtra(mode, language, false, "same_tool_use_id", offset, limit, nil, e.TokensEst, 0, 0, nil, 0, saveCtx, nil)
		return job
	}
	e.LastToolUseID = toolUseID

	mtimeMatch := e.MtimeNS == st.ModTime().UnixNano()
	sizeMatch := e.SizeBytes == st.Size()
	covered := rangesCover(e.Ranges, offset, limit)
	job.Fun.Mtime, job.Fun.Size, job.Fun.Covered = prrBoolp(mtimeMatch), prrBoolp(sizeMatch), prrBoolp(covered)
	postDelta := mtimeMatch && sizeMatch && e.ReplType == posttool.ReplDeltaServed
	if !(mtimeMatch && sizeMatch && covered) || postDelta {
		return prrPlanChanged(job, view, e, mode, language, saveCtx, filePath, offset, limit, delta, st, mtimeMatch, sizeMatch, postDelta, now)
	}
	return prrPlanRedundant(job, e, mode, language, saveCtx, filePath, offset, limit, st, now)
}

// rangesCover reports whether the line ranges the model was shown (recorded by
// posttool from the delivered results) hold the requested one. No range on
// record means nothing is known to have been shown.
func rangesCover(ranges [][2]int64, offset, limit int64) bool {
	start := max(offset, 1)
	for _, r := range ranges {
		if r == ([2]int64{}) {
			return true
		}
		if start < max(r[0], 1) {
			continue
		}
		if r[1] == 0 || limit > 0 && start+limit <= max(r[0], 1)+r[1] {
			return true
		}
	}
	return false
}

// prrPlanFirst is the entry-is-None branch of _handle_read_impl.
func prrPlanFirst(job *checkpoint.PrrJob, mode, language string, saveCtx bool, filePath string, offset, limit int64, toolUseID string, delta bool, st os.FileInfo, now float64) *checkpoint.PrrJob {
	job.Fun.State = prrBoolp(false)
	exit(job.Fun, "first_read")
	job.Op = prrOpFirst
	tokens := codemap.PtTokensFromBytes(st.Size())
	// No range yet: posttool records it when the result is delivered.
	e := &checkpoint.PrrEntry{MtimeNS: st.ModTime().UnixNano(), SizeBytes: st.Size(), TokensEst: tokens,
		ReadCount: 1, LastAccess: now, LastToolUseID: toolUseID}
	size := st.Size()
	var deltaContent, cachedContent *string // delta_content and entry["cached_content"]
	if delta && offset == 0 && limit == 0 && posttool.DeltaEligible(filePath) {
		fc, fst, ok := posttool.TextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		deltaContent = &fc
		size = fst.Size()
		tokens = codemap.PtTokensFromBytes(fst.Size())
		e.MtimeNS, e.SizeBytes, e.TokensEst = fst.ModTime().UnixNano(), fst.Size(), tokens
		if len(fc) <= posttool.MaxContentCacheBytes {
			if !prrNeedRedaction(job) {
				return nil
			}
			safe, ok := redact.Credentials(fc, false)
			if !ok {
				return prrNo(redact.RefusalTag())
			}
			cachedContent = &safe
			e.ContentHash = analytics.PtSHA256Hex(safe)
			job.CacheOp, job.CacheText, job.CacheHash = prrCacheFirstDo, safe, analytics.PtSHA256Hex(safe)
		}
	}
	resetReplacement(e)
	job.Entry = e
	// _try_big_noncode_read: default off; on, a 40 KiB..10 MiB whole-file read may be previewed.
	big, ok := codemap.PtV5Flag("v5_big_noncode_read", "TOKEN_OPTIMIZER_BIG_NONCODE_READ", false)
	if !ok {
		return prrNo("flag")
	}
	if big && (mode == "soft_block" || mode == "block") && offset == 0 && limit == 0 && size >= 40*1024 && size <= 10*1024*1024 {
		// The archive is written first; the run serves the preview or falls through
		// to the first-read compress path planned below (prr_bignoncode.go).
		if !prrPlanBig(job, e, mode, saveCtx, filePath, offset, limit, size, cachedContent, deltaContent) {
			return nil
		}
	}
	// _first_read_compress: a structure-supported whole file of 16 KiB..2 MiB is summarized.
	shadow, ok := codemap.PtV5Flag("v5_first_read_shadow", "TOKEN_OPTIMIZER_FIRST_READ_SHADOW", true)
	if !ok {
		return prrNo("flag")
	}
	if shadow && offset == 0 && limit == 0 && size >= 16*1024 && size <= 2*1024*1024 {
		supported, ok := codesum.PrrStructureSupported(filePath)
		if !ok {
			return prrNo("structure_support")
		}
		if supported {
			// entry.get("cached_content") or delta_content, else the file read afresh
			var content *string
			switch {
			case cachedContent != nil && *cachedContent != "":
				content = cachedContent
			case deltaContent != nil && *deltaContent != "":
				content = deltaContent
			}
			if !prrPlanShadow(job, content, filePath, language, size, toolUseID) {
				return nil
			}
		}
	}
	job.DecName, job.DecReason = "allow", "first_read"
	job.Decision = prrDecisionExtra(mode, language, false, "first_read", offset, limit, nil, tokens, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrOldRowClean is `_redact_for_storage(old_content) == old_content`: the
// cached row is one the redactor leaves as it is. A legacy raw row (written
// before rows were redacted) or one the redactor cannot check is not.
func prrOldRowClean(oldContent string) bool {
	safe, ok := redact.Credentials(oldContent, false)
	return ok && safe == oldContent
}

// prrPlanChanged is the metadata_or_range branch.
func prrPlanChanged(job *checkpoint.PrrJob, view *checkpoint.PrrView, e *checkpoint.PrrEntry, mode, language string, saveCtx bool, filePath string, offset, limit int64,
	delta bool, st os.FileInfo, mtimeMatch, sizeMatch, postDelta bool, now float64) *checkpoint.PrrJob {
	exit(job.Fun, "metadata_or_range")
	job.Op = prrOpChanged
	cur := st
	whole := offset == 0 && limit == 0
	// Only content the model holds in full can anchor a diff: a delivered whole
	// read, or its own edit of one.
	// (The cached text is that content only while the row carries its hash.)
	anchored := (rangesCover(e.Ranges, 0, 0) || e.ReplType == posttool.ReplEditRefresh) &&
		view.Cached != nil && view.Cached["content_hash"] == e.ContentHash
	oldHash, oldContent := "", ""
	if delta && view.Cached != nil {
		h, hok := view.Cached["content_hash"].(string)
		c, cok := view.Cached["content"].(string)
		if !hok || !cok {
			return prrNo("cached_shape")
		}
		oldHash, oldContent = h, c
	}
	cacheAfter := false
	if delta && whole && !mtimeMatch && oldHash != "" && oldContent != "" && posttool.DeltaEligible(filePath) {
		fc, fst, ok := posttool.TextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		cur = fst
		if !prrNeedRedaction(job) {
			return nil
		}
		safe, ok := redact.Credentials(fc, false)
		if !ok {
			return prrNo(redact.RefusalTag())
		}
		if newHash := analytics.PtSHA256Hex(safe); newHash != oldHash {
			if len(safe) <= posttool.MaxContentCacheBytes {
				job.CacheOp, job.CacheText, job.CacheHash = prrCacheAfter, safe, newHash
			} else {
				job.CacheOp = prrCacheClear
			}
			cacheAfter = true
			// A redacted snapshot cannot safely describe a raw file change, and a
			// legacy raw row (one the redactor would still change, or cannot
			// check) is never diffed: the host does the full read.
			if anchored && safe == fc && !strings.Contains(oldContent, "[CREDENTIAL REDACTED:") && prrOldRowClean(oldContent) {
				name := redact.SafePath(codesum.PrrBaseName(filePath))
				if d := prrComputeDelta(oldContent, safe, name); d != nil {
					oldTokens, deltaTokens := pyx.EstimateTokens(fc), pyx.EstimateTokens(d.text)
					// a diff no smaller than the file would cost more than a full re-read
					if deltaTokens < oldTokens && len(d.text) < len(fc) {
						return prrPlanDeltaServe(job, e, d, mode, language, saveCtx, filePath, offset, limit, cur, newHash, name, oldTokens, deltaTokens, now)
					}
				}
			}
		}
	}
	fileChanged := !(mtimeMatch && sizeMatch)
	reason := "new_range"
	switch {
	case fileChanged:
		reason = "file_modified"
	case postDelta:
		reason = "post_delta_reread"
	}
	e.MtimeNS, e.SizeBytes = cur.ModTime().UnixNano(), cur.Size()
	// This read adds its own range once it is delivered (posttool). A full read
	// the host still owes after a diff stays owed until then.
	if fileChanged || whole {
		e.Ranges = nil
	}
	if fileChanged && !cacheAfter {
		e.ContentHash = nil // the cached text is of an older version
	}
	e.TokensEst = codemap.PtTokensFromBytes(cur.Size())
	e.ReadCount++
	e.LastAccess = now
	if !cacheAfter && delta && whole {
		// the elif chain: a cached row that already carries the entry's hash needs nothing
		match := view.Cached != nil && e.ContentHash != nil && view.Cached["content_hash"] == e.ContentHash
		if !match && posttool.DeltaEligible(filePath) {
			// current_stat is reassigned here, but the entry already holds the old one
			fc, _, ok := posttool.TextRead(filePath)
			if !ok {
				return prrNo("read")
			}
			if len(fc) <= posttool.MaxContentCacheBytes {
				if !prrNeedRedaction(job) {
					return nil
				}
				safe, ok := redact.Credentials(fc, false)
				if !ok {
					return prrNo(redact.RefusalTag())
				}
				job.CacheOp, job.CacheText, job.CacheHash = prrCacheReread, safe, analytics.PtSHA256Hex(safe)
				e.ContentHash = job.CacheHash
			}
		}
	}
	if reason == "post_delta_reread" && whole && e.DeltaDebit > 0 {
		// emit_reread_debit: the host paid the full read the delta was meant to avoid
		if !quality.PtCompressionLogSure() {
			return prrNo("redact")
		}
		name := redact.SafePath(codesum.PrrBaseName(filePath))
		debit := e.DeltaDebit
		e.DeltaDebit = 0
		sv, ok := codemap.PrrPlanSavings("delta_read_reread", debit, job.Sid, name+": full reread after delta")
		if !ok {
			return nil
		}
		job.DebitSav = sv
		job.DebitEv = &checkpoint.PtCompressionEvent{Feature: "delta_read_reread", SessionID: job.Sid, CommandPattern: "Read:" + name, Tier: "measured",
			Verified: true, QualityPreserved: true, Detail: "full reread after delta", CompressedTokens: debit}
	}
	// A slice neither pays the owed full read nor takes the model's own edit away.
	keep := ""
	if !whole && !fileChanged && (e.ReplType == posttool.ReplDeltaServed || e.ReplType == posttool.ReplEditRefresh) {
		keep = e.ReplType
	}
	resetReplacement(e)
	e.ReplType = keep
	job.Entry = e
	job.DecName, job.DecReason = "allow", reason
	job.Decision = prrDecisionExtra(mode, language, false, reason, offset, limit, nil, e.TokensEst, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrPlanDeltaServe is delta_serve.serve_delta: the changed file is answered
// with its compact diff; the row keeps its ranges and token estimate and is
// marked delta_served so the next read reaches the host.
func prrPlanDeltaServe(job *checkpoint.PrrJob, e *checkpoint.PrrEntry, d *prrDeltaResult, mode, language string, saveCtx bool, filePath string, offset, limit int64,
	cur os.FileInfo, newHash, name string, oldTokens, deltaTokens int64, now float64) *checkpoint.PrrJob {
	if !quality.PtCompressionLogSure() {
		return prrNo("redact")
	}
	net := max(0, oldTokens-deltaTokens)
	e.MtimeNS, e.SizeBytes = cur.ModTime().UnixNano(), cur.Size()
	e.ContentHash = newHash
	e.DeltaDebit = net
	e.ReadCount++
	e.LastAccess = now
	resetReplacement(e)
	e.ReplType = posttool.ReplDeltaServed
	detail := "+" + strconv.Itoa(d.added) + "/-" + strconv.Itoa(d.removed)
	sv, ok := codemap.PrrPlanSavings("delta_read", net, job.Sid, name+":"+detail)
	if !ok {
		return nil
	}
	job.Op = prrOpDelta
	job.Entry = e
	job.Savings = sv
	job.Comp = &checkpoint.PtCompressionEvent{Feature: "delta_read", SessionID: job.Sid, CommandPattern: "Read:" + name, Tier: "measured",
		Verified: true, QualityPreserved: true, Detail: detail, OriginalTokens: oldTokens, CompressedTokens: deltaTokens}
	job.DecName, job.DecReason = "block", "delta_read_"+strconv.FormatInt(e.ReadCount, 10)
	job.Decision = prrDecisionExtra(mode, language, true, "delta_diff", offset, limit, "delta", oldTokens, deltaTokens, net,
		newHash[:16], 0, saveCtx, nil)
	job.Decision = quality.JsonObjSet(job.Decision, "actual_substitution", true)
	job.StdoutJSON = prrDenyJSON(name+" was edited; showing diff (+"+strconv.Itoa(d.added)+"/-"+strconv.Itoa(d.removed)+
		" lines) instead of full re-read. If the host refuses Edit because no full Read succeeded, read the file once more.", d.text)
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}

// prrPlanRedundant is the unchanged-and-covered branch.
func prrPlanRedundant(job *checkpoint.PrrJob, e *checkpoint.PrrEntry, mode, language string, saveCtx bool, filePath string, offset, limit int64, st os.FileInfo, now float64) *checkpoint.PrrJob {
	e.ReadCount++
	e.LastAccess = now
	tokens := e.TokensEst
	var summary *codesum.PrrSummary
	reason := "unsupported_language"
	eligible := false
	// A summary of the whole file never answers a request for some of its lines:
	// the denials below point at a ranged Read as the way to the full text.
	whole := offset == 0 && limit == 0
	if !whole {
		reason = "partial_range_not_supported"
	}
	supported, ok := codesum.PrrStructureSupported(filePath)
	if !ok {
		return prrNo("structure_support")
	}
	if supported && whole {
		content, _, ok := posttool.TextRead(filePath)
		if !ok {
			return prrNo("read")
		}
		summary, ok = codesum.PrrSummarize(filePath, content, offset, limit, tokens, int64(len(content)))
		if !ok {
			return prrNo("structure_parse")
		}
		reason = summary.Reason
		if summary.Eligible {
			switch {
			case summary.Confidence < 0.75:
				reason = "low_confidence"
			case saveCtx && pyx.RuneLen(summary.Text) > prrStrictCap(summary):
				reason = "hook_context_cap"
			default:
				eligible = true // _summarize_redundant_read says "ok"
			}
		}
	}
	structure(job.Fun, eligible, reason)
	name := redact.SafePath(codesum.PrrBaseName(filePath)) // shown and logged redacted
	readReason := "redundant_read_" + strconv.FormatInt(e.ReadCount, 10)
	// codemap_reread.try_outline can serve an outline for a declined summary.
	if !eligible {
		maxContext := 2600
		if saveCtx {
			maxContext = 1000
		}
		if served := codemap.TryOutline(filePath, e, offset, limit, tokens, reason, mode, st, maxContext); served != nil {
			return prrPlanOutlineDeny(job, e, served, mode, language, saveCtx, offset, limit, tokens, readReason)
		}
	}
	conf := 0.0
	var replType, fp any
	var replTokens int64
	if summary != nil {
		conf, replType, fp, replTokens = summary.Confidence, summary.ReplacementType, summary.Fingerprint, summary.Tokens
	}
	switch {
	case mode == "shadow" || mode == "warn" || !whole || (mode == "soft_block" && !eligible):
		exit(job.Fun, "nonblocking")
		job.Op = prrOpNonblocking
		decision := "allow"
		if mode == "warn" {
			decision = "warn"
		}
		e.StructReason, e.StructConf = reason, conf
		job.Entry = e
		job.DecName, job.DecReason = decision, readReason
		job.Decision = prrDecisionExtra(mode, language, eligible, reason, offset, limit, replType, tokens, replTokens,
			max(0, tokens-replTokens), fp, 0, saveCtx, &conf)
		return job
	case eligible:
		return prrPlanStructureDeny(job, e, summary, mode, language, saveCtx, filePath, offset, limit, tokens, name, readReason)
	}
	// mode == "block", no structure map: the whole re-read is blocked (the escape
	// hatch counts denials in memory only, so it never lets a read through here)
	job.Op = prrOpBlock
	job.Entry = e
	netSaved := max(0, tokens-10)
	sv, ok := codemap.PrrPlanSavings("redundant_block", netSaved, job.Sid, name+":"+readReason)
	if !ok {
		return nil
	}
	job.Savings = sv
	job.DecName, job.DecReason = "block", readReason
	job.Decision = prrDecisionExtra(mode, language, false, reason, offset, limit, nil, tokens, 10, netSaved, nil, 0, saveCtx, &conf)
	job.StdoutJSON = prrDenyJSON(name+" is unchanged and already in context; redundant reread blocked. You can still Edit this file or Read a specific range.", "")
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}

// prrPlanOutlineDeny is the served code-map outline: the full re-read is denied.
func prrPlanOutlineDeny(job *checkpoint.PrrJob, e *checkpoint.PrrEntry, served *checkpoint.CmServed, mode, language string, saveCtx bool, offset, limit, tokens int64,
	readReason string) *checkpoint.PrrJob {
	exit(job.Fun, codemap.ServedType)
	job.Op = prrOpOutlineDeny
	job.Entry = e
	job.Outline = served
	job.DecName, job.DecReason = "block", readReason
	job.Decision = prrDecisionExtra(mode, language, true, codemap.ServedType, offset, limit, codemap.ServedType, tokens, served.OutlineTokens,
		max(0, tokens-served.OutlineTokens), nil, 1, saveCtx, nil)
	job.Decision = quality.JsonObjSet(job.Decision, "actual_substitution", true)
	job.StdoutJSON = prrDenyJSON(served.Reason, served.Context)
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}

// prrPlanStructureDeny is the eligible-structure branch: the re-read is denied
// and answered with the structure map (a short reason alone from the second time).
func prrPlanStructureDeny(job *checkpoint.PrrJob, e *checkpoint.PrrEntry, summary *codesum.PrrSummary, mode, language string, saveCtx bool, filePath string,
	offset, limit, tokens int64, name, readReason string) *checkpoint.PrrJob {
	// the structure-map beta telemetry logs one more row (prr_structbeta.go).
	// The flag is tri-state: a set env var decides alone, and only "beta" enables.
	// On by default in the fork (6.0.2): the substitution always runs, so its saving
	// is real and should be counted.
	var beta bool
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_STRUCTURE_MAP"); set {
		beta = strings.EqualFold(pyx.StripSpace(v), "beta")
	} else {
		var ok bool
		if beta, ok = codemap.PtV5Flag("v5_structure_map_beta", "TOKEN_OPTIMIZER_STRUCTURE_MAP", true); !ok {
			return prrNo("structure_beta")
		}
	}
	exit(job.Fun, "structure_eligible")
	repeat := int64(1)
	if summary.Fingerprint == e.Fingerprint {
		repeat = e.Repeat + 1
	}
	e.Fingerprint, e.ReplType, e.Repeat, e.StructReason, e.StructConf = summary.Fingerprint, summary.ReplacementType, repeat, "ok", summary.Confidence
	var context string
	replTokens := int64(10)
	reason := name + " is unchanged and already in context; using " + summary.ReplacementType + " view."
	if repeat == 1 {
		replTokens = summary.Tokens
		context = "[Token Optimizer] " + name + " is unchanged (already read this session).\n" +
			"Using " + summary.ReplacementType + " view (~" + codemap.PrrThousands(max(0, tokens-summary.Tokens)) + " tokens saved).\n" +
			"You can still Edit this file directly, or Read a specific range (offset/limit) for full content.\n\n" + summary.Text
		limitChars := 2600
		if saveCtx {
			limitChars = 1000
		}
		if pyx.RuneLen(context) > limitChars {
			context, replTokens = "", 10
		}
	} else {
		reason = "[Token Optimizer] " + name + " is unchanged, already in context, and was already summarized in this session. You can still Edit this file or Read a specific range."
	}
	netSaved := max(0, tokens-replTokens)
	sv, ok := codemap.PrrPlanSavings("structure_map", netSaved, job.Sid, name+":"+summary.ReplacementType+":repeat="+strconv.FormatInt(repeat, 10))
	if !ok {
		return nil
	}
	if beta {
		sb, ok := prrPlanStructBeta(job.Sid, tokens, summary, name, language, repeat)
		if !ok {
			return prrNo("structure_beta")
		}
		job.StructBeta = sb
	}
	job.Op = prrOpStructureDeny
	job.Entry = e
	job.Savings = sv
	job.DecName, job.DecReason = "block", readReason
	conf := summary.Confidence
	job.Decision = prrDecisionExtra(mode, language, true, "structure_map_repeat_"+strconv.FormatInt(repeat, 10), offset, limit,
		summary.ReplacementType, tokens, replTokens, netSaved, summary.Fingerprint, repeat, saveCtx, &conf)
	job.Decision = quality.JsonObjSet(job.Decision, "actual_substitution", true)
	job.StdoutJSON = prrDenyJSON(reason, context)
	if !prrNeedRedaction(job) {
		return nil
	}
	return job
}
