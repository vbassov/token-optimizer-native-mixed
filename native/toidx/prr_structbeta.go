package main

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
)

type prrStructBeta struct {
	e   *ptQEnv
	ev  *ptQPlannedEvent
	cmd any // command_pattern after redaction
}

// prrPlanStructBeta resolves the row read-only (false: hand off).
func prrPlanStructBeta(sid string, tokens int64, summary *prrSummary, name, language string, repeat int64) (*prrStructBeta, bool) {
	return prrTry(func() *prrStructBeta {
		e, live := ptQualityEnvLive(time.Now())
		if !live {
			ptQFail("structure beta: no quality environment")
		}
		ev := e.planCompressionEvent(ptQCompressionEvent{
			feature:        "structure_map",
			originalText:   strings.Repeat(" ", int(tokens*4)), // proxy
			compressedText: summary.text,
			sessionID:      sid,
			detail: "type=" + summary.replacementType + " confidence=" + strconv.FormatFloat(summary.confidence, 'f', 2, 64) +
				" repeat=" + strconv.FormatInt(repeat, 10) + " lang=" + language,
			verified: false, // we don't know if AI would have used full file
		})
		cmd, ok := redactCredentials("Read:"+name, false)
		if !ok {
			ptQFail("credential redaction this port cannot judge")
		}
		return &prrStructBeta{e: e, ev: ev, cmd: cmd}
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
	line := pyDumps(pyObj{
		{"ts", float64(time.Now().UnixNano()) / 1e9},
		{"tool_name", toolName},
		{"event", "read_cache_invoked_for_non_read_tool"},
	}, true, true) + "\n"
	f, err := os.OpenFile(filepath.Join(dir, "unexpected_tool_invocations.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// run is the INSERT of trends._log_compression_event (errors are swallowed).
func (b *prrStructBeta) run() {
	if b.ev == nil {
		return // _init_trends_db raised: _log_compression_event wrote nothing
	}
	path, ok := b.e.trendsDB()
	if !ok {
		return
	}
	db, err := pyConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.close()
	_, _ = db.exec("PRAGMA busy_timeout=5000")
	p := b.ev
	_, err = db.exec("INSERT INTO compression_events "+
		"(timestamp, session_id, session_uuid, feature, command_pattern, original_tokens, "+
		"compressed_tokens, compression_ratio, quality_preserved, verified, detail, model, tier, origin) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		ptPyNowISO(time.Now()), p.sessionID, p.sessionUUID, p.feature, b.cmd, p.original, p.compressed, p.ratio,
		int64(1), p.verified, p.detail, p.model, p.tier, ptRunOrigin())
	if err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}
