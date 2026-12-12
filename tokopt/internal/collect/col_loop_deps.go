package collect

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// col_loop_deps.go: what package P3 (col_loop/col_claims/col_agg) calls in
// other packages, behind variables so unit tests can stub them. They point
// at P1/P2's functions.

var (
	// P1 upgrade_drain_control.session_write (ok=false is None; a raised
	// sqlite error panics with store.ColDBFail, recovered by colSW).
	colDepSessionWrite = store.ColSessionWrite

	// P1 session_activity.ensure_activity_schema(conn) (errors propagate).
	colDepEnsureActivitySchema = func(db *platform.SQLDB) { colMust(store.ColEnsureActivitySchema(db)) }

	// P1 runtime_env.run_origin().
	colDepRunOrigin = store.ColRunOrigin

	// P2 _parse_session_jsonl(path) (nil = None). The memoized value itself,
	// shared: never mutate the result (colIngest deep-copies what it rolls up).
	DepParseSession              = ledger.ColParseSessionShared
	ColDepFindAllJSONL           = FindAllJSONL                          // P2 _find_all_jsonl_files(None)
	ColDepSessionSubagentFiles   = colSessionSubagentFiles               // P2 _session_subagent_files
	ColDepSessionCopyFiles       = colSessionCopyFiles                   // P2 _session_copy_files
	colDepExtractSkillsAndAgents = colExtractSkillsAndAgentsFromSubagent // P2
)

// CanonicalUUID is sessions._canonical_session_uuid(path) ("" = None).
func CanonicalUUID(path string) string { return colCanonicalSessionUUID(path) }
