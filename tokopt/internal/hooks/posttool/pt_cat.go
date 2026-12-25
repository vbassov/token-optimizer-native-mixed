package posttool

// pt_cat.go: Step 3 of bash_compress_hook (pipe_file_compress.hook_try_cat_reread):
// a bare unranged `cat <file>` of a file the session already read in full and
// that is unchanged becomes a short note (archived original + pointer); any
// other bare cat records the full read in file_reads so a later one can be
// proven. A new transcript compaction boundary resets the read ledger instead
// (prr_compact.go).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	storepkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptParseUnrangedCat is pipe_file_compress.parse_unranged_cat: (path, is
// cat, ok).
func ptParseUnrangedCat(command, cwd string) (string, bool, bool) {
	toks := ptTokenizeShell(command)
	if len(toks) == 0 {
		return "", false, true
	}
	for _, t := range toks {
		if !t.quoted && (ptCompoundWords[t.s] || t.s == "|" || t.s == "|&") {
			return "", false, true
		}
	}
	var stmts [][]ptShTok
	var cur []ptShTok
	for _, t := range toks {
		if !t.quoted && (t.s == "&&" || t.s == ";") {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
				cur = nil
			}
		} else {
			cur = append(cur, t)
		}
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	if len(stmts) == 0 {
		return "", false, true
	}
	base, ok := platform.CatBaseDir(cwd)
	if !ok {
		return "", false, false
	}
	var remaining [][]string
	for _, st := range stmts {
		clean, ok := ptStripSafeRedirects(st)
		if !ok {
			return "", false, true
		}
		if len(remaining) == 0 && ptIsHarmlessPrefix(clean) {
			if len(clean) == 2 && clean[0] == "cd" {
				p, found, ok := platform.ResolveBashPath(clean[1], base)
				if !ok {
					return "", false, false
				}
				if !found {
					return "", false, true
				}
				base = p
			}
			continue
		}
		remaining = append(remaining, clean)
	}
	if len(remaining) != 1 {
		return "", false, true
	}
	cat := ptStripEnvAndGitC(remaining[0])
	if len(cat) < 2 || cat[0] != "cat" {
		return "", false, true
	}
	args := cat[1:]
	if args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 {
		return "", false, true
	}
	target := args[0]
	if target == "" || target == "-" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, "*?[") ||
		strings.HasPrefix(target, "/dev/") {
		return "", false, true
	}
	p, found, ok := platform.ResolveBashPath(target, base)
	if !ok {
		return "", false, false
	}
	return p, found, true
}

// ---- read_cache._scan_for_compaction --------------------------------------------

// ---- the cat job -------------------------------------------------------------------

type ptCatJob struct {
	storeID     string
	cursor      string                   // set_meta(compact_scan_cursor) ("" = no write)
	reset       *checkpoint.PrrResetPlan // a compaction boundary: forget what was read
	resetSID    string                   // the session mark_context_reset stamps
	store       bool                     // SessionStore(store_id) is opened
	upsert      []any                    // the file_reads row to record (nil = none)
	archive     bool
	sid, key    string
	candidate   string // emitted output ("" = not_read_only/cat_file_read)
	stdout      string
	logCommand  string
	removedToks int64
}

// ptCatPlan plans hook_try_cat_reread; isCat=false when the command is not a
// bare unranged cat (the hook goes on to its next gate).
func ptCatPlan(in map[string]any, command, stdout, stderr string, exitCode *int64, exitNonZero bool, sessionEnv, storeID string) (*ptCatJob, bool, bool) {
	cwdV := in["cwd"]
	cwd := ""
	if pyx.PyTruthy(cwdV) {
		s, ok := cwdV.(string)
		if !ok {
			return nil, false, false
		}
		cwd = s
	}
	if _, isCat, ok := ptParseUnrangedCat(command, cwd); !ok {
		return nil, false, false
	} else if !isCat {
		return nil, false, true
	}
	j := &ptCatJob{storeID: storeID, stdout: stdout}
	strOf := func(k string) (string, bool) {
		v := in[k]
		if !pyx.PyTruthy(v) {
			return "", true
		}
		s, ok := v.(string)
		return s, ok
	}
	transcript, ok1 := strOf("transcript_path")
	tuid, ok2 := strOf("tool_use_id")
	if !ok1 || !ok2 {
		return nil, false, false
	}
	// try_bash_reread_unchanged
	if sessionEnv == "" || storeID == "" {
		return j, true, true
	}
	if (exitCode != nil && exitNonZero) || pyx.StripSpace(stderr) != "" {
		return j, true, true
	}
	if stdout == "" || strings.Contains(stdout, "\x00") || pyx.RuneLen(stdout) < 500 || len(pyx.SplitLines(stdout)) < 15 {
		return j, true, true
	}
	fp, found, ok := ptParseUnrangedCat(command, cwd)
	if !ok {
		return nil, false, false
	}
	if !found || fp == "" || platform.CatPathUnusable(fp) || transcript == "" {
		return j, true, true
	}
	if tst, err := os.Stat(transcript); err != nil || !tst.Mode().IsRegular() {
		return j, true, true
	}
	st, err := os.Stat(fp)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 500 {
		return j, true, true
	}
	if !storepkg.PtSessionIDOK(storeID) {
		return nil, false, false
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		return nil, false, false
	}
	j.store = true
	store := storepkg.NewPtStore(snap, storeID)
	var rawCursor any
	haveCursor := false
	db, exists := platform.SQLConnectRO(store.DbPath, 50*time.Millisecond)
	if exists {
		defer db.Close()
		if row, err := db.QueryRow("SELECT value FROM session_meta WHERE key = ?", "compact_scan_cursor"); err == nil && row != nil {
			rawCursor, haveCursor = row[0], true
		}
	}
	cursor, foundBoundary, ok := checkpoint.PrrScanCompaction(rawCursor, haveCursor, transcript)
	if !ok {
		return nil, false, false
	}
	j.cursor = cursor
	if foundBoundary {
		j.reset = &checkpoint.PrrResetPlan{Full: !pyx.PyTruthy(in["agent_id"])}
		j.resetSID = sessionEnv
		return j, true, true
	}
	// Only output that is the file, whole and short enough for the host to show
	// uncut, proves (or repeats) a full read.
	if pyx.RuneLen(stdout) > ccVisibleChars || st.Size() > readSeenMaxBytes {
		return j, true, true
	}
	text, _, ok := TextRead(fp)
	if !ok {
		return j, true, true
	}
	if got, ok := deliveredRange(text, stdout, 1); !ok || got != ([2]int64{}) {
		return j, true, true
	}
	real, ok := platform.ResolveExisting(fp)
	if !ok {
		return nil, false, false
	}
	var entry map[string]any
	lookup := func(p string) (map[string]any, bool) {
		if !exists {
			return nil, true
		}
		m, err := db.QueryRowMap("SELECT * FROM file_reads WHERE file_path = ?", p)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return nil, true
			}
			return nil, false
		}
		return m, true
	}
	if entry, ok = lookup(fp); !ok {
		return nil, false, false
	}
	if entry == nil && real != fp {
		if entry, ok = lookup(real); !ok {
			return nil, false, false
		}
	}
	now := platform.Now()
	proves, ok := ptCatEntryProves(entry, st, tuid, now)
	if !ok {
		return nil, false, false
	}
	if proves && !pyx.PyTruthy(in["agent_id"]) {
		// A /rewind may have taken that read out of the conversation.
		last, _ := entry["last_tool_use_id"].(string)
		rewound, known := checkpoint.Rewound(transcript, last)
		proves = known && !rewound
	}
	if !proves {
		readCount := int64(0)
		if entry != nil {
			n, ok := platform.SQLColInt(entry["read_count"])
			if entry["read_count"] != nil && !ok {
				return nil, false, false
			}
			readCount = n
		}
		j.upsert = []any{fp, st.ModTime().UnixNano(), st.Size(), "[[0, 0]]", codemap.PtTokensFromBytes(st.Size()), readCount + 1,
			nil, now, "", "", int64(0), "", 0.0, tuid, int64(0)}
		return j, true, true
	}
	lines := len(pyx.SplitLines(stdout))
	note := fmt.Sprintf("[Token Optimizer: %s (%d lines, lines 1-%d, %d bytes) is unchanged since your earlier full read in this session.]",
		filepath.Base(fp), lines, lines, st.Size())
	// archive_and_wrap(command, stdout, note, session_id=sid)
	sid := sessionEnv
	if !storepkg.PtSessionIDOK(sid) {
		return nil, false, false
	}
	vis, eg := VisRegex(), EmitGateRegex()
	if vis == nil || eg == nil {
		return nil, false, false
	}
	j.archive, j.sid = true, sid
	j.key = analytics.PtSHA256Hex(sessionEnv + "|" + command + "|" + stdout)[:16]
	expand, ok := ExpandCommand(j.key)
	if !ok {
		return nil, false, false
	}
	if _, ok := redact.Credentials(stdout, false); !ok {
		return nil, false, false
	}
	wrapped := ptEnforceBaselineSafe(vis, BuildArchivePointer(note, pyx.RuneLen(stdout), expand), stdout, true,
		BuildArchivePointer("", pyx.RuneLen(stdout), expand), false, 2206)
	j.candidate = ptGateOrNone(eg, stdout, wrapped, "bash_reread_unchanged", "Bash", command, exitCode, true)
	if j.candidate == "" {
		return j, true, true
	}
	red, ok := redact.Credentials(command, false)
	if !ok {
		return nil, false, false
	}
	j.logCommand = pyx.RuneHead(red, 100)
	j.removedToks = max(0, ptTokensOf(stdout)-ptTokensOf(j.candidate))
	if !quality.PtCompressionLogSure() {
		return nil, false, false
	}
	return j, true, true
}

// ptCatEntryProves is _entry_proves_full_unchanged_in_context; ok=false
// when a stored value is one int()/float()/json.loads would read differently.
func ptCatEntryProves(entry map[string]any, st os.FileInfo, tuid string, now float64) (bool, bool) {
	if entry == nil {
		return false, true
	}
	num := func(k string) (int64, bool) {
		v := entry[k]
		if v == nil {
			return 0, true
		}
		return platform.SQLColInt(v)
	}
	mt, ok1 := num("mtime_ns")
	sz, ok2 := num("size_bytes")
	if !ok1 || !ok2 {
		return false, false
	}
	if mt != st.ModTime().UnixNano() || sz != st.Size() {
		return false, true
	}
	if tuid != "" && entry["last_tool_use_id"] == any(tuid) {
		return false, true
	}
	full := false
	if rs, ok := entry["ranges_seen"].(string); ok && rs != "" {
		v, err := pyx.Loads(rs)
		if err == pyx.ErrPyJSONUnsure {
			return false, false
		}
		if list, ok := v.([]any); err == nil && ok {
			for _, r := range list {
				if pair, ok := r.([]any); ok && len(pair) == 2 && pyIntZero(pair[0]) && pyIntZero(pair[1]) {
					full = true
				}
			}
		}
	} else if entry["ranges_seen"] != nil && entry["ranges_seen"] != "" {
		return false, false
	}
	if !full {
		return false, true
	}
	if rt := entry["last_replacement_type"]; rt != nil && rt != "" {
		return false, true
	}
	la, ok := ptColFloat(entry["last_access"])
	if entry["last_access"] == nil {
		la, ok = 0, true
	}
	if !ok {
		return false, false
	}
	if la <= 0 || now-la > 3600 {
		return false, true
	}
	return true, true
}

// pyIntZero: v == 0 for a JSON number (0, 0.0, false).
func pyIntZero(v any) bool {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		return err == nil && f == 0
	case bool:
		return !x
	case float64:
		return x == 0
	}
	return false
}

// run performs the store writes and the archive; it returns the emitted
// output ("" = the not_read_only/cat_file_read row).
func (j *ptCatJob) run(r *quality.PtRun, covSID string) string {
	if j == nil {
		return ""
	}
	if j.store {
		s := storepkg.NewPtStore(r.Snap, j.storeID)
		if db, err := s.Connect(); err == nil {
			if j.cursor != "" {
				if _, err := db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", j.cursor); err == nil {
					_ = db.Commit()
				}
			}
			if j.reset != nil {
				j.reset.Run(db, r.Snap, j.resetSID)
			}
			if j.upsert != nil {
				if _, err := db.Exec(FileReadsUpsertSQL, j.upsert...); err == nil {
					_ = db.Commit()
				} else {
					_ = db.Rollback()
				}
			}
		}
		s.Close()
	}
	if !j.archive {
		return ""
	}
	r.RedactStatus()
	if !ptArchiveOriginal(r.Snap, j.sid, j.key, j.stdout) || j.candidate == "" {
		return ""
	}
	LogCompressionEvent(r.Snap, checkpoint.PtCompressionEvent{Feature: "bash_reread_unchanged", SessionID: covSID, CommandPattern: j.logCommand,
		Tier: "measured", Verified: true, QualityPreserved: true,
		OriginalTokens: pyx.EstimateTokens(j.stdout), CompressedTokens: pyx.EstimateTokens(j.candidate)})
	return j.candidate
}

const FileReadsUpsertSQL = `INSERT INTO file_reads
               (file_path, mtime_ns, size_bytes, ranges_seen, tokens_est,
                read_count, content_hash, last_access,
                last_replacement_fingerprint, last_replacement_type,
                repeat_replacement_count, last_structure_reason,
                last_structure_confidence, last_tool_use_id, delta_debit_tokens)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 mtime_ns=excluded.mtime_ns,
                 size_bytes=excluded.size_bytes,
                 ranges_seen=excluded.ranges_seen,
                 tokens_est=excluded.tokens_est,
                 read_count=excluded.read_count,
                 content_hash=excluded.content_hash,
                 last_access=excluded.last_access,
                 last_replacement_fingerprint=excluded.last_replacement_fingerprint,
                 last_replacement_type=excluded.last_replacement_type,
                 repeat_replacement_count=excluded.repeat_replacement_count,
                 last_structure_reason=excluded.last_structure_reason,
                 last_structure_confidence=excluded.last_structure_confidence,
                 last_tool_use_id=excluded.last_tool_use_id,
                 delta_debit_tokens=excluded.delta_debit_tokens
            `
