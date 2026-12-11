package preread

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

const prrReviveReason = "large-file first read served as a code outline; use expand or a ranged Read for the full file."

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
func prrPlanRevive(job *checkpoint.PrrJob, result *codesum.PrrSummary, filePath, language, band, content, toolUseID string) bool {
	e := job.Entry
	fc, fst, ok := posttool.PtTextRead(filePath)
	if !ok {
		codemap.PrrHandOff("first_read_revive_read")
		return false
	}
	if fst.ModTime().UnixNano() != e.MtimeNS || fst.Size() != e.SizeBytes {
		return true
	}
	orig := result.FileTokens
	if orig == 0 {
		orig = pyx.PtEstimateTokens(content)
	}
	orig = min(orig, pyx.PtEstimateTokens(fc))
	if !prrNeedRedaction(job) || !quality.PtCompressionLogSure() {
		codemap.PrrHandOff("first_read_revive_redact")
		return false
	}
	safe, ok1 := redact.RedactCredentials(fc, false)
	safePath, ok2 := redact.RedactCredentials(filePath, false)
	if !ok1 || !ok2 {
		codemap.PrrHandOff("first_read_revive_redact")
		return false
	}
	key := prrHexSHA(job.Sid + "|" + filePath + "|" + strconv.FormatInt(e.MtimeNS, 10))[:16]
	expand, ok := posttool.PtExpandCommand(key)
	if !ok {
		codemap.PrrHandOff("first_read_revive_expand")
		return false
	}
	r := &checkpoint.PrrRevive{Key: key, SafeContent: safe, SafePath: safePath, Language: language, Band: band, OrigChars: pyx.RuneLen(fc),
		MtimeNS: e.MtimeNS, Size: e.SizeBytes, OrigTokens: orig, ToolUseID: toolUseID, ParentSID: job.ParentSID}
	context := "[Token Optimizer] First-read code outline.\n" + posttool.PtBuildArchivePointer(result.Text, pyx.RuneLen(fc), expand)
	limit := prrMaxAddlContext
	if prrHookContextSaved() {
		limit = prrStrictAddlContext
	}
	if pyx.RuneLen(context) <= limit {
		r.ReplTokens = pyx.PtEstimateTokens(prrReviveReason) + pyx.PtEstimateTokens(context)
		r.Serve = r.ReplTokens > 0 && r.ReplTokens < orig
	}
	if r.Serve {
		r.StdoutJSON = prrDenyJSON(prrReviveReason, context)
	}
	job.Revive = r
	return true
}

// run archives the file and, when planned, serves the outline. true = the
// read was answered (no periphery block, no first_read decision line).
func prrReviveRun(r *checkpoint.PrrRevive, j *checkpoint.PrrJob, stdout io.Writer) bool {
	st, err := os.Stat(j.FilePath)
	if err != nil || st.ModTime().UnixNano() != r.MtimeNS || st.Size() != r.Size {
		return false
	}
	if !prrArchiveRead(j.Snap, j.Sid, r.Key, r.SafeContent, r.OrigChars, r.SafePath, r.Language) || !r.Serve {
		return false
	}
	_, _ = io.WriteString(stdout, r.StdoutJSON+"\n")
	if r.ToolUseID == "" {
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
	row := `{"exposure_id":` + str(prrHexSHA(compact(j.Sid, r.ToolUseID, j.FilePath, "legacy_skeleton"))) +
		`,"session_id":` + str(prrHexSHA(j.Sid)) +
		`,"tool_use_id":` + str(prrHexSHA(r.ToolUseID)) +
		`,"path_id":` + str(prrHexSHA(compact(j.Sid, j.FilePath))) +
		`,"language":` + str(r.Language) + `,"band":` + str(r.Band) +
		`,"timestamp":` + pyx.Repr(platform.PtNow()) + `,"arm":"legacy_skeleton","read_confirmed":false`
	dir := filepath.Join(j.Snap, "diagnostics")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return true
	}
	if err := prrAppendLineCapped(filepath.Join(dir, "periphery_exposures.jsonl"), row+"}", platform.PtLogCapPeriphery); err != nil {
		return true
	}
	parent := r.ParentSID
	if parent == "" {
		parent = j.Sid
	}
	pending := row + `,"timestamp_local":` + str(pyx.PtPyNowISO(time.Now())) +
		`,"original_tokens":` + strconv.FormatInt(r.OrigTokens, 10) +
		`,"compressed_tokens":` + strconv.FormatInt(r.ReplTokens, 10) +
		`,"parent_session_id":` + str(prrHexSHA(parent)) + "}"
	_ = prrAppendLine(filepath.Join(dir, "first_read_pending.jsonl"), pending)
	return true
}
