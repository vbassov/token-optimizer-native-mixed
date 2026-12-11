package preread

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	prrOpMissing  checkpoint.PrrOp = 100 + iota // no entry, no file: nothing is written
	prrOpVanished                               // an entry whose file is gone: the entry is deleted
)

// prrPlanGone plans a Read whose os.Stat failed: any OSError takes this path.
func prrPlanGone(job *checkpoint.PrrJob, view *checkpoint.PrrView, mode, language string, saveCtx bool, filePath string, offset, limit int64, toolUseID string) *checkpoint.PrrJob {
	if view.Entry == nil {
		job.Fun.State = prrBoolp(false)
		job.ExitName = "first_read"
		job.Op = prrOpMissing
		return job
	}
	e, ok := prrEntryFromRow(view.Entry)
	if !ok {
		return prrNo("entry_shape")
	}
	job.Fun.State = prrBoolp(true)
	if toolUseID != "" && e.LastToolUseID == toolUseID {
		job.Op = prrOpDuplicate
		job.ExitName = "duplicate_tool_use"
		job.DecName, job.DecReason = "allow", "same_tool_use_id"
		job.Decision = prrDecisionExtra(mode, language, false, "same_tool_use_id", offset, limit, nil, e.TokensEst, 0, 0, nil, 0, saveCtx, nil)
		return job
	}
	job.Op = prrOpVanished
	job.ExitName = "file_unavailable"
	job.DecName, job.DecReason = "allow", "file_deleted"
	job.Decision = prrDecisionExtra(mode, language, false, "file_deleted", offset, limit, nil, e.TokensEst, 0, 0, nil, 0, saveCtx, nil)
	return job
}

// prrDeleteEntry is SessionStore.delete_file_entry; false when the DELETE or the
// commit failed (Python lets that exception end the call before the decision line).
func prrDeleteEntry(db *platform.SqlDB, path string) bool {
	if _, err := db.Exec("DELETE FROM file_reads WHERE file_path = ?", path); err != nil {
		_ = db.Rollback()
		return false
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return false
	}
	return true
}
