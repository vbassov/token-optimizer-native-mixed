package checkpoint

// ss_compact.go: the three continuity steps of hooks/sessionstart_runner.py:
//
//	_sub_compact_restore_compact      measure.compact_restore(sid, is_compact=True)   ss_compact_restore.go
//	_sub_clear_compacted              _clear_resume_dedup_markers + read_cache
//	                                  .handle_clear_compacted(payload, quiet=True)     ss_compact_clear.go
//	_sub_compact_restore_new_session  the once-mark, then compact_restore(sid,
//	                                  new_session_only=True) on a plain startup      ss_compact_pointer.go
//
// compact_restore prints into a redirect_stdout buffer the runner appends to
// the envelope parts; an exception inside it loses that buffer and lands in
// the diagnostics log. Every shape that would raise there hands off instead
// (pyx.PtQFail), so the native output is always the complete buffer. The steps
// decide before they write wherever Python's own order allows it.

import (
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The three steps live in ss_compact_restore.go, ss_compact_pointer.go and
// ss_compact_clear.go.
func init() {
	SsStepCompactRestore = ssCompactRestoreStep
	SsStepNewSession = ssNewSessionStep
	SsStepClearCompacted = ssClearCompactedStep
}

// SsSIDArg is the payload's session_id as compact_restore uses it: "" for a
// falsy value (sid_safe None). A truthy non-str goes to Python
// (sanitize_session_id of it is not reproduced).
func SsSIDArg(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	if !pyx.PyTruthy(v) {
		return ""
	}
	pyx.PtQFail("session_id of an unusual type")
	return ""
}

// restoreBudget is `_runner_budget(measure._int_env("TOKEN_OPTIMIZER_COMPACT_RESTORE_BUDGET", 8)) >= 0.1`.
func restoreBudget(c *settings.SsCtx) bool {
	def := quality.IntEnv(c.Env, "TOKEN_OPTIMIZER_COMPACT_RESTORE_BUDGET", 8)
	return Budget(c, float64(def), -1) >= 0.1
}

// SsCheckpoints is list_checkpoints() with each path spelled as
// _safe_checkpoint_file returns it: CHECKPOINT_DIR.resolve() joined with the
// file name (the name itself is never a link: _safe_checkpoint_file drops those).
func SsCheckpoints(e *platform.Env) []quality.PtQCheckpoint {
	cps := quality.ListCheckpoints(e)
	if len(cps) == 0 {
		return nil
	}
	real, ok := platform.ResolveExisting(quality.CheckpointDir(e))
	if !ok {
		pyx.PtQFail("checkpoint dir whose realpath this port cannot spell")
	}
	for i := range cps {
		cps[i].Path = filepath.Join(real, cps[i].Filename)
	}
	return cps
}

// ssIter is `for x in (v or [])` over a decoded JSON value: a list's items, a
// str's characters, a dict's keys. ok=false where Python raises TypeError (a
// number, True).
func ssIter(v any) ([]any, bool) {
	if !pyx.PtQTruthy(v) {
		return nil, true
	}
	switch x := v.(type) {
	case []any:
		return x, true
	case string:
		out := make([]any, 0, len(x))
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, true
	case pyx.JsonObj:
		out := make([]any, 0, len(x))
		for _, kv := range x {
			out = append(out, kv.K)
		}
		return out, true
	}
	return nil, false
}

// ssSafeFlagName is re.sub(r"[^a-zA-Z0-9_-]", "", s).
func ssSafeFlagName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
