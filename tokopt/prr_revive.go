package main

// prr_revive.go: _measure/first_read_revive for an active first-read cohort.
// enabled() is answered exactly (a numeric promotion stamp for the cohort, an
// equal target_skeleton_v1 marker, the cohort not demoted); serve() re-reads
// the file, archives it (archive_original, before any of its checks can
// decline), then denies the read with the target's code outline and an
// archive pointer when the outline fits the context cap and saves tokens, and
// records the outline exposure (periphery_exposures.jsonl, arm
// "legacy_skeleton") and the pending confirmation row
// (diagnostics/first_read_pending.jsonl). When serve() declines, the
// periphery path (prr_periphery.go) runs as in Python.

import (
	"encoding/json"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const prrReviveReason = "large-file first read served as a code outline; use expand or a ranged Read for the full file."

// prrRevive is a planned first_read_revive.serve.
type prrRevive struct {
	key, safeContent, safePath, language, band string
	origChars                                  int
	mtimeNS, size                              int64
	serve                                      bool // the outline passes the cap and token checks
	stdoutJSON                                 string
	origTokens, replTokens                     int64
	toolUseID, parentSID                       string
}

// prrPyNum is a JSON number as json.loads makes it: an exact rational, or a
// non-finite float (inf=true).
func prrPyNum(n json.Number) (r *big.Rat, isInt, inf bool) {
	if pyx.NumberIsInt(n) {
		z, ok := new(big.Int).SetString(pyx.IntRepr(n), 10)
		if !ok {
			return nil, true, true
		}
		return new(big.Rat).SetInt(z), true, false
	}
	f := pyx.FloatOf(n)
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, false, true
	}
	return new(big.Rat).SetFloat64(f), false, false
}

// prrReviveEnabled is first_read_revive.enabled(sidecar, language, band);
// ok=false when the port cannot judge the sidecar.
func prrReviveEnabled(snap, language, band string) (enabled, ok bool) {
	raw, err := os.ReadFile(filepath.Join(snap, prrTripwireSidecar))
	if err != nil {
		return false, true // OSError
	}
	if !utf8.Valid(raw) || strings.HasPrefix(string(raw), "\xef\xbb\xbf") {
		return false, true // ValueError
	}
	v, err := pyx.JsonLoads(string(raw))
	if err != nil {
		if err == pyx.ErrPyJSONUnsure {
			return false, false
		}
		return false, true
	}
	d, isDict := v.(pyx.JsonObj)
	if !isDict {
		return false, true // TypeError
	}
	pv, has := pyx.JsonObjGet(d, "promoted_at")
	if !has {
		return false, true
	}
	demoted, has := pyx.JsonObjGet(d, "demoted")
	if !has {
		return false, true
	}
	promoted, isDict := pv.(pyx.JsonObj)
	if !isDict {
		return false, true
	}
	key := language + "|" + band
	stamp, has := pyx.JsonObjGet(promoted, key)
	if !has {
		return false, true
	}
	marker, _ := pyx.JsonObjGet(promoted, "target_skeleton_v1|"+key)
	list, isList := demoted.([]any)
	if !isList {
		return false, true
	}
	for _, it := range list {
		if pair, isPair := it.([]any); isPair && len(pair) == 2 && pair[0] == any(language) && pair[1] == any(band) {
			return false, true
		}
	}
	sn, isNum := stamp.(json.Number)
	if !isNum {
		return false, true // bool, str, None, NaN/Infinity (not finite) or a container
	}
	sr, sInt, sInf := prrPyNum(sn)
	if sInf {
		return false, true // not finite (OverflowError for a huge int)
	}
	if sInt && math.IsInf(pyx.FloatOf(sn), 0) {
		return false, true // math.isfinite(int) raises OverflowError
	}
	if sr.Sign() <= 0 {
		return false, true
	}
	mn, isNum := marker.(json.Number)
	if !isNum {
		return false, true
	}
	mr, _, mInf := prrPyNum(mn)
	if mInf {
		return false, true
	}
	return mr.Cmp(sr) == 0, true
}

// prrPlanRevive plans serve(); false = hand off. job.revive stays nil when
// serve() returns before archiving (the file changed since handle_read's stat).
func prrPlanRevive(job *prrJob, result *codesum.PrrSummary, filePath, language, band, content, toolUseID string) bool {
	e := job.entry
	fc, fst, ok := ptTextRead(filePath)
	if !ok {
		prrHandOff("first_read_revive_read")
		return false
	}
	if fst.ModTime().UnixNano() != e.mtimeNS || fst.Size() != e.sizeBytes {
		return true
	}
	orig := result.FileTokens
	if orig == 0 {
		orig = pyx.PtEstimateTokens(content)
	}
	orig = min(orig, pyx.PtEstimateTokens(fc))
	if !prrNeedRedaction(job) || !quality.PtCompressionLogSure() {
		prrHandOff("first_read_revive_redact")
		return false
	}
	safe, ok1 := redact.RedactCredentials(fc, false)
	safePath, ok2 := redact.RedactCredentials(filePath, false)
	if !ok1 || !ok2 {
		prrHandOff("first_read_revive_redact")
		return false
	}
	key := prrHexSHA(job.sid + "|" + filePath + "|" + strconv.FormatInt(e.mtimeNS, 10))[:16]
	expand, ok := ptExpandCommand(key)
	if !ok {
		prrHandOff("first_read_revive_expand")
		return false
	}
	r := &prrRevive{key: key, safeContent: safe, safePath: safePath, language: language, band: band, origChars: pyx.RuneLen(fc),
		mtimeNS: e.mtimeNS, size: e.sizeBytes, origTokens: orig, toolUseID: toolUseID, parentSID: job.parentSID}
	context := "[Token Optimizer] First-read code outline.\n" + ptBuildArchivePointer(result.Text, pyx.RuneLen(fc), expand)
	limit := prrMaxAddlContext
	if prrHookContextSaved() {
		limit = prrStrictAddlContext
	}
	if pyx.RuneLen(context) <= limit {
		r.replTokens = pyx.PtEstimateTokens(prrReviveReason) + pyx.PtEstimateTokens(context)
		r.serve = r.replTokens > 0 && r.replTokens < orig
	}
	if r.serve {
		r.stdoutJSON = prrDenyJSON(prrReviveReason, context)
	}
	job.revive = r
	return true
}

// run archives the file and, when planned, serves the outline. true = the
// read was answered (no periphery block, no first_read decision line).
func prrReviveRun(r *prrRevive, j *prrJob, stdout io.Writer) bool {
	st, err := os.Stat(j.filePath)
	if err != nil || st.ModTime().UnixNano() != r.mtimeNS || st.Size() != r.size {
		return false
	}
	if !prrArchiveRead(j.snap, j.sid, r.key, r.safeContent, r.origChars, r.safePath, r.language) || !r.serve {
		return false
	}
	_, _ = io.WriteString(stdout, r.stdoutJSON+"\n")
	if r.toolUseID == "" {
		return true
	}
	// record_target_outline, then the pending row (rows[0] plus the measurement).
	compact := func(items ...string) string {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = pyx.JsonDumps(it, true, false)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	str := func(s string) string { return pyx.JsonDumps(s, true, false) }
	row := `{"exposure_id":` + str(prrHexSHA(compact(j.sid, r.toolUseID, j.filePath, "legacy_skeleton"))) +
		`,"session_id":` + str(prrHexSHA(j.sid)) +
		`,"tool_use_id":` + str(prrHexSHA(r.toolUseID)) +
		`,"path_id":` + str(prrHexSHA(compact(j.sid, j.filePath))) +
		`,"language":` + str(r.language) + `,"band":` + str(r.band) +
		`,"timestamp":` + pyx.Repr(platform.PtNow()) + `,"arm":"legacy_skeleton","read_confirmed":false`
	dir := filepath.Join(j.snap, "diagnostics")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return true
	}
	if err := prrAppendLineCapped(filepath.Join(dir, "periphery_exposures.jsonl"), row+"}", platform.PtLogCapPeriphery); err != nil {
		return true
	}
	parent := r.parentSID
	if parent == "" {
		parent = j.sid
	}
	pending := row + `,"timestamp_local":` + str(pyx.PtPyNowISO(time.Now())) +
		`,"original_tokens":` + strconv.FormatInt(r.origTokens, 10) +
		`,"compressed_tokens":` + strconv.FormatInt(r.replTokens, 10) +
		`,"parent_session_id":` + str(prrHexSHA(parent)) + "}"
	_ = prrAppendLine(filepath.Join(dir, "first_read_pending.jsonl"), pending)
	return true
}
