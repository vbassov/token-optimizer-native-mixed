package main

// prr_run.go: the write phase of the native Read hook. Only reached with a job
// prr_plan.go built, so every branch here is one the plan proved reproducible;
// the order of the writes is Python's (store connect, compaction cursor, cached
// content, ledger row, decision line, funnel row).

import (
	"io"
	"os"
	"time"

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
	return prrNativeTo(data, now, ptTextStdout(os.Stdout), ptTextStdout(os.Stderr))
}

// prrNativeTo is prrNative writing to the given streams (stdout and stderr
// before the text-mode newline translation); the golden test calls it in-process.
func prrNativeTo(data []byte, now time.Time, stdout, stderr io.Writer) bool {
	prrWhy = ""
	job := prrPlan(data)
	if job == nil {
		return false
	}
	prrJobRun(job, stdout, stderr)
	if job.handBack {
		prrHandOff("reset_failed")
		return false
	}
	return true
}

func prrJobRun(j *prrJob, stdout, stderr io.Writer) {
	redact.RdCustomReset() // one process = one run in Python: the custom pattern state loads per run
	if budget := prrBudget(); budget > 0 {
		timer := time.AfterFunc(time.Duration(budget*float64(time.Second)), func() { prrDeadlineExit() })
		defer timer.Stop()
	}
	switch j.kind {
	case prrNoop:
		if j.unexpectedTool != "" {
			prrLogUnexpectedTool(j.snap, j.unexpectedTool)
		}
		if j.fun != nil {
			finish(j.fun, j.snap)
		}
	case prrSuppress:
		_, _ = io.WriteString(stderr, j.stderrLine)
	case prrBinary:
		if j.decName != "" {
			prrLogDecision(j.snap, j.decName, j.filePath, j.decReason, j.sessionID, j.decision)
			if j.needStat {
				redact.WriteRedactStatus(time.Now())
			}
			_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
		}
		finish(j.fun, j.snap)
	case prrContextBlock:
		prrLogDecision(j.snap, j.decName, j.filePath, j.decReason, j.sessionID, j.decision)
		write(j.savings, j.snap)
		if j.needStat {
			redact.WriteRedactStatus(time.Now())
		}
		_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
		finish(j.fun, j.snap)
	case prrStoreRun:
		runStore(j, stdout)
		if !j.handBack {
			finish(j.fun, j.snap)
		}
	}
}

func runStore(j *prrJob, stdout io.Writer) {
	prrCodemapNoteRun(j.codemap, j.snap) // _codemap("note_read"), before the store is opened
	s := store.NewPtStore(j.snap, j.sid)
	defer s.Close()
	db, err := s.Connect()
	if err != nil {
		// Every store call in handle_read fails (or is swallowed) and the read
		// returns before any exit reason is set.
		j.fun.state, j.fun.mtime, j.fun.size, j.fun.covered, j.fun.structElig, j.fun.structReason = nil, nil, nil, nil, nil, nil
		j.fun.exitReason = nil
		return
	}
	if j.needStat {
		redact.WriteRedactStatus(time.Now())
	}
	prrHintClaimRun(j.hint, j.snap, db) // claim_hint_follow and its savings row, before the compaction scan
	// Python's order: the cursor first, then the reset (the rowid order of session_meta shows it).
	cursorWritten := false
	if j.cursor != "" {
		if _, err := db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", j.cursor); err == nil {
			_ = db.Commit()
			cursorWritten = true
		} else {
			_ = db.Rollback()
		}
	}
	if j.reset != nil && !j.reset.run(db, j.snap, j.sid) {
		// The reset did not land: put the cursor back so Python, who redoes the whole
		// call, finds the boundary again (Python itself would have lost it).
		if cursorWritten {
			if prev, isStr := j.prevCursor.(string); j.hadCursor && isStr {
				_, _ = db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_scan_cursor", prev)
			} else if !j.hadCursor {
				_, _ = db.Exec("DELETE FROM session_meta WHERE key = ?", "compact_scan_cursor")
			}
			_ = db.Commit()
		}
		j.handBack = true
		return
	}
	if j.exitName != "" {
		exit(j.fun, j.exitName)
	}
	switch j.op {
	case prrOpDuplicate, prrOpMissing:
	case prrOpVanished:
		if !prrDeleteEntry(db, j.filePath) {
			j.decName = "" // the exception ends the call before the decision line
		}
	case prrOpFirst:
		if j.cacheOp == prrCacheFirstDo {
			prrUpsertCached(s, db, j.filePath, j.cacheText, j.cacheHash)
		}
		prrUpsertEntry(db, j.filePath, j.entry, j.epoch)
		// try_big_noncode_read and first_read_revive.serve archive first; when they
		// answer the read, handle_read returns without its first_read decision line.
		if j.big != nil && run(j.big, j, db, stdout) {
			j.decName = ""
			break
		}
		if j.revive != nil && prrReviveRun(j.revive, j, stdout) {
			j.decName = ""
			break
		}
		if j.shadow != nil {
			prrShadowRun(j.shadow, j, s, db)
		}
		if j.periphery != nil {
			prrPeripheryRun(j.periphery, j, db, stdout)
		}
	case prrOpChanged, prrOpDelta:
		switch j.cacheOp {
		case prrCacheAfter:
			j.entry.contentHash = j.cacheHash
			prrUpsertCached(s, db, j.filePath, j.cacheText, j.cacheHash)
			row, err := db.QueryRow("SELECT content_hash FROM cached_content WHERE file_path = ?", j.filePath)
			if err != nil || row == nil || row[0] != any(j.cacheHash) {
				j.entry.contentHash = nil
				prrDeleteCached(db, j.filePath)
			}
		case prrCacheClear:
			j.entry.contentHash = nil
			prrDeleteCached(db, j.filePath)
		case prrCacheReread:
			prrUpsertCached(s, db, j.filePath, j.cacheText, j.cacheHash)
		}
		if j.debitEv != nil {
			write(j.debitSav, j.snap)
			ptLogCompressionEvent(j.snap, *j.debitEv)
		}
		prrUpsertEntry(db, j.filePath, j.entry, j.epoch)
	case prrOpNonblocking:
		prrUpsertEntry(db, j.filePath, j.entry, j.epoch)
	case prrOpStructureDeny, prrOpBlock, prrOpOutlineDeny:
		prrUpsertEntry(db, j.filePath, j.entry, j.epoch)
	}
	if j.decName != "" {
		prrLogDecision(j.snap, j.decName, j.filePath, j.decReason, j.sessionID, j.decision)
	}
	switch j.op {
	case prrOpStructureDeny:
		if j.structBeta != nil {
			prrStructBetaRun(j.structBeta)
		}
		_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
		j.fun.outputEmitted = true
		j.fun.eventWritten = write(j.savings, j.snap)
	case prrOpBlock:
		write(j.savings, j.snap)
		_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
	case prrOpOutlineDeny:
		cmLogOutlineServed(j.snap, j.filePath, j.entry.tokensEst, j.outline.outlineTokens, j.sid)
		_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
	case prrOpDelta:
		write(j.savings, j.snap)
		ptLogCompressionEvent(j.snap, *j.comp)
		_, _ = io.WriteString(stdout, j.stdoutJSON+"\n")
	}
}

// prrUpsertCached is SessionStore.upsert_cached_content.
func prrUpsertCached(s *store.PtStore, db *platform.SqlDB, path, content, hash string) {
	if s.OverSizeCap() {
		return
	}
	if _, err := db.Exec(`INSERT INTO cached_content (file_path, content, content_hash, cached_at)
               VALUES (?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 content=excluded.content,
                 content_hash=excluded.content_hash,
                 cached_at=excluded.cached_at
            `, path, content, hash, platform.PtNow()); err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

// prrDeleteCached is SessionStore.delete_cached_content.
func prrDeleteCached(db *platform.SqlDB, path string) {
	if _, err := db.Exec("DELETE FROM cached_content WHERE file_path = ?", path); err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

// prrUpsertEntry is SessionStore.upsert_file_entry(path, entry,
// expected_reset_epoch=epoch): one IMMEDIATE transaction that drops the write
// when a reset landed since the epoch was read.
func prrUpsertEntry(db *platform.SqlDB, path string, e *prrEntry, epoch int64) {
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
		n, ok := platform.SqlColInt(cur[0])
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
	if _, err := db.Exec(ptFileReadsUpsertSQL, path, e.mtimeNS, e.sizeBytes, rangesJSON(e), e.tokensEst, e.readCount,
		e.contentHash, e.lastAccess, e.fingerprint, e.replType, e.repeat, e.structReason, e.structConf, e.lastToolUseID, e.deltaDebit); err != nil {
		_ = db.Rollback()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
	}
}
