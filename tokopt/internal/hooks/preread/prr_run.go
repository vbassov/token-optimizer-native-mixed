package preread

// prr_run.go: the write phase of the native Read hook. Only reached with a job
// prr_plan.go built, so every branch here is one the plan proved reproducible;
// the order of the writes is Python's (store connect, compaction cursor, cached
// content, ledger row, decision line, funnel row).

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrDeadlineExit ends the process when the hook's own 0.75 s deadline fires
// (module_runner arms it: exit code 0, no output). Tests replace it.
var prrDeadlineExit = func() { os.Exit(0) }

// prrBudget is hook_runtime.resolve_entry_budget for this hook: 0.75 s, or the
// TOKEN_OPTIMIZER_HOOK_BUDGET_MS override (a non-positive one means no deadline,
// an unparseable one the default).
func prrBudget() float64 {
	ov := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS"))
	if ov == "" {
		return prrBudgetS
	}
	ms, ok := platform.PyParseIntStr(ov)
	if !ok {
		return prrBudgetS
	}
	if ms <= 0 {
		return 0
	}
	return float64(ms) / 1000.0
}

// prrNative answers a PreToolUse:Read payload in Go when the plan allows it;
// false = hand off (nothing was written).
func prrNative(data []byte, now time.Time) bool {
	return prrNativeTo(data, now, platform.TextStdout(os.Stdout), platform.TextStdout(os.Stderr))
}

// prrNativeTo is prrNative writing to the given streams (stdout and stderr
// before the text-mode newline translation); the golden test calls it in-process.
func prrNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) bool {
	codemap.PrrWhy = ""
	job := prrPlan(data)
	if job == nil {
		return false
	}
	prrJobRun(job, stdout, stderr)
	if job.HandBack {
		codemap.PrrHandOff("reset_failed")
		return false
	}
	return true
}

func prrJobRun(j *checkpoint.PrrJob, stdout, stderr io.Writer) {
	redact.CustomReset() // one process = one run in Python: the custom pattern state loads per run
	if budget := prrBudget(); budget > 0 {
		timer := time.AfterFunc(time.Duration(budget*float64(time.Second)), func() { prrDeadlineExit() })
		defer timer.Stop()
	}
	switch j.Kind {
	case prrNoop:
		if j.UnexpectedTool != "" {
			prrLogUnexpectedTool(j.Snap, j.UnexpectedTool)
		}
		if j.Fun != nil {
			finish(j.Fun, j.Snap)
		}
	case prrSuppress:
		_, _ = io.WriteString(stderr, j.StderrLine)
	case prrBinary:
		if j.DecName != "" {
			prrLogDecision(j.Snap, j.DecName, j.FilePath, j.DecReason, j.SessionID, j.Decision)
			if j.NeedStat {
				redact.WriteStatus(time.Now())
			}
			_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		}
		finish(j.Fun, j.Snap)
	case prrContextBlock:
		prrLogDecision(j.Snap, j.DecName, j.FilePath, j.DecReason, j.SessionID, j.Decision)
		codemap.Write(j.Savings, j.Snap)
		if j.NeedStat {
			redact.WriteStatus(time.Now())
		}
		_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		finish(j.Fun, j.Snap)
	case prrStoreRun:
		runStore(j, stdout)
		if !j.HandBack {
			finish(j.Fun, j.Snap)
		}
	}
}

func runStore(j *checkpoint.PrrJob, stdout io.Writer) {
	prrCodemapNoteRun(j.Codemap, j.Snap) // _codemap("note_read"), before the store is opened
	s := store.NewPtStore(j.Snap, j.Sid)
	defer s.Close()
	db, err := s.Connect()
	if err != nil {
		// Every store call in handle_read fails (or is swallowed) and the read
		// returns before any exit reason is set.
		j.Fun.State, j.Fun.Mtime, j.Fun.Size, j.Fun.Covered, j.Fun.StructElig, j.Fun.StructReason = nil, nil, nil, nil, nil, nil
		j.Fun.ExitReason = nil
		return
	}
	if j.NeedStat {
		redact.WriteStatus(time.Now())
	}
	prrHintClaimRun(j.Hint, j.Snap, db) // claim_hint_follow and its savings row, before the compaction scan
	// Python's order: the cursor first, then the reset (the rowid order of session_meta shows it).
	cursorWritten := false
	if j.Cursor != "" {
		if _, err := db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", j.Cursor); err == nil {
			_ = db.Commit()
			cursorWritten = true
		} else {
			_ = db.Rollback()
		}
	}
	if j.Reset != nil && !j.Reset.Run(db, j.Snap, j.Sid) {
		// The reset did not land: put the cursor back so Python, who redoes the whole
		// call, finds the boundary again (Python itself would have lost it).
		if cursorWritten {
			if prev, isStr := j.PrevCursor.(string); j.HadCursor && isStr {
				_, _ = db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", prev)
			} else if !j.HadCursor {
				_, _ = db.Exec("DELETE FROM session_meta WHERE key = ?", "compact_scan_cursor")
			}
			_ = db.Commit()
		}
		j.HandBack = true
		return
	}
	if j.ExitName != "" {
		exit(j.Fun, j.ExitName)
	}
	switch j.Op {
	case prrOpDuplicate, prrOpMissing:
	case prrOpVanished:
		if !prrDeleteEntry(db, j.FilePath) {
			j.DecName = "" // the exception ends the call before the decision line
		}
	case prrOpFirst:
		if j.CacheOp == prrCacheFirstDo {
			prrUpsertCached(s, db, j.FilePath, j.CacheText, j.CacheHash)
		}
		prrUpsertEntry(db, j.FilePath, j.Entry, j.Epoch)
		// try_big_noncode_read and first_read_revive.serve archive first; when they
		// answer the read, handle_read returns without its first_read decision line.
		if j.Big != nil && run(j.Big, j, db, stdout) {
			j.DecName = ""
			break
		}
		if j.Revive != nil && prrReviveRun(j.Revive, j, stdout) {
			j.DecName = ""
			break
		}
		if j.Shadow != nil {
			prrShadowRun(j.Shadow, j, s, db)
		}
		if j.Periphery != nil {
			prrPeripheryRun(j.Periphery, j, db, stdout)
		}
	case prrOpChanged, prrOpDelta:
		switch j.CacheOp {
		case prrCacheAfter:
			j.Entry.ContentHash = j.CacheHash
			prrUpsertCached(s, db, j.FilePath, j.CacheText, j.CacheHash)
			row, err := db.QueryRow("SELECT content_hash FROM cached_content WHERE file_path = ?", j.FilePath)
			if err != nil || row == nil || row[0] != any(j.CacheHash) {
				j.Entry.ContentHash = nil
				prrDeleteCached(db, j.FilePath)
			}
		case prrCacheClear:
			j.Entry.ContentHash = nil
			prrDeleteCached(db, j.FilePath)
		case prrCacheReread:
			prrUpsertCached(s, db, j.FilePath, j.CacheText, j.CacheHash)
		}
		if j.DebitEv != nil {
			codemap.Write(j.DebitSav, j.Snap)
			posttool.LogCompressionEvent(j.Snap, *j.DebitEv)
		}
		prrUpsertEntry(db, j.FilePath, j.Entry, j.Epoch)
	case prrOpNonblocking:
		prrUpsertEntry(db, j.FilePath, j.Entry, j.Epoch)
	case prrOpStructureDeny, prrOpBlock, prrOpOutlineDeny:
		prrUpsertEntry(db, j.FilePath, j.Entry, j.Epoch)
	}
	if j.DecName != "" {
		prrLogDecision(j.Snap, j.DecName, j.FilePath, j.DecReason, j.SessionID, j.Decision)
	}
	switch j.Op {
	case prrOpStructureDeny:
		if j.StructBeta != nil {
			prrStructBetaRun(j.StructBeta)
		}
		_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		j.Fun.OutputEmitted = true
		j.Fun.EventWritten = codemap.Write(j.Savings, j.Snap)
		prrToolNote(j, quality.ToolNoteSkeleton)
	case prrOpBlock:
		codemap.Write(j.Savings, j.Snap)
		_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		prrToolNote(j, quality.ToolNoteReread)
	case prrOpOutlineDeny:
		codemap.LogOutlineServed(j.Snap, j.FilePath, j.Entry.TokensEst, j.Outline.OutlineTokens, j.Sid)
		_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		prrToolNote(j, quality.ToolNoteSkeleton)
	case prrOpDelta:
		codemap.Write(j.Savings, j.Snap)
		posttool.LogCompressionEvent(j.Snap, *j.Comp)
		_, _ = io.WriteString(stdout, j.StdoutJSON+"\n")
		prrToolNote(j, quality.ToolNoteDelta)
	}
}

// prrToolNote records what this Read did for the desktop notes
// (<snap>/tool-notes/<session>.jsonl). The file is keyed by the hook input's
// session_id (j.ParentSID, the main session even for a subagent's Read: the
// agent id is only in j.SessionID, the store key), because the desktop shows
// the notes under the transcript of that session.
func prrToolNote(j *checkpoint.PrrJob, kind string) {
	if j.ToolUseID == "" || j.ParentSID == "" {
		return
	}
	var tokens int64
	if j.Savings != nil {
		tokens = j.Savings.Tokens
	}
	quality.AppendToolNote(j.Snap, j.ParentSID, quality.ToolNote{ToolUseID: j.ToolUseID, Kind: kind, Tokens: tokens})
}

// prrUpsertCached is SessionStore.upsert_cached_content.
func prrUpsertCached(s *store.PtStore, db *platform.SQLDB, path, content, hash string) {
	if s.OverSizeCap() {
		return
	}
	if _, err := db.Exec(`INSERT INTO cached_content (file_path, content, content_hash, cached_at)
               VALUES (?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 content=excluded.content,
                 content_hash=excluded.content_hash,
                 cached_at=excluded.cached_at
            `, path, content, hash, platform.Now()); err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

// prrDeleteCached is SessionStore.delete_cached_content.
func prrDeleteCached(db *platform.SQLDB, path string) {
	if _, err := db.Exec("DELETE FROM cached_content WHERE file_path = ?", path); err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

// prrUpsertEntry is SessionStore.upsert_file_entry(path, entry,
// expected_reset_epoch=epoch): one IMMEDIATE transaction that drops the write
// when a reset landed since the epoch was read.
func prrUpsertEntry(db *platform.SQLDB, path string, e *checkpoint.PrrEntry, epoch int64) {
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		_ = db.Rollback()
		return
	}
	cur, err := db.QueryRow("SELECT value FROM session_meta WHERE key = 'reset_epoch'")
	if err != nil {
		_ = db.Rollback()
		return
	}
	var current int64
	if cur != nil && cur[0] != nil {
		n, ok := platform.SQLColInt(cur[0])
		if s, isStr := cur[0].(string); isStr {
			n, ok = platform.PyParseIntStr(s)
		}
		if !ok {
			_ = db.Rollback()
			return
		}
		current = n
	}
	if current != epoch {
		_ = db.Rollback()
		return
	}
	if _, err := db.Exec(posttool.FileReadsUpsertSQL, path, e.MtimeNS, e.SizeBytes, rangesJSON(e), e.TokensEst, e.ReadCount,
		e.ContentHash, e.LastAccess, e.Fingerprint, e.ReplType, e.Repeat, e.StructReason, e.StructConf, e.LastToolUseID, e.DeltaDebit); err != nil {
		_ = db.Rollback()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
	}
}
