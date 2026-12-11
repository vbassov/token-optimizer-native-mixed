package preread

// prr_structbeta.go: read_cache's structure-map beta telemetry. With
// v5_structure_map_beta on, an unchanged re-read answered with its structure
// map also logs measure._log_compression_event("structure_map", ...) into
// trends.db, after the decision line and before the deny is emitted.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrPlanStructBeta resolves the row read-only (false: hand off).
func prrPlanStructBeta(sid string, tokens int64, summary *codesum.PrrSummary, name, language string, repeat int64) (*checkpoint.PrrStructBeta, bool) {
	return codemap.PrrTry(func() *checkpoint.PrrStructBeta {
		e, live := quality.PtQualityEnvLive(time.Now())
		if !live {
			pyx.PtQFail("structure beta: no quality environment")
		}
		ev := quality.PlanCompressionEvent(e, quality.PtQCompressionEvent{
			Feature:        "structure_map",
			OriginalText:   strings.Repeat(" ", int(tokens*4)), // proxy
			CompressedText: summary.Text,
			SessionID:      sid,
			Detail: "type=" + summary.ReplacementType + " confidence=" + strconv.FormatFloat(summary.Confidence, 'f', 2, 64) +
				" repeat=" + strconv.FormatInt(repeat, 10) + " lang=" + language,
			Verified: false, // we don't know if AI would have used full file
		})
		cmd, ok := redact.RedactCredentials("Read:"+name, false)
		if !ok {
			redact.RdTrace("the credential redactor refused a file name; no structure-map telemetry row is written")
			return nil // fail closed: the row is not stored, the Read is still answered
		}
		return &checkpoint.PrrStructBeta{E: e, Ev: ev, Cmd: cmd}
	})
}

// prrLogUnexpectedTool is read_cache._log_unexpected_tool with quiet=True: one
// sorted-key JSON line in SNAPSHOT_DIR/diagnostics/unexpected_tool_invocations.jsonl
// (OSError swallowed, nothing on stderr).
func prrLogUnexpectedTool(snap, toolName string) {
	dir := filepath.Join(snap, "diagnostics")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	line := pyx.JsonDumps(pyx.JsonObj{
		{K: "ts", V: float64(time.Now().UnixNano()) / 1e9},
		{K: "tool_name", V: toolName},
		{K: "event", V: "read_cache_invoked_for_non_read_tool"},
	}, true, true) + "\n"
	_ = platform.PtAppendLog(filepath.Join(dir, "unexpected_tool_invocations.jsonl"), []byte(line), 0o600, platform.PtLogCapDiagnostic)
}

// run is the INSERT of trends._log_compression_event (errors are swallowed).
// A trends.db that stays locked past a short wait queues the row for collect
// (trends_spool.go) instead of holding the Read hook up to 5 s.
func prrStructBetaRun(b *checkpoint.PrrStructBeta) {
	if b.Ev == nil {
		return // _init_trends_db raised: _log_compression_event wrote nothing
	}
	path, ok := b.E.TrendsDB()
	if !ok {
		return
	}
	store.TrendsWriteOrSpool(path, quality.PtQCompressionRow(b.Ev, b.Cmd))
}
