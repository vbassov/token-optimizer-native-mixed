package preread

// prr_shadow.go: read_cache._first_read_compress for the shadow cohorts, the
// part that runs for a first whole-file read of a structure-supported file of
// 16 KiB to 2 MiB: summarize it, and when the structure map would save at least
// 40% of the tokens, write the measurement the cohort edit-rate is computed
// from (an edit-rate marker in the session store, an opportunity row in
// trends.db, a control row in diagnostics/periphery_exposures.jsonl and a
// tool_outputs row) while the file itself is served in full. Cohorts that are
// promoted to active serve periphery maps instead (prr_periphery.go); a target
// skeleton after an explicit re-promotion stays in Python.

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrActiveCohorts is FIRST_READ_ACTIVE_COHORTS.
var prrActiveCohorts = map[[2]string]bool{
	{"python", "16-64KB"}: true, {"python", "64-256KB"}: true,
	{"typescript", "16-64KB"}: true, {"typescript", "64-256KB"}: true,
}

// prrStrictCap is STRICT_CONTEXT_CAPS.get(type, len(text)).
func prrStrictCap(s *codesum.PrrSummary) int {
	switch s.ReplacementType {
	case "signatures":
		return 350
	case "top_level":
		return 500
	case "skeleton":
		return 850
	case "digest":
		return 500
	}
	return pyx.RuneLen(s.Text)
}

// prrSizeBand is _first_read_size_band.
func prrSizeBand(n int64) string {
	kb := float64(n) / 1024
	switch {
	case kb < 16:
		return "<16KB"
	case kb < 64:
		return "16-64KB"
	case kb < 256:
		return "64-256KB"
	case kb < 1024:
		return "256KB-1MB"
	}
	return "1-2MB"
}

func prrHexSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// prrPlanShadow plans _first_read_compress for a whole-file first read. content
// is the text read_cache already holds (nil: the file is read afresh). false =
// hand off.
func prrPlanShadow(job *checkpoint.PrrJob, content *string, filePath, language string, size int64, toolUseID string) bool {
	var text string
	if content != nil {
		text = *content
	} else {
		fc, _, ok := posttool.PtTextRead(filePath)
		if !ok {
			codemap.PrrHandOff("read")
			return false
		}
		text = fc
	}
	result, ok := codesum.PrrSummarize(filePath, text, 0, 0, pyx.PtEstimateTokens(text), size)
	if !ok {
		codemap.PrrHandOff("first_read_structure")
		return false
	}
	if !result.Eligible {
		return true
	}
	orig := result.FileTokens
	if orig == 0 {
		orig = pyx.PtEstimateTokens(text)
	}
	skel := result.Tokens
	if orig <= 0 {
		return true
	}
	ratio := 1.0 - float64(skel)/float64(orig)
	if ratio < 0.40 {
		return true
	}
	band := prrSizeBand(size)
	if prrActiveCohorts[[2]string{language, band}] {
		served, ok := prrPlanActive(job, result, filePath, language, band, text, toolUseID) // prr_periphery.go
		if !ok {
			return false
		}
		if served {
			return true
		}
	}
	if !prrNeedRedaction(job) || !quality.PtCompressionLogSure() {
		codemap.PrrHandOff("redact")
		return false
	}
	safePath, ok1 := redact.RedactCredentials(filePath, false)
	safeSkel, ok2 := redact.RedactCredentials(result.Text, false)
	if !ok1 || !ok2 {
		codemap.PrrHandOff(redact.RdRefusalTag())
		return false
	}
	if _, ok := redact.RedactCredentials(language, false); !ok {
		codemap.PrrHandOff(redact.RdRefusalTag())
		return false
	}
	roundedRatio := pyx.RoundN(pyx.Fl(ratio), 4).Value()
	sh := &checkpoint.PrrShadow{
		MarkerKey: "shadow_fr:" + safePath,
		Marker:    pyx.JsonObj{{K: "lang", V: language}, {K: "band", V: band}, {K: "ratio", V: roundedRatio}, {K: "resolved", V: int64(0)}},
		Event: checkpoint.PtCompressionEvent{Feature: "first_read_skeleton", SessionID: job.Sid, CommandPattern: language, Tier: "opportunity",
			Detail: "shadow size_bytes=" + strconv.FormatInt(size, 10), OriginalTokens: orig, CompressedTokens: skel, QualityPreserved: true},
		Language: language, Band: band,
	}
	cutPath := codesum.PrrRuneHead(safePath, 500)
	id := "fr_shadow_" + prrHexSHA(job.Sid + "|" + filePath)[:16]
	hash := prrHexSHA(codesum.PrrRuneHead(result.Text, 10000))[:16]
	index, idxTrunc := posttool.PtBoundIndex(safeSkel)
	sh.ToolOutput = []any{id, "Read", "read", cutPath, hash, int64(pyx.RuneLen(result.Text)), skel, codesum.PrrRuneHead(safeSkel, 1500),
		float64(0), cutPath, language, "first_read_skeleton", index, nil, idxTrunc}
	job.Shadow = sh
	job.ToolUseID = toolUseID
	return true
}

// prrRecordControl is _measure.periphery_exposure.record_control for one path.
func prrRecordControl(snap, sessionID, toolUseID, path, language, band string) {
	if sessionID == "" || toolUseID == "" {
		return
	}
	compact := func(items ...string) string {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = pyx.JsonDumps(it, true, false)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	str := func(s string) string { return pyx.JsonDumps(s, true, false) }
	row := `{"exposure_id":` + str(prrHexSHA(compact(sessionID, toolUseID, path, "no_map"))) +
		`,"session_id":` + str(prrHexSHA(sessionID)) +
		`,"tool_use_id":` + str(prrHexSHA(toolUseID)) +
		`,"path_id":` + str(prrHexSHA(compact(sessionID, path))) +
		`,"language":` + str(language) + `,"band":` + str(band) +
		`,"timestamp":` + pyx.Repr(platform.PtNow()) + `,"arm":"no_map","read_confirmed":false}`
	dir := filepath.Join(snap, "diagnostics")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLineCapped(filepath.Join(dir, "periphery_exposures.jsonl"), row, platform.PtLogCapPeriphery)
}

// run writes the shadow measurement in Python's order.
func prrShadowRun(sh *checkpoint.PrrShadow, j *checkpoint.PrrJob, s *store.PtStore, db *platform.SqlDB) {
	marker := append(pyx.JsonObj{{K: "ts", V: platform.PtNow()}}, sh.Marker...)
	if _, err := db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", sh.MarkerKey, pyx.JsonDumps(marker, true, false)); err != nil {
		_ = db.Rollback()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return
	}
	posttool.PtLogCompressionEvent(j.Snap, sh.Event)
	prrRecordControl(j.Snap, j.Sid, j.ToolUseID, j.FilePath, sh.Language, sh.Band)
	sh.ToolOutput[8] = platform.PtNow()
	_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "tool_output"}, {K: "values", V: sh.ToolOutput}})
}
