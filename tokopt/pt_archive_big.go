package main

// pt_archive_big.go: archive_result for results of 4096+ characters: Read,
// PowerShell, Bash, Agent (durability metadata only), Grep/Glob (replaced
// through builtin_tool_compress, pt_builtin.go) and MCP tools (replaced
// with a preview and pointer, the tripwire in pt_mcp.go). A Bash result
// reaches here natively only when bash_compress itself is native. The full
// redacted result goes to <snap>/tool-archive/<sid>/<key>.json plus a
// manifest line under the session lease, a tool_outputs row through the
// spool, and for large Agent/Task results an opportunity row in trends.db;
// a due retention pass runs here too (cleanupIfDue). Results over 5 MB are
// redacted whole, then cut; a result that redacts to blank is not archived.

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptArchivePreview   = 1500
	ptIndexMaxBytes    = 256 * 1024
	ptIndexMarker      = "\n[... index truncated ...]\n"
	ptAgentMinChars    = 8 * 1024
	ptAgentHeadTail    = 2000
	ptCodeCharsPerTok  = 3.3
	ptArchiveKeyMaxLen = 128
)

// ptIntEnv is archive_result._int_env.
func ptIntEnv(name string, def int64) int64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	n, valid, sure := pyx.IntStr(v)
	if valid && !sure && !strings.HasPrefix(pyx.StripSpace(v), "-") {
		return math.MaxInt64 // beyond int64: Python keeps everything, not def
	}
	if !valid || n < 0 {
		return def
	}
	return n
}

// ptSafeArchiveKey is _safe_archive_key.
func ptSafeArchiveKey(id string) string {
	if pyx.RuneLen(id) <= ptArchiveKeyMaxLen && id != "" {
		ok := true
		for i := 0; i < len(id); i++ {
			c := id[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				ok = false
				break
			}
		}
		if ok {
			return id
		}
	}
	return "h" + ptSHA256Hex(id)[:24]
}

// ptStructureLanguage is structure_map.detect_structure_language; ok=false
// when PurePath.suffix might differ from this port (a trailing dot).
func ptStructureLanguage(p string) (string, bool) {
	name := p
	seps := `/\`
	if len(name) >= 2 && name[1] == ':' {
		name = name[2:]
	}
	name = strings.TrimRight(name, seps)
	if i := strings.LastIndexAny(name, seps); i >= 0 {
		name = name[i+1:]
	}
	suffix := "" // a name ending in a dot has none (or ".", unknown either way)
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		suffix = strings.ToLower(name[i:])
	}
	switch suffix {
	case ".py":
		return "python", true
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript", true
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript", true
	case ".md":
		return "markdown", true
	case ".json":
		return "json", true
	case ".yaml", ".yml":
		return "yaml", true
	case ".toml":
		return "toml", true
	}
	return "unknown", true
}

func ptIsExtend(r rune, have bool) bool {
	if !have {
		return false
	}
	if unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
		return true
	}
	return r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF || r >= 0x1F3FB && r <= 0x1F3FF || r >= 0xE0020 && r <= 0xE007F
}

func ptIsRI(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// ptPreviewSlice is _preview_slice(text, 1500).
func ptPreviewSlice(text string) string {
	rs := []rune(text)
	end := min(ptArchivePreview, len(rs))
	for end > 0 && ptBreaksCluster(rs, end) {
		end--
	}
	return string(rs[:end])
}

// ptBoundIndex is session_store._bound_tool_output_index.
func ptBoundIndex(text string) (string, int) {
	if len(text) <= ptIndexMaxBytes {
		return text, 0
	}
	head := ptIndexMaxBytes / 2
	tailBudget := ptIndexMaxBytes - head - len(ptIndexMarker)
	h := strings.ToValidUTF8(text[:head], "")
	t := ""
	if tailBudget > 0 {
		t = strings.ToValidUTF8(text[len(text)-tailBudget:], "")
	}
	return h + ptIndexMarker + t, 1
}

// ptArchiveJob is one planned archive write.
type ptArchiveJob struct {
	sid, tool, key string
	meta           pyx.JsonObj
	safeResponse   string
	charCount      int
	tokenEst       int64
	toolType       string
	commandOrPath  string
	sourceFile     any // str or nil
	language       any
	outputHash     string
	preview        string
	insertRow      bool
	agentOrig      int64 // >0: log the agent-result opportunity
	agentWould     int64
	cleanupEvery   int64
	roots          []string
	builtin        *ptBuiltinJob // Grep/Glob: maybe_emit_builtin_replacement (pt_builtin.go)
	mcp            *ptMCPJob     // MCP tools: tripwire and updatedMCPToolOutput (pt_mcp.go)
	mcpCap         *ptCapEvent   // the mcp_cap savings row (pt_userconf.go)
	capOnly        bool          // nothing is archived, only mcpCap is logged
	truncated      bool          // cut at ptArchiveMaxSize
	noArchive      bool          // the kept part holds nothing useful: the host result stays
}

// ptKeepsContent reports whether the part an archive keeps of safe (its first
// ptArchiveMaxSize characters) holds something: not only padding, nor, when
// the text is cut, only the label ptResponseText puts before a stream
// (path_privacy.keeps_content, upstream e2bdd461).
func ptKeepsContent(safe string) bool {
	head := pyx.RuneHead(safe, ptArchiveMaxSize)
	kept := pyx.StripSpace(head)
	if kept == "" {
		return false
	}
	if len(head) == len(safe) { // not cut
		return true
	}
	return kept != "stdout:" && kept != "stderr:" && kept != "error:"
}

// ptArchiveBigPlan plans archive_result for text of 4096+ characters.
// job=nil with ok=true: archive_result returns without writing.
func ptArchiveBigPlan(in map[string]any, tool, text string, now time.Time) (*ptArchiveJob, bool) {
	tuidV, sidV := in["tool_use_id"], in["session_id"]
	if !pyx.PyTruthy(tuidV) || !pyx.PyTruthy(sidV) {
		return nil, true // "Missing tool_use_id or session_id" (quiet)
	}
	tuid, ok1 := tuidV.(string)
	sid, ok2 := sidV.(string)
	if !ok1 || !ok2 || !store.PtSessionIDOK(sid) {
		return nil, false
	}
	if redact.CustomRedactionInPlay() || !ptRedactStatusSure() {
		platform.PtHandOff(ptRedactStatusWhy())
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	// The retention pass (run by cleanupIfDue when due) walks every archive root.
	interval := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_CLEANUP_INTERVAL_SECONDS", 60)
	roots, ok := ptArchiveRoots()
	if !ok {
		return nil, false
	}
	archiveDir := filepath.Join(snap, "tool-archive", sid)
	if ast, err := os.Lstat(archiveDir); err == nil {
		if ast.Mode()&os.ModeSymlink != 0 || !ast.IsDir() {
			return nil, false
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	key := ptSafeArchiveKey(tuid)
	origChars := pyx.RuneLen(text)
	charCount, truncated := origChars, origChars > ptArchiveMaxSize
	var mcp *ptMCPJob
	var argsHash any
	if strings.Contains(tool, "__") {
		m, ok := ptPlanMCPPre(snap, in, tool, sid)
		if !ok {
			return nil, false
		}
		if m.blocked {
			// The tripwire demoted this tool: decide's writes, no archive.
			return &ptArchiveJob{mcp: m}, true
		}
		mcp, argsHash = m, m.argsHash
	}
	if truncated {
		charCount = ptArchiveMaxSize
	}
	tokenEst := int64(float64(charCount) / ptCodeCharsPerTok)
	meta := pyx.JsonObj{{K: "tool_name", V: tool}, {K: "tool_use_id", V: key}, {K: "args_hash", V: argsHash}, {K: "chars", V: charCount},
		{K: "original_chars", V: origChars}, {K: "tokens_est", V: tokenEst}, {K: "truncated", V: truncated},
		{K: "timestamp", V: redact.RdPyISOUTC(now)}, {K: "archived_from", V: "PostToolUse"}}
	if key != tuid {
		r, ok := redact.RedactCredentials(tuid, false)
		if !ok {
			return nil, false
		}
		meta = append(meta, pyx.JsonKV{K: "tool_use_id_raw", V: r})
	}
	// Redacted WHOLE (stdin bounds it), so no secret can straddle the 5 MB cut
	// made after it. Nothing useful in the part kept: the host result stays,
	// with no archive, no replacement and no savings credit.
	safe, ok := redact.RedactCredentials(text, false)
	if !ok {
		return nil, false
	}
	if !ptKeepsContent(safe) {
		return &ptArchiveJob{sid: sid, mcp: mcp, noArchive: true}, true
	}
	if truncated {
		safe = pyx.RuneHead(safe, ptArchiveMaxSize) + "\n\n[TRUNCATED at 5MB. Original size: " + strconv.Itoa(origChars) + " chars]"
		text = safe
	}
	job := &ptArchiveJob{sid: sid, tool: tool, key: key, meta: meta, safeResponse: safe, charCount: charCount,
		tokenEst: tokenEst, cleanupEvery: interval, roots: roots, mcp: mcp, truncated: truncated}
	if mcp != nil && !mcp.planReplace(snap, in, key, tuid, safe, origChars) {
		return nil, false
	}
	if tool == "Agent" || tool == "Task" {
		if origChars >= ptAgentMinChars {
			head := pyx.RuneHead(text, ptAgentHeadTail)
			stored := pyx.RuneLen(text)
			tail := ""
			if stored > ptAgentHeadTail {
				tail = pyx.RuneTail(text, ptAgentHeadTail)
			}
			orig := int64(float64(stored) / ptCodeCharsPerTok)
			would := int64(float64(pyx.RuneLen(head+tail)) / ptCodeCharsPerTok)
			if orig > 0 && would < orig {
				job.agentOrig, job.agentWould = orig, would
				if !ptCompressionLogSure() {
					return nil, false
				}
			}
		}
	}
	// The tool_outputs row (inside Python's try: any failure skips the row).
	ti := map[string]any{}
	if v, present := in["tool_input"]; present {
		d, ok := v.(map[string]any)
		if !ok {
			// .get on a non-dict raises inside Python's try: no tool_outputs row.
			if err := job.attachBuiltin(snap, in, tool, key, tuid, sid, origChars); err != nil {
				return nil, false
			}
			return job, true
		}
		ti = d
	}
	cmdV := ti["command"]
	cmd, isCmd := "", false
	if pyx.PyTruthy(cmdV) {
		s, ok := cmdV.(string)
		if !ok {
			return nil, false
		}
		cmd, isCmd = s, true
	}
	cop := tool
	if isCmd {
		cop = cmd
	} else if fv := ti["file_path"]; pyx.PyTruthy(fv) {
		s, ok := fv.(string)
		if !ok {
			return nil, false
		}
		cop = s
	}
	safeCop, ok := redact.RedactCredentials(cop, isCmd)
	if !ok {
		return nil, false
	}
	if strings.Contains(tool, "__") {
		job.toolType = "mcp"
	} else {
		job.toolType = pyx.Lower(tool)
	}
	job.commandOrPath = pyx.RuneHead(safeCop, 500)
	job.outputHash = ptSHA256Hex(pyx.RuneHead(safe, 10000))[:16]
	if fv := ti["file_path"]; pyx.PyTruthy(fv) {
		s, _ := fv.(string) // a non-str was refused above (cop) unless a command won
		if _, isStr := fv.(string); !isStr {
			return nil, false
		}
		red, ok := redact.RedactCredentials(s, false)
		if !ok {
			return nil, false
		}
		lang, ok := ptStructureLanguage(red)
		if !ok {
			return nil, false
		}
		job.sourceFile, job.language = pyx.RuneHead(red, 500), lang
	}
	job.preview = ptPreviewSlice(safe)
	job.insertRow = true
	if err := job.attachBuiltin(snap, in, tool, key, tuid, sid, origChars); err != nil {
		return nil, false
	}
	return job, true
}

var errPtHandOff = errors.New("hand off")

// attachBuiltin plans the Grep/Glob replacement tail.
func (j *ptArchiveJob) attachBuiltin(snap string, in map[string]any, tool, key, tuid, sid string, charCount int) error {
	if tool != "Grep" && tool != "Glob" {
		return nil
	}
	bj, ok := ptPlanBuiltin(snap, in, tool, key, tuid, sid, charCount)
	if !ok {
		return errPtHandOff
	}
	j.builtin = bj
	return nil
}

// ptTouch is Path.touch(mode=0o600, exist_ok=True).
func ptTouch(p string) error {
	now := time.Now()
	if err := os.Chtimes(p, now, now); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// ptUnsafeEntry: path exists and is a symlink or has more than one link.
func ptUnsafeEntry(p string) bool {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeSymlink != 0 || platform.PtNlink(p, st) > 1
}

// ptTextNewline is "\n" as a text-mode file writes it.
func ptTextNewline() string { return "\r\n" }

// run writes the archive; it returns the builtin replacement envelope ("" = none).
func (j *ptArchiveJob) run(r *ptRun) string {
	if j == nil {
		return ""
	}
	if c := j.mcpCap; c != nil {
		ptLogSavingsEvent(r.snap, "mcp_cap", c.tokens, c.sid, c.detail, c.costPerMtok)
	}
	if j.capOnly {
		return ""
	}
	if j.mcp != nil && j.mcp.runDecide(r) {
		return ""
	}
	r.redactStatus()
	archiveDir := filepath.Join(r.snap, "tool-archive", j.sid)
	// _ensure_private_archive_dir
	if st, err := os.Lstat(archiveDir); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
		return ""
	}
	if err := store.MkdirLeafMode(archiveDir, 0o700); err != nil {
		return ""
	}
	if err := os.Chmod(archiveDir, 0o700); err != nil {
		return ""
	}
	if j.noArchive {
		return ""
	}
	lock := ptArchiveSessionLease(filepath.Join(r.snap, "tool-archive"), j.sid, 0.075, false)
	if !lock.Acquire() {
		return ""
	}
	ok := func() bool {
		defer lock.Release()
		marker := filepath.Join(archiveDir, ".active")
		if err := ptTouch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(archiveDir, j.key+".json")
		if ptUnsafeEntry(entry) {
			return false
		}
		body := pyx.JsonDumps(append(append(pyx.JsonObj(nil), j.meta...), pyx.JsonKV{K: "response", V: j.safeResponse}), true, false)
		if platform.WriteStringAtomic(entry, body, 0o600) != nil {
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(archiveDir, "manifest.jsonl")
		if ptUnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyx.JsonDumps(j.meta, true, false) + ptTextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !ok {
		return ""
	}
	j.cleanupIfDue(r)
	// archive_entry_exists after the retention pass.
	est, err := os.Lstat(filepath.Join(archiveDir, j.key+".json"))
	entryExists := err == nil && est.Mode().IsRegular()
	if j.agentOrig > 0 {
		ptLogCompressionEvent(r.snap, ptCompressionEvent{feature: "agent_result_skeleton", sessionID: j.sid,
			commandPattern: "agent", tier: "opportunity", detail: "would-be head+tail; harm_proxy=39.1%",
			originalTokens: j.agentOrig, compressedTokens: j.agentWould})
	}
	if j.insertRow {
		index, idxTrunc := ptBoundIndex(j.safeResponse)
		cut := 0
		if j.truncated {
			cut = 1
		}
		s := store.NewPtStore(r.snap, j.sid)
		_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "tool_output"}, {K: "values", V: []any{
			j.key, j.tool, j.toolType, j.commandOrPath, j.outputHash, j.charCount, j.tokenEst, j.preview,
			platform.PtNow(), j.sourceFile, j.language, "PostToolUse", index, cut, idxTrunc,
		}}})
		s.Close()
	}
	if !entryExists {
		return ""
	}
	if j.mcp != nil {
		return j.mcp.run(r)
	}
	return j.builtin.run(r)
}

// cleanupIfDue is _cleanup_archives_if_due.
func (j *ptArchiveJob) cleanupIfDue(r *ptRun) {
	// A critical section only (zero wait, so no reuse window): the OS lock
	// first, the lease file for 6.0.x binaries (legacy lease: drop after 6.1).
	// The once-per-interval throttle is the .archive-cleanup.last stamp.
	lock := platform.NewPtLeaseOS(filepath.Join(r.snap, ".archive-cleanup.lease"), 0, true)
	if !lock.Acquire() {
		return
	}
	defer lock.Release()
	marker := filepath.Join(r.snap, ".archive-cleanup.last")
	if st, err := os.Stat(marker); err == nil && j.cleanupEvery > 0 &&
		platform.PtNow()-float64(st.ModTime().UnixNano())/1e9 < float64(j.cleanupEvery) {
		return
	}
	if err := store.MkdirLeafMode(filepath.Dir(marker), 0o700); err != nil {
		return
	}
	if err := ptTouch(marker); err != nil {
		return
	}
	ptCleanupOldArchives(j.roots, j.sid)
}

// ---- compression_log -----------------------------------------------------------

type ptCompressionEvent struct {
	feature, sessionID, commandPattern, tier, detail string
	originalTokens, compressedTokens                 int64
	verified, qualityPreserved                       bool
}

// ptCompressionLogSure: the redactions inside log_compression_event are
// certain (no custom patterns, status file path known).
func ptCompressionLogSure() bool { return !redact.CustomRedactionInPlay() && ptRedactStatusSure() }

// ptLogCompressionEvent is compression_log.log_compression_event with
// explicit token counts; inside a runner the row waits for the answer it is
// booked for (ptBook).
func ptLogCompressionEvent(snap string, ev ptCompressionEvent) {
	ptBook(func() { ptWriteCompressionEvent(snap, ev) })
}

func ptWriteCompressionEvent(snap string, ev ptCompressionEvent) {
	ratio := 0.0
	if ev.originalTokens > 0 {
		ratio, _ = strconv.ParseFloat(strconv.FormatFloat(1.0-float64(ev.compressedTokens)/float64(ev.originalTokens), 'f', 4, 64), 64)
	}
	// session_id / command_pattern are always str in the callers ported here
	// (possibly ""); detail is None when not given.
	var feature, session, cmd, detail any = ev.feature, ev.sessionID, ev.commandPattern, nil
	red := func(s string) (string, bool) { return redact.RedactCredentials(s, false) }
	okAll := true
	if ev.feature != "" {
		f, ok := red(ev.feature)
		okAll = okAll && ok
		feature = f
	}
	if ev.sessionID != "" {
		s, ok := red(ev.sessionID)
		okAll = okAll && ok
		session = s
	}
	if ev.commandPattern != "" {
		c, ok := red(ev.commandPattern)
		okAll = okAll && ok
		cmd = c
	}
	if ev.detail != "" {
		d, ok := red(ev.detail)
		okAll = okAll && ok
		detail = d
	}
	if !okAll {
		feature, session, cmd, detail = "unknown", nil, nil, nil
	}
	tier := ev.tier
	switch tier {
	case "measured", "estimated", "opportunity":
	default:
		tier = "estimated"
	}
	var uuid any
	if s, ok := session.(string); ok && ptIsUUID(s) {
		switch s {
		case "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			uuid = s
		}
	}
	model := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SESSION_MODEL"))
	if model == "" {
		model = "unknown"
	}
	if err := store.MkdirLeafMode(snap, 0o700); err != nil {
		return
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	row := &store.TrendsRow{Table: "compression_events",
		Cols: []string{"timestamp", "session_id", "session_uuid", "feature", "command_pattern", "original_tokens",
			"compressed_tokens", "compression_ratio", "quality_preserved", "verified", "detail", "model", "tier", "origin"},
		Vals: []any{pyx.PtPyNowISO(time.Now()), session, uuid, feature, cmd, ev.originalTokens, ev.compressedTokens, ratio,
			b2i(ev.qualityPreserved), b2i(ev.verified), detail, model, tier, platform.PtRunOrigin()}}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := platform.SqlConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	defer db.Close()
	for _, st := range []string{"PRAGMA busy_timeout=50", "PRAGMA synchronous=NORMAL"} {
		if _, err := db.Exec(st); err != nil {
			return
		}
	}
	// A locked trends.db queues the row for collect (trends_spool.go).
	if err := store.TrendsWriteRows(db, row); err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	for _, suf := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suf); err == nil {
			_ = os.Chmod(dbPath+suf, 0o600)
		}
	}
}
