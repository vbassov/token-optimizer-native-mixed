package main

// prr_gone.go: the Read of a file that no longer exists (read_cache.py
// _handle_read_impl, the two os.stat failures):
//
//   - no ledger entry: exit_reason "first_read", the hook returns with nothing
//     written (the Read tool reports the missing file itself);
//   - a ledger entry: the repeated-tool-use check still comes first, then the
//     entry is deleted, exit_reason "file_unavailable", and an allow decision
//     "file_deleted" is logged with the entry's tokens_est.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// prrResolveMissing is Path(raw).resolve() (non-strict) for a path whose tail does
// not exist: the normalized path's longest existing prefix is resolved, the
// missing rest is kept. Tails Windows would rewrite (a trailing dot or space,
// a reserved device name) hand off as "path".
func prrResolveMissing(raw string) (string, bool) {
	if !filepath.IsAbs(raw) {
		return "", false
	}
	raw = filepath.Clean(raw)
	tail := ""
	cur := raw
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, ok := platform.ResolveExisting(cur)
			if !ok {
				return "", false
			}
			if tail != "" {
				real = filepath.Join(real, tail)
			}
			return real, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		name := filepath.Base(cur)
		if !prrPlainName(name) {
			return "", false
		}
		tail = filepath.Join(name, tail)
		cur = parent
	}
}

func prrPlainName(n string) bool {
	if n == "" || strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") ||
		strings.ContainsAny(n, `<>:"|?*`) || strings.ContainsFunc(n, func(r rune) bool { return r < 0x20 }) {
		return false
	}
	base := strings.ToUpper(n)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
		return false
	}
	return true
}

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
