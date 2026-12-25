package posttool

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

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
	CodeCharsPerTok    = 3.3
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
	return "h" + analytics.PtSHA256Hex(id)[:24]
}

// StructureLanguage is structure_map.detect_structure_language; ok=false
// when PurePath.suffix might differ from this port (a trailing dot).
func StructureLanguage(p string) (string, bool) {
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

// BoundIndex is session_store._bound_tool_output_index.
func BoundIndex(text string) (string, int) {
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

// ArchiveJob is one planned archive write.
type ArchiveJob struct {
	sid, tool, key string
	meta           pyx.Dict
	SafeResponse   string
	charCount      int
	tokenEst       int64
	toolType       string
	commandOrPath  string
	sourceFile     any // str or nil
	language       any
	outputHash     string
	preview        string
	InsertRow      bool
	agentOrig      int64 // >0: log the agent-result opportunity
	agentWould     int64
	cleanupEvery   int64
	builtin        *ptBuiltinJob // Grep/Glob: maybe_emit_builtin_replacement (pt_builtin.go)
	mcp            *ptMCPJob     // MCP tools: tripwire and updatedMCPToolOutput (pt_mcp.go)
	mcpCap         *ptCapEvent   // the mcp_cap savings row (pt_userconf.go)
	capOnly        bool          // nothing is archived, only mcpCap is logged
	truncated      bool          // cut at ArchiveMaxSize
	NoArchive      bool          // the kept part holds nothing useful: the host result stays
}

// ptKeepsContent reports whether the part an archive keeps of safe (its first
// ArchiveMaxSize characters) holds something: not only padding, nor, when
// the text is cut, only the label ptResponseText puts before a stream
// (path_privacy.keeps_content, upstream e2bdd461).
func ptKeepsContent(safe string) bool {
	head := pyx.RuneHead(safe, ArchiveMaxSize)
	kept := pyx.StripSpace(head)
	if kept == "" {
		return false
	}
	if len(head) == len(safe) { // not cut
		return true
	}
	return kept != "stdout:" && kept != "stderr:" && kept != "error:"
}

// ArchiveBigPlan plans archive_result for text of 4096+ characters.
// job=nil with ok=true: archive_result returns without writing.
func ArchiveBigPlan(in map[string]any, tool, text string, now time.Time) (*ArchiveJob, bool) {
	tuidV, sidV := in["tool_use_id"], in["session_id"]
	if !pyx.PyTruthy(tuidV) || !pyx.PyTruthy(sidV) {
		return nil, true // "Missing tool_use_id or session_id" (quiet)
	}
	tuid, ok1 := tuidV.(string)
	sid, ok2 := sidV.(string)
	if !ok1 || !ok2 || !store.PtSessionIDOK(sid) {
		return nil, false
	}
	if redact.CustomInPlay() || !redact.StatusSure() {
		platform.HandOff(redact.StatusWhy())
		return nil, false
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		return nil, false
	}
	// The retention pass (run by cleanupIfDue when due) walks every archive
	// root; they are listed there, but the plan still refuses where they
	// cannot be.
	interval := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_CLEANUP_INTERVAL_SECONDS", 60)
	if !archiveRootsOK() {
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
	charCount, truncated := origChars, origChars > ArchiveMaxSize
	var mcp *ptMCPJob
	var argsHash any
	if strings.Contains(tool, "__") {
		m, ok := ptPlanMCPPre(snap, in, tool, sid)
		if !ok {
			return nil, false
		}
		if m.blocked {
			// The tripwire demoted this tool: decide's writes, no archive.
			return &ArchiveJob{mcp: m}, true
		}
		mcp, argsHash = m, m.argsHash
	}
	if truncated {
		charCount = ArchiveMaxSize
	}
	tokenEst := int64(float64(charCount) / CodeCharsPerTok)
	meta := pyx.Dict{{K: "tool_name", V: tool}, {K: "tool_use_id", V: key}, {K: "args_hash", V: argsHash}, {K: "chars", V: charCount},
		{K: "original_chars", V: origChars}, {K: "tokens_est", V: tokenEst}, {K: "truncated", V: truncated},
		{K: "timestamp", V: redact.PyISOUTC(now)}, {K: "archived_from", V: "PostToolUse"}}
	if key != tuid {
		r, ok := redact.Credentials(tuid, false)
		if !ok {
			return nil, false
		}
		meta = append(meta, pyx.DictItem{K: "tool_use_id_raw", V: r})
	}
	// Redacted WHOLE (stdin bounds it), so no secret can straddle the 5 MB cut
	// made after it. Nothing useful in the part kept: the host result stays,
	// with no archive, no replacement and no savings credit.
	safe, ok := redact.Credentials(text, false)
	if !ok {
		return nil, false
	}
	if !ptKeepsContent(safe) {
		return &ArchiveJob{sid: sid, mcp: mcp, NoArchive: true}, true
	}
	if truncated {
		safe = pyx.RuneHead(safe, ArchiveMaxSize) + "\n\n[TRUNCATED at 5MB. Original size: " + strconv.Itoa(origChars) + " chars]"
		text = safe
	}
	job := &ArchiveJob{sid: sid, tool: tool, key: key, meta: meta, SafeResponse: safe, charCount: charCount,
		tokenEst: tokenEst, cleanupEvery: interval, mcp: mcp, truncated: truncated}
	// Only a lone text that is archived whole can be replaced by a string.
	if whole, single := ptMCPSingleText(in); mcp != nil && single && whole == text && !truncated &&
		!mcp.planReplace(snap, in, key, tuid, text, safe) {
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
			orig := int64(float64(stored) / CodeCharsPerTok)
			would := int64(float64(pyx.RuneLen(head+tail)) / CodeCharsPerTok)
			if orig > 0 && would < orig {
				job.agentOrig, job.agentWould = orig, would
				if !quality.PtCompressionLogSure() {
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
	safeCop, ok := redact.Credentials(cop, isCmd)
	if !ok {
		return nil, false
	}
	if strings.Contains(tool, "__") {
		job.toolType = "mcp"
	} else {
		job.toolType = pyx.Lower(tool)
	}
	job.commandOrPath = pyx.RuneHead(safeCop, 500)
	job.outputHash = analytics.PtSHA256Hex(pyx.RuneHead(safe, 10000))[:16]
	if fv := ti["file_path"]; pyx.PyTruthy(fv) {
		s, _ := fv.(string) // a non-str was refused above (cop) unless a command won
		if _, isStr := fv.(string); !isStr {
			return nil, false
		}
		red, ok := redact.Credentials(s, false)
		if !ok {
			return nil, false
		}
		lang, ok := StructureLanguage(red)
		if !ok {
			return nil, false
		}
		job.sourceFile, job.language = pyx.RuneHead(red, 500), lang
	}
	job.preview = ptPreviewSlice(safe)
	job.InsertRow = true
	if err := job.attachBuiltin(snap, in, tool, key, tuid, sid, origChars); err != nil {
		return nil, false
	}
	return job, true
}

var errPtHandOff = errors.New("hand off")

// attachBuiltin plans the Grep/Glob replacement tail.
func (j *ArchiveJob) attachBuiltin(snap string, in map[string]any, tool, key, tuid, sid string, charCount int) error {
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

// Touch is Path.touch(mode=0o600, exist_ok=True).
func Touch(p string) error {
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

// UnsafeEntry: path exists and is a symlink or has more than one link.
func UnsafeEntry(p string) bool {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeSymlink != 0 || platform.Nlink(p, st) > 1
}

// TextNewline is "\n" as a text-mode file writes it.
func TextNewline() string { return "\r\n" }

// run writes the archive; it returns the builtin replacement envelope ("" = none).
func (j *ArchiveJob) run(r *quality.PtRun) string {
	if j == nil {
		return ""
	}
	if c := j.mcpCap; c != nil {
		LogSavingsEvent(r.Snap, "mcp_cap", c.tokens, c.sid, c.detail, c.costPerMtok)
	}
	if j.capOnly {
		return ""
	}
	if j.mcp != nil && j.mcp.runDecide(r) {
		return ""
	}
	r.RedactStatus()
	archiveDir := filepath.Join(r.Snap, "tool-archive", j.sid)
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
	if j.NoArchive {
		return ""
	}
	lock := ArchiveSessionLease(filepath.Join(r.Snap, "tool-archive"), j.sid, 0.075, false)
	if !lock.Acquire() {
		return ""
	}
	ok := func() bool {
		defer lock.Release()
		marker := filepath.Join(archiveDir, ".active")
		if err := Touch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(archiveDir, j.key+".json")
		if UnsafeEntry(entry) {
			return false
		}
		body := pyx.Dumps(append(append(pyx.Dict(nil), j.meta...), pyx.DictItem{K: "response", V: j.SafeResponse}), true, false)
		if platform.WriteStringAtomic(entry, body, 0o600) != nil {
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(archiveDir, "manifest.jsonl")
		if UnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyx.Dumps(j.meta, true, false) + TextNewline())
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
	// Checked after the retention pass, and only where a pointer may follow.
	entryReads := (j.mcp != nil || j.builtin != nil) && ptArchiveReadsBack(filepath.Join(archiveDir, j.key+".json"), j.SafeResponse)
	if j.agentOrig > 0 {
		LogCompressionEvent(r.Snap, checkpoint.PtCompressionEvent{Feature: "agent_result_skeleton", SessionID: j.sid,
			CommandPattern: "agent", Tier: "opportunity", Detail: "would-be head+tail; harm_proxy=39.1%",
			OriginalTokens: j.agentOrig, CompressedTokens: j.agentWould})
	}
	if j.InsertRow {
		index, idxTrunc := BoundIndex(j.SafeResponse)
		cut := 0
		if j.truncated {
			cut = 1
		}
		s := store.NewPtStore(r.Snap, j.sid)
		_ = s.Enqueue(pyx.Dict{{K: "kind", V: "tool_output"}, {K: "values", V: []any{
			j.key, j.tool, j.toolType, j.commandOrPath, j.outputHash, j.charCount, j.tokenEst, j.preview,
			platform.Now(), j.sourceFile, j.language, "PostToolUse", index, cut, idxTrunc,
		}}})
		s.Close()
	}
	if !entryReads {
		return ""
	}
	if j.mcp != nil {
		return j.mcp.run(r)
	}
	return j.builtin.run(r)
}

// cleanupIfDue is _cleanup_archives_if_due.
func (j *ArchiveJob) cleanupIfDue(r *quality.PtRun) {
	// A critical section only (zero wait, so no reuse window): the OS lock
	// first, the lease file for 6.0.x binaries (legacy lease: drop after 6.1).
	// The once-per-interval throttle is the .archive-cleanup.last stamp: read
	// before the lease (most calls stop there) and again under it.
	marker := filepath.Join(r.Snap, ".archive-cleanup.last")
	if !j.cleanupDue(marker) {
		return
	}
	lock := platform.NewPtLeaseOS(filepath.Join(r.Snap, ".archive-cleanup.lease"), 0, true)
	if !lock.Acquire() {
		return
	}
	defer lock.Release()
	if !j.cleanupDue(marker) {
		return
	}
	roots, ok := ArchiveRoots() // only now: the plan checked they can be listed
	if !ok {
		return
	}
	if err := store.MkdirLeafMode(filepath.Dir(marker), 0o700); err != nil {
		return
	}
	if err := Touch(marker); err != nil {
		return
	}
	CleanupOldArchives(roots, j.sid)
}

// cleanupDue: the retention stamp is missing or older than the interval.
func (j *ArchiveJob) cleanupDue(marker string) bool {
	st, err := os.Stat(marker)
	return err != nil || j.cleanupEvery <= 0 ||
		platform.Now()-float64(st.ModTime().UnixNano())/1e9 >= float64(j.cleanupEvery)
}

// ---- compression_log -----------------------------------------------------------

// LogCompressionEvent is compression_log.log_compression_event with
// explicit token counts; inside a runner the row waits for the answer it is
// booked for (checkpoint.PtBook).
func LogCompressionEvent(snap string, ev checkpoint.PtCompressionEvent) {
	checkpoint.PtBook(func() { ptWriteCompressionEvent(snap, ev) })
}

func ptWriteCompressionEvent(snap string, ev checkpoint.PtCompressionEvent) {
	ratio := 0.0
	if ev.OriginalTokens > 0 {
		ratio, _ = strconv.ParseFloat(strconv.FormatFloat(1.0-float64(ev.CompressedTokens)/float64(ev.OriginalTokens), 'f', 4, 64), 64)
	}
	// session_id / command_pattern are always str in the callers ported here
	// (possibly ""); detail is None when not given.
	var feature, session, cmd, detail any = ev.Feature, ev.SessionID, ev.CommandPattern, nil
	red := func(s string) (string, bool) { return redact.Credentials(s, false) }
	okAll := true
	if ev.Feature != "" {
		f, ok := red(ev.Feature)
		okAll = okAll && ok
		feature = f
	}
	if ev.SessionID != "" {
		s, ok := red(ev.SessionID)
		okAll = okAll && ok
		session = s
	}
	if ev.CommandPattern != "" {
		c, ok := red(ev.CommandPattern)
		okAll = okAll && ok
		cmd = c
	}
	if ev.Detail != "" {
		d, ok := red(ev.Detail)
		okAll = okAll && ok
		detail = d
	}
	if !okAll {
		feature, session, cmd, detail = "unknown", nil, nil, nil
	}
	tier := ev.Tier
	switch tier {
	case "measured", "estimated", "opportunity":
	default:
		tier = "estimated"
	}
	var uuid any
	if s, ok := session.(string); ok && codemap.PtIsUUID(s) {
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
		Vals: []any{pyx.PyNowISO(time.Now()), session, uuid, feature, cmd, ev.OriginalTokens, ev.CompressedTokens, ratio,
			b2i(ev.QualityPreserved), b2i(ev.Verified), detail, model, tier, platform.RunOrigin()}}
	dbPath := filepath.Join(snap, "trends.db")
	db, err := platform.SQLConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	defer db.Close()
	// busy_timeout=50: SQLConnect set it. synchronous=NORMAL stays explicit:
	// SQLConnect sets it only on a database in WAL.
	if _, err := db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		return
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
