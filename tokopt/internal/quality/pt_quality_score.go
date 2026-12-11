package quality

// pt_quality_score.go: compute_quality_score, part of the due quality tick,
// ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py: the detectors
// detect_stale_reads / detect_reread_loops / detect_bloated_results /
// detect_duplicates (796-982), sanitize_session_id (114), the live-fill.json
// read, and compute_quality_score itself (1135-1682). The window and curve
// helpers live in pt_quality_window.go, the recovery panel and continuity in
// pt_quality_recovery.go, the Python number rules in pyn.go.
//
// Pure and read-only: it reads the environment, settings/config JSON,
// <QUALITY_CACHE_DIR>/live-fill.json and (for sessions with compactions)
// trends.db, and writes nothing. The result is the dict Python returns, as a
// pyx.JsonObj with the same keys, order and JSON scalar types, so
// pyx.JsonDumps(result, true, false) is json.dump's text.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PtQualityData is the quality_data dict compute_quality_score reads: what
// quality_archive._parse_jsonl_for_quality (465-793) returns, or
// quality_cache's "unmeasured" fallback dict (5339-5344). Tuples become small
// structs; Python ints are int64, floats float64.
//
// Slice B2 fills it. Shapes B2 must keep (or hand off):
//   - Reads/Writes paths are the tool input's file_path; Python keeps any
//     truthy JSON value there and hashes it, so B2 hands off when it is not
//     a str. TS is the record "timestamp" as decoded (any JSON value).
//   - ToolResults.ToolID is block.get("tool_use_id", "") as decoded (any).
//   - Messages: (index, "user"/"assistant", len(text), is_substantive).
//   - ContextTokens: an int from usage, or compactMetadata.postTokens when it
//     is an int or float (a bool there is mapped to the int 0/1; an int
//     beyond int64 hands off). Non-finite floats make this slice hand off.
//   - ModelContextWindow: _context_window_for_model_str(model); B2 computes
//     it with (*platform.Env).contextWindowForModelStr.
//   - CompactionEvents: the finalized boundary dicts (insertion order of the
//     parser's dict literal plus matched_calls, eligible, pre, post,
//     end_epoch, ts_epoch), with Go ints as int64, floats as float64, bools,
//     nil, strings, nested dicts as pyx.JsonObj and lists as []any; raw JSON values
//     (trigger, pre_tokens, post_tokens, host_version, ts) as pyx.JsonLoads
//     decodes them (json.Number, float64 for NaN/Infinity, pyx.JsonObj, []any).
//     compute_quality_score writes into these dicts like Python does.
//   - Unmeasured is true only for the fallback dict, which has no
//     context_tokens, model, model_context_window, compaction_events,
//     safe_pause, first_ts/last_ts, _quality_checkpoint or
//     _parsed_from_offset keys (the zero values here stand for "absent").
type PtQualityData struct {
	ParseReason       *string // "parse_reason": None, "no_messages", "unreadable", "too_large"
	QualityCheckpoint any     // "_quality_checkpoint": opaque here (B2/B3), nil = None
	ParsedFromOffset  int64   // "_parsed_from_offset"

	Reads           []ptQFileOp     // "reads": (index, path, timestamp)
	Writes          []ptQFileOp     // "writes": (index, path, timestamp)
	ToolResults     []ptQToolResult // "tool_results": (index, tool_id, size_chars, False)
	ToolResultMeta  []pyx.JsonObj   // "tool_result_meta": {index, tool_id, tool_name, size, is_failure}
	SystemReminders []ptQReminder   // "system_reminders": (index, sha256[:16], size_chars)
	Messages        []ptQMessage    // "messages": (index, role, text_length, is_substantive)
	AgentDispatches []ptQDispatch   // "agent_dispatches": (index, prompt_size, result_size)
	Decisions       []ptQDecision   // "decisions": (index, snippet)

	Compactions  int64 // "compactions"
	ToolCalls    int64 // "tool_calls"
	SafePause    bool  // "safe_pause"
	TotalEntries int64 // "total_entries"

	ContextTokens      *pyx.Num      // "context_tokens": None or int/float
	Model              *string       // "model": None or a non-empty str
	CompactionEvents   []pyx.JsonObj // "compaction_events"
	FirstTS, LastTS    *float64      // "first_ts" / "last_ts": epoch seconds or None
	ModelContextWindow *int64        // "model_context_window": None or int

	// quality_cache's fallback when the parse failed.
	Unmeasured           bool // "unmeasured": True
	LastMeasuredScore    any  // "last_measured_score": any JSON value from the old cache
	HasLastMeasuredScore bool
}

type ptQFileOp struct {
	Index int64
	Path  string
	TS    any
}

type ptQToolResult struct {
	Index  int64
	ToolID any
	Size   int64
}

type ptQReminder struct {
	Index int64
	Hash  string
	Size  int64
}

type ptQMessage struct {
	Index       int64
	Role        string
	TextLen     int64
	Substantive bool
}

type ptQDispatch struct {
	Index      int64
	PromptSize int64
	ResultSize int64
}

type ptQDecision struct {
	Index   int64
	Snippet string
}

// ComputeQualityScore recovers the port's hand-off panics as ok=false.
func ComputeQualityScore(e *platform.Env, qd *PtQualityData, sessionID string) (pyx.JsonObj, bool) {
	res, err := platform.SkipValue(func() pyx.JsonObj { return ComputeQualityScoreRaw(e, qd, sessionID) })
	return res, err == nil
}

// ---- detectors -------------------------------------------------------------------------

type ptQPathIdx struct {
	path string
	idx  int64
}

// PtDetectStaleReads is detect_stale_reads: the (path, read index) pairs
// flagged, their count and estimated_waste_tokens.
func PtDetectStaleReads(qd *PtQualityData) (map[ptQPathIdx]bool, int64, int64) {
	writesBy := map[string][]int64{}
	for _, w := range qd.Writes {
		writesBy[w.Path] = append(writesBy[w.Path], w.Index)
	}
	readsBy := map[string][]int64{}
	for _, r := range qd.Reads {
		readsBy[r.Path] = append(readsBy[r.Path], r.Index)
	}
	for _, l := range writesBy {
		sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	}
	for _, l := range readsBy {
		sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	}
	stale := map[ptQPathIdx]bool{}
	var count, waste int64
	for _, r := range qd.Reads {
		pw := writesBy[r.Path]
		if len(pw) == 0 {
			continue
		}
		hasPrior, hasLater := false, false
		var firstLater int64
		for _, w := range pw {
			if w < r.Index {
				hasPrior = true
			}
			if w > r.Index && !hasLater {
				hasLater, firstLater = true, w
			}
		}
		if hasPrior {
			stale[ptQPathIdx{r.Path, r.Index}] = true
			count++
			waste += 2000
			continue
		}
		if !hasLater {
			continue
		}
		if pyx.SubN(pyx.I(firstLater), pyx.I(r.Index)).I > 120 {
			laterRead := false
			for _, x := range readsBy[r.Path] {
				if x > r.Index {
					laterRead = true
					break
				}
			}
			if !laterRead {
				stale[ptQPathIdx{r.Path, r.Index}] = true
				count++
				waste += 1000
			}
		}
	}
	return stale, count, waste
}

// ptDetectRereadLoops is detect_reread_loops over the last `window` reads:
// the paths read 3+ times (first-seen order), their count, the excess reads.
func ptDetectRereadLoops(qd *PtQualityData, window int64) ([]string, int64) {
	reads := qd.Reads[pyx.SliceTailStart(len(qd.Reads), window):]
	counts := map[string]int64{}
	var order []string
	for _, r := range reads {
		if _, seen := counts[r.Path]; !seen {
			order = append(order, r.Path)
		}
		counts[r.Path]++
	}
	var paths []string
	var excess int64
	for _, p := range order {
		if c := counts[p]; c >= 3 {
			paths = append(paths, p)
			excess += c - 1
		}
	}
	return paths, excess
}

// ptDetectBloatedResults is detect_bloated_results: the indexes of results of
// 4000+ characters with no substantive assistant message within the next
// 10 entries, their count and estimated_waste_tokens.
func ptDetectBloatedResults(qd *PtQualityData) (map[int64]bool, int64, int64) {
	bloated := map[int64]bool{}
	var count, waste int64
	for _, tr := range qd.ToolResults {
		if tr.Size < 4000 {
			continue
		}
		referenced := false
		for _, m := range qd.Messages {
			if m.Index > tr.Index && m.Role == "assistant" && m.Substantive {
				referenced = true
				break
			}
			if m.Index > pyx.AddN(pyx.I(tr.Index), pyx.I(10)).I {
				break
			}
		}
		if !referenced {
			bloated[tr.Index] = true
			count++
			waste = pyx.AddN(pyx.I(waste), pyx.I(pyx.TruncInt(pyx.DivN(pyx.I(tr.Size), pyx.Fl(4.0)).F))).I
		}
	}
	return bloated, count, waste
}

// ptDetectDuplicates is detect_duplicates: duplicates, estimated_waste_tokens.
func ptDetectDuplicates(qd *PtQualityData) (int64, int64) {
	seen := map[string]bool{}
	var dups, waste int64
	for _, r := range qd.SystemReminders {
		if seen[r.Hash] {
			dups++
			waste = pyx.AddN(pyx.I(waste), pyx.I(pyx.TruncInt(pyx.DivN(pyx.I(r.Size), pyx.Fl(4.0)).F))).I
		} else {
			seen[r.Hash] = true
		}
	}
	return dups, waste
}

// ---- live fill -------------------------------------------------------------------------

type ptQLiveFill struct {
	ok     bool
	host   float64  // host_fill_pct
	age    float64  // host_fill_age_s
	tokens *pyx.Num // host_live_tokens
}

const ptQMaxLiveFill = 1 << 20

// readLiveFill is the live-fill.json try block of compute_quality_score up
// to the age gate. ok=false: the block raised one of the caught exceptions
// (or the reading is another session's).
func readLiveFill(e *platform.Env, sessionID string) ptQLiveFill {
	p := filepath.Join(e.CacheDir, "live-fill.json")
	st, err := os.Stat(p)
	if err != nil {
		return ptQLiveFill{} // exists() False
	}
	if st.Size() > ptQMaxLiveFill {
		pyx.PtQFail("live-fill.json too large")
	}
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return ptQLiveFill{} // OSError, UnicodeDecodeError
	}
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		if err == pyx.ErrPyJSONDecode {
			return ptQLiveFill{}
		}
		pyx.PtQFail("live-fill.json JSON this port cannot judge")
	}
	live, isObj := v.(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("live.get on a non-dict escapes compute_quality_score")
	}
	ts, has := pyx.JsonObjGet(live, "timestamp")
	if !has {
		ts = int64(0)
	}
	var tsSec float64 // live.get("timestamp", 0) / 1000
	switch ts.(type) {
	case nil, string, []any, pyx.JsonObj:
		return ptQLiveFill{} // TypeError
	}
	tsSec = pyx.DivN(pyx.PtQMustNum(ts), pyx.I(1000)).F
	nowF := float64(e.Now.UnixNano()) / 1e9
	age := float64(nowF - tsSec)
	liveSid := ""
	if v, _ := pyx.JsonObjGet(live, "session_id"); pyx.PtQTruthy(v) {
		liveSid = pyx.PtQStr(v)
	}
	if pyx.PtSanitizeSessionID(liveSid) != pyx.PtSanitizeSessionID(sessionID) {
		return ptQLiveFill{}
	}
	up, has := pyx.JsonObjGet(live, "used_percentage")
	if !has {
		return ptQLiveFill{} // KeyError
	}
	used, res := pyx.FloatAny(up)
	if res != pyx.FloatOK || math.IsInf(used, 0) || math.IsNaN(used) {
		return ptQLiveFill{} // TypeError / ValueError
	}
	host := pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0.0), pyx.Fl(used/100.0))).F
	var tokens *pyx.Num
	if lt, _ := pyx.JsonObjGet(live, "context_tokens"); lt != nil {
		if n, isNum := pyx.PtQNumOf(lt); isNum && pyx.GT(n, pyx.I(0)) {
			n.Float() // an int beyond 2**53 would need exact int/float mixing
			tokens = &n
		}
	}
	return ptQLiveFill{ok: true, host: host, age: age, tokens: tokens}
}

// ---- the score ---------------------------------------------------------------------------

var (
	ptQRHWeights = []struct {
		k string
		w float64
	}{{"context_fill_degradation", 5.0 / 7.0}, {"absolute_waste_tokens", 2.0 / 7.0}}
	ptQSEWeights = []struct {
		k string
		w float64
	}{{"stale_reads", 0.30}, {"bloated_results", 0.30}, {"decision_density", 0.20}, {"agent_efficiency", 0.20}}
	ptQFillWarn = []struct {
		at      float64
		level   string
		message string
	}{{0.85, "CRITICAL", "85% context fill, compact now"}, {0.75, "WARNING", "75% context fill, consider compacting"}}
)

const PtQualityScoreVersion = 3

func ptQNumPtr(n pyx.Num) *pyx.Num { return &n }

func ptQDetail(n int64, withN, without string) string {
	if n != 0 {
		return strconv.FormatInt(n, 10) + withN
	}
	return without
}

func ComputeQualityScoreRaw(e *platform.Env, qd *PtQualityData, sessionID string) pyx.JsonObj {
	window := IntEnv(e, "TOKEN_OPTIMIZER_QUALITY_WINDOW", 20)
	densityMin := IntEnv(e, "TOKEN_OPTIMIZER_DENSITY_MIN_MESSAGES", 6)
	if qd.ContextTokens != nil && qd.ContextTokens.IsF && (math.IsInf(qd.ContextTokens.F, 0) || math.IsNaN(qd.ContextTokens.F)) {
		pyx.PtQFail("non-finite context_tokens")
	}
	totalMessages := int64(len(qd.Messages))

	// 0. Context fill degradation.
	ctxWindow, ctxSource := DetectContextWindow(e)
	mcw, mcwSource := ctxWindow, ctxSource
	sessionWindow := qd.ModelContextWindow != nil && *qd.ModelContextWindow != 0
	if sessionWindow {
		mcw, mcwSource = *qd.ModelContextWindow, "session data"
		if mcw > pyx.ExactInt || mcw < -pyx.ExactInt {
			pyx.PtQFail("model_context_window beyond 2**53")
		}
	}
	var model *string
	if qd.Model != nil && *qd.Model != "" {
		model = qd.Model
	}
	inferred := false
	if sessionWindow {
		promoted, why, inf := promotePlain46Window(e, model, mcw, qd.ContextTokens)
		inferred = inf
		if why != "" {
			mcw, mcwSource = promoted, why
		}
	}

	cw := ResolveCompactWindow(e, model)
	reduced := cw.UserOverride && 0 < cw.Tokens && cw.Tokens < mcw
	fillDen := mcw
	if reduced {
		fillDen = cw.Tokens
	}
	effectiveFill := func(share pyx.Num, tokens *pyx.Num) pyx.Num {
		if !reduced || fillDen == 0 {
			return share
		}
		if tokens != nil && pyx.GT(*tokens, pyx.I(0)) {
			return pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0.0), pyx.DivN(pyx.Fl(tokens.Float()), pyx.I(fillDen))))
		}
		return pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0.0), pyx.DivN(pyx.MulN(share, pyx.I(mcw)), pyx.I(fillDen))))
	}

	var fillPct, modelFill *pyx.Num
	windowContradicted := false
	var hostFill *float64
	var hostAge float64
	var hostLiveTokens *pyx.Num
	var hostDisagreement any
	fillSource := ""
	if lf := readLiveFill(e, sessionID); lf.ok {
		hostFill, hostAge, hostLiveTokens = &lf.host, lf.age, lf.tokens
		if lf.age < 10 {
			modelFill = ptQNumPtr(pyx.Fl(lf.host))
			fillPct = ptQNumPtr(effectiveFill(*modelFill, lf.tokens))
			fillSource = "host-live"
		}
	}
	if fillPct == nil && qd.ContextTokens != nil && mcw != 0 {
		ct := qd.ContextTokens.Float()
		raw := pyx.DivN(pyx.Fl(ct), pyx.Fl(pyx.I(mcw).Float()))
		windowContradicted = raw.F > 1.0
		modelFill = ptQNumPtr(pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0.0), raw)))
		fillPct = ptQNumPtr(effectiveFill(*modelFill, ptQNumPtr(pyx.Fl(ct))))
		fillSource = "transcript-tokens"
	}
	if fillPct == nil {
		var parts []pyx.Num
		for _, m := range qd.Messages {
			parts = append(parts, pyx.I(m.TextLen))
		}
		total := pyx.SumN(parts...)
		parts = parts[:0]
		for _, r := range qd.ToolResults {
			parts = append(parts, pyx.I(r.Size))
		}
		total = pyx.AddN(total, pyx.SumN(parts...))
		parts = parts[:0]
		for _, r := range qd.SystemReminders {
			parts = append(parts, pyx.I(r.Size))
		}
		total = pyx.AddN(total, pyx.SumN(parts...))
		est := pyx.DivN(total, pyx.I(4))
		if ctxWindow > 0 {
			modelFill = ptQNumPtr(pyx.MinN(pyx.Fl(1.0), pyx.DivN(est, pyx.I(ctxWindow))))
		} else {
			modelFill = ptQNumPtr(pyx.I(0))
		}
		if fillDen > 0 {
			fillPct = ptQNumPtr(pyx.MinN(pyx.Fl(1.0), pyx.DivN(est, pyx.I(fillDen))))
		} else {
			fillPct = ptQNumPtr(pyx.I(0))
		}
		fillSource = "char-estimate"
	}
	if modelFill == nil {
		modelFill = fillPct
	}
	if hostFill != nil && qd.ContextTokens != nil && mcw != 0 {
		tok := qd.ContextTokens.Float()
		ours := pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0.0), pyx.DivN(pyx.Fl(tok), pyx.Fl(pyx.I(mcw).Float()))))
		if math.Abs(float64(ours.F-*hostFill)) > 0.10 {
			hostDisagreement = pyx.JsonObj{
				{K: "host_pct", V: pyx.RoundN(pyx.MulN(pyx.Fl(*hostFill), pyx.I(100)), 1).Value()},
				{K: "computed_pct", V: pyx.RoundN(pyx.MulN(ours, pyx.I(100)), 1).Value()},
				{K: "window", V: mcw},
				{K: "window_source", V: mcwSource},
			}
			otherMoment := hostLiveTokens != nil && hostLiveTokens.Truthy() && tok > 0 &&
				pyx.GT(pyx.MaxN(*hostLiveTokens, pyx.Fl(tok)), pyx.MulN(pyx.Fl(2.0), pyx.MinN(*hostLiveTokens, pyx.Fl(tok))))
			if fillSource != "host-live" && !otherMoment && hostAge < 300 {
				modelFill = ptQNumPtr(pyx.Fl(*hostFill))
				fillPct = ptQNumPtr(effectiveFill(*modelFill, ptQNumPtr(pyx.Fl(tok))))
				fillSource = "host-stale-override"
			}
		}
	}
	fp, mf := *fillPct, *modelFill

	fillQuality, curveName := PtEstimateQualityWithCurve(mf)
	fillScore := pyx.MaxN(pyx.I(0), pyx.MinN(pyx.I(100), pyx.MulN(pyx.DivN(pyx.I(fillQuality-76), pyx.I(98-76)), pyx.I(100))))

	// 1. Stale reads over the rolling window.
	staleSet, staleCount, staleWaste := PtDetectStaleReads(qd)
	windowReads := qd.Reads[pyx.SliceTailStart(len(qd.Reads), window):]
	var windowStale int64
	staleScore := pyx.I(100)
	if len(windowReads) > 0 {
		for _, r := range windowReads {
			if staleSet[ptQPathIdx{r.Path, r.Index}] {
				windowStale++
			}
		}
		ratio := pyx.DivN(pyx.I(windowStale), pyx.I(int64(len(windowReads))))
		staleScore = pyx.MaxN(pyx.I(0), pyx.MinN(pyx.I(100), pyx.SubN(pyx.I(100), pyx.MulN(ratio, pyx.I(100)))))
	}

	// 2. Bloated results over the rolling window.
	bloatedSet, bloatedCount, bloatedWaste := ptDetectBloatedResults(qd)
	windowResults := qd.ToolResults[pyx.SliceTailStart(len(qd.ToolResults), window):]
	var windowBloated int64
	bloatedScore := pyx.I(100)
	if len(windowResults) > 0 {
		for _, r := range windowResults {
			if bloatedSet[r.Index] {
				windowBloated++
			}
		}
		ratio := pyx.DivN(pyx.I(windowBloated), pyx.I(int64(len(windowResults))))
		bloatedScore = pyx.MaxN(pyx.I(0), pyx.MinN(pyx.I(100), pyx.SubN(pyx.I(100), pyx.MulN(ratio, pyx.I(300)))))
	}

	// 3. Duplicates (display only).
	dups, dupWaste := ptDetectDuplicates(qd)
	dupScore := pyx.MaxN(pyx.I(0), pyx.MinN(pyx.I(100), pyx.SubN(pyx.I(100), pyx.MulN(pyx.I(dups), pyx.I(10)))))

	compactions := qd.Compactions

	// 5. Decision density over the rolling window.
	windowMessages := qd.Messages[pyx.SliceTailStart(len(qd.Messages), window):]
	var substantive int64
	for _, m := range windowMessages {
		if m.Substantive {
			substantive++
		}
	}
	windowMsgCount := int64(len(windowMessages))
	var densityRatio, densityScore pyx.Num
	if windowMsgCount >= densityMin {
		densityRatio = pyx.DivN(pyx.I(substantive), pyx.I(windowMsgCount))
		densityScore = pyx.MinN(pyx.I(100), pyx.MulN(densityRatio, pyx.I(200)))
	} else {
		densityRatio = pyx.I(0)
		if windowMsgCount != 0 {
			densityRatio = pyx.DivN(pyx.I(substantive), pyx.I(windowMsgCount))
		}
		densityScore = pyx.I(80)
	}

	// 6. Agent efficiency over the rolling window.
	windowDispatches := qd.AgentDispatches[pyx.SliceTailStart(len(qd.AgentDispatches), window):]
	agentScore := pyx.I(80)
	if len(windowDispatches) > 0 {
		var ps, rs []pyx.Num
		for _, d := range windowDispatches {
			ps = append(ps, pyx.I(d.PromptSize))
			rs = append(rs, pyx.I(d.ResultSize))
		}
		totalPrompt, totalResult := pyx.SumN(ps...), pyx.SumN(rs...)
		if pyx.GT(totalPrompt, pyx.I(0)) {
			efficiency := pyx.Fl(0.5)
			if both := pyx.AddN(totalPrompt, totalResult); pyx.GT(both, pyx.I(0)) {
				efficiency = pyx.DivN(totalResult, both)
			}
			agentScore = pyx.MinN(pyx.I(100), pyx.MulN(efficiency, pyx.I(150)))
		}
	}

	// 7. Signal-to-noise (diagnostic only).
	var noiseParts, signalParts []pyx.Num
	for _, r := range qd.SystemReminders {
		noiseParts = append(noiseParts, pyx.I(r.Size))
	}
	noiseChars := pyx.AddN(pyx.SumN(noiseParts...), pyx.MulN(pyx.I(dupWaste), pyx.I(4)))
	for _, m := range qd.Messages {
		if m.Substantive {
			signalParts = append(signalParts, pyx.I(m.TextLen))
		}
	}
	signalChars := pyx.SumN(signalParts...)
	totalChars := pyx.AddN(signalChars, noiseChars)
	var snrRatio, snrScore pyx.Num
	if pyx.GT(totalChars, pyx.I(0)) {
		snrRatio = pyx.DivN(signalChars, totalChars)
		snrScore = pyx.MinN(pyx.I(100), pyx.MulN(snrRatio, pyx.I(125)))
	} else {
		snrScore = pyx.I(50)
	}

	// 8. Re-reading loops (diagnostic only).
	rereadPaths, rereadExcess := ptDetectRereadLoops(qd, window)

	signals := pyx.JsonObj{
		{K: "context_fill_degradation", V: pyx.RoundN(fillScore, 1)},
		{K: "stale_reads", V: pyx.RoundN(staleScore, 1)},
		{K: "bloated_results", V: pyx.RoundN(bloatedScore, 1)},
		{K: "duplicates", V: pyx.RoundN(dupScore, 1)},
		{K: "decision_density", V: pyx.RoundN(densityScore, 1)},
		{K: "agent_efficiency", V: pyx.RoundN(agentScore, 1)},
	}
	totalWaste := pyx.AddN(pyx.AddN(pyx.I(staleWaste), pyx.I(bloatedWaste)), pyx.I(dupWaste))
	wasteFraction := pyx.I(0)
	if mcw > 0 {
		wasteFraction = pyx.DivN(totalWaste, pyx.MaxN(pyx.I(mcw), pyx.I(1)))
	}
	wasteScore := pyx.MaxN(pyx.I(0), pyx.MinN(pyx.I(100), pyx.SubN(pyx.I(100), pyx.MulN(wasteFraction, pyx.I(1000)))))
	signals = append(signals, pyx.JsonKV{K: "absolute_waste_tokens", V: pyx.RoundN(wasteScore, 1)})
	sig := func(k string) pyx.Num {
		v, _ := pyx.JsonObjGet(signals, k)
		return v.(pyx.Num)
	}

	var rhParts []pyx.Num
	for _, w := range ptQRHWeights {
		rhParts = append(rhParts, pyx.MulN(sig(w.k), pyx.Fl(w.w)))
	}
	resourceHealth := pyx.SumN(rhParts...)

	// The base deficit is attributed to the weighted fill and waste signals.
	fillFloor := pyx.MulN(pyx.Fl(10.0), pyx.DivN(pyx.Fl(ptQRHWeights[0].w), pyx.Fl(0.5)))
	worstKey, worstPts, haveWorst := "", pyx.Num{}, false
	for _, w := range ptQRHWeights {
		pts := pyx.MulN(pyx.Fl(w.w), pyx.MaxN(pyx.Fl(0.0), pyx.SubN(pyx.Fl(100.0), sig(w.k))))
		floor := pyx.Fl(3.0)
		if w.k == "context_fill_degradation" {
			floor = fillFloor
		}
		if pyx.GE(pts, floor) && (!haveWorst || pyx.GT(pts, worstPts)) {
			worstKey, worstPts, haveWorst = w.k, pts, true
		}
	}
	var topDrag pyx.JsonObj
	var topDragPoints pyx.Num
	if haveWorst {
		topDragPoints = pyx.RoundN(worstPts, 1)
		switch {
		case worstKey == "context_fill_degradation" && windowContradicted:
			topDrag = pyx.JsonObj{{K: "key", V: "context_window_mismatch"},
				{K: "label", V: "context window mismatch (tokens exceed the detected window)"}, {K: "points", V: topDragPoints.Value()}}
		case worstKey == "context_fill_degradation":
			label := strconv.FormatInt(pyx.Round0(pyx.MulN(fp, pyx.I(100))), 10) + "% context fill"
			if reduced {
				label = strconv.FormatInt(pyx.Round0(pyx.MulN(mf, pyx.I(100))), 10) + "% context fill (" +
					strconv.FormatInt(pyx.Round0(pyx.MulN(fp, pyx.I(100))), 10) + "% of the way to auto-compact)"
			}
			topDrag = pyx.JsonObj{{K: "key", V: "context_fill"}, {K: "label", V: label}, {K: "points", V: topDragPoints.Value()}}
		default:
			// Only causes that feed total_waste qualify (first maximum wins).
			causes := []struct {
				k, label string
				waste    int64
			}{{"bloated_results", "bloated tool results", bloatedWaste},
				{"stale_reads", "stale file reads", staleWaste},
				{"duplicates", "repeated system reminders", dupWaste}}
			pick := causes[0]
			for _, c := range causes[1:] {
				if c.waste > pick.waste {
					pick = c
				}
			}
			topDrag = pyx.JsonObj{{K: "key", V: "waste:" + pick.k}, {K: "label", V: pick.label}, {K: "points", V: topDragPoints.Value()}}
		}
	}
	var seParts []pyx.Num
	for _, w := range ptQSEWeights {
		seParts = append(seParts, pyx.MulN(sig(w.k), pyx.Fl(w.w)))
	}
	sessionEfficiency := pyx.SumN(seParts...)

	bandName := PtDegradationBand(mf)
	cfdDetail := strconv.FormatInt(pyx.Round0(pyx.MulN(fp, pyx.I(100))), 10) + "% fill, " +
		strings.ToLower(bandName) + " (" + curveName + ")"
	if reduced {
		cfdDetail = strconv.FormatInt(pyx.Round0(pyx.MulN(mf, pyx.I(100))), 10) + "% of model window (" +
			strconv.FormatInt(pyx.Round0(pyx.MulN(fp, pyx.I(100))), 10) + "% of the way to auto-compact), " +
			strings.ToLower(bandName) + " (" + curveName + ")"
	}

	recovery := assessCompactionRecovery(e, qd, sessionID)

	modelOut := "unknown"
	if model != nil {
		modelOut = *model
	}
	var hd any
	if hostDisagreement != nil {
		hd = hostDisagreement
	}
	// path_privacy.shown_list(...): the counting keys stay raw, the shown paths are redacted
	pathsOut := redact.RdShownList(rereadPaths[:min(len(rereadPaths), 5)])
	densityRatioOut := any(int64(0))
	densityDetail := "No messages"
	if windowMsgCount > 0 {
		densityRatioOut = pyx.RoundN(densityRatio, 2).Value()
		densityDetail = strconv.FormatInt(pyx.Round0(pyx.MulN(densityRatio, pyx.I(100))), 10) + "% substantive (" +
			strconv.FormatInt(windowMsgCount, 10) + " in window)"
	}
	snrRatioOut := any(int64(0))
	snrDetail := "No data"
	if pyx.GT(totalChars, pyx.I(0)) {
		snrRatioOut = pyx.RoundN(snrRatio, 2).Value()
		snrDetail = strconv.FormatInt(pyx.Round0(pyx.MulN(snrRatio, pyx.I(100))), 10) + "% signal"
	}
	agentDetail := "No agents used"
	if len(qd.AgentDispatches) > 0 {
		agentDetail = strconv.Itoa(len(qd.AgentDispatches)) + " agent dispatches (" +
			strconv.Itoa(len(windowDispatches)) + " in window)"
	}
	wasteDetail := "No measurable waste"
	if totalWaste.I > 0 {
		wasteDetail = totalWaste.Str() + " waste tokens (" +
			pyx.RoundN(pyx.MulN(wasteFraction, pyx.I(100)), 1).Str() + "% of window)"
	}
	compactionsDetail := "No compactions"
	if compactions > 0 {
		compactionsDetail = strconv.FormatInt(compactions, 10) + " compaction(s)"
	}
	sv := func(k string) any { return sig(k).Value() }

	breakdown := pyx.JsonObj{
		{K: "context_fill_degradation", V: pyx.JsonObj{
			{K: "score", V: sv("context_fill_degradation")},
			{K: "fill_pct", V: pyx.RoundN(pyx.MulN(fp, pyx.I(100)), 1).Value()},
			{K: "model_fill_pct", V: pyx.RoundN(pyx.MulN(mf, pyx.I(100)), 1).Value()},
			{K: "compact_window", V: cw.Tokens},
			{K: "compact_window_source", V: cw.Source},
			{K: "compact_window_reduced", V: reduced},
			{K: "quality_estimate", V: fillQuality},
			{K: "quality_curve", V: curveName},
			{K: "model", V: modelOut},
			{K: "model_context_window", V: mcw},
			{K: "model_context_window_source", V: mcwSource},
			{K: "window_contradicted", V: windowContradicted},
			{K: "window_inferred_from_tokens", V: inferred},
			{K: "host_disagreement", V: hd},
			{K: "fill_source", V: fillSource},
			{K: "band", V: bandName},
			{K: "detail", V: cfdDetail},
		}},
		{K: "stale_reads", V: pyx.JsonObj{
			{K: "score", V: sv("stale_reads")},
			{K: "count", V: staleCount},
			{K: "total_reads", V: int64(len(qd.Reads))},
			{K: "window_reads", V: int64(len(windowReads))},
			{K: "window_stale", V: windowStale},
			{K: "estimated_waste_tokens", V: staleWaste},
			{K: "detail", V: ptQDetail(staleCount, " stale file reads ("+strconv.Itoa(len(windowReads))+" in window)", "No stale reads")},
		}},
		{K: "bloated_results", V: pyx.JsonObj{
			{K: "score", V: sv("bloated_results")},
			{K: "count", V: bloatedCount},
			{K: "total_results", V: int64(len(qd.ToolResults))},
			{K: "window_results", V: int64(len(windowResults))},
			{K: "window_bloated", V: windowBloated},
			{K: "estimated_waste_tokens", V: bloatedWaste},
			{K: "detail", V: ptQDetail(bloatedCount, " bloated results ("+strconv.Itoa(len(windowResults))+" in window)", "No bloated results")},
		}},
		{K: "duplicates", V: pyx.JsonObj{
			{K: "score", V: sv("duplicates")},
			{K: "count", V: dups},
			{K: "estimated_waste_tokens", V: dupWaste},
			{K: "detail", V: ptQDetail(dups, " duplicate reminders", "No duplicates")},
		}},
		{K: "compactions", V: pyx.JsonObj{
			{K: "count", V: compactions},
			{K: "weighted", V: true},
			{K: "detail", V: compactionsDetail},
		}},
		{K: "compaction_recovery", V: pyx.JsonObj{
			{K: "status", V: recovery.status},
			{K: "score", V: recovery.score},
			{K: "detail", V: ptRecoveryPanelDetail(compactions, recovery)},
		}},
		{K: "decision_density", V: pyx.JsonObj{
			{K: "score", V: sv("decision_density")},
			{K: "substantive_messages", V: substantive},
			{K: "total_messages", V: totalMessages},
			{K: "window_messages", V: windowMsgCount},
			{K: "ratio", V: densityRatioOut},
			{K: "detail", V: densityDetail},
		}},
		{K: "agent_efficiency", V: pyx.JsonObj{
			{K: "score", V: sv("agent_efficiency")},
			{K: "dispatch_count", V: int64(len(qd.AgentDispatches))},
			{K: "window_dispatches", V: int64(len(windowDispatches))},
			{K: "detail", V: agentDetail},
		}},
		{K: "absolute_waste_tokens", V: pyx.JsonObj{
			{K: "score", V: sv("absolute_waste_tokens")},
			{K: "total_waste_tokens", V: totalWaste.I},
			{K: "waste_fraction", V: pyx.RoundN(wasteFraction, 4).Value()},
			{K: "detail", V: wasteDetail},
		}},
		{K: "snr", V: pyx.JsonObj{
			{K: "score", V: pyx.RoundN(snrScore, 1).Value()},
			{K: "signal_chars", V: signalChars.I},
			{K: "noise_chars", V: noiseChars.I},
			{K: "ratio", V: snrRatioOut},
			{K: "detail", V: snrDetail},
		}},
		{K: "reread_loops", V: pyx.JsonObj{
			{K: "count", V: int64(len(rereadPaths))},
			{K: "excess_reads", V: rereadExcess},
			{K: "paths", V: pathsOut},
			{K: "estimated_waste_tokens", V: pyx.MulN(pyx.I(rereadExcess), pyx.I(2000)).I},
			{K: "detail", V: ptQDetail(int64(len(rereadPaths)), " files re-read 3+ times", "No re-reading loops")},
		}},
		{K: "total_estimated_waste_tokens", V: totalWaste.I},
	}

	// Tier 1: fill warnings the composite cannot mask.
	var fillWarning any
	for _, t := range ptQFillWarn {
		if pyx.GE(fp, pyx.Fl(t.at)) {
			fillWarning = pyx.JsonObj{{K: "level", V: t.level}, {K: "fill_pct", V: pyx.RoundN(pyx.MulN(fp, pyx.I(100)), 1).Value()}, {K: "message", V: t.message}}
			break
		}
	}
	tc := qd.ToolCalls
	var toolCallWarning any
	if pyx.GE(fp, pyx.Fl(0.50)) {
		for _, t := range toolCallWarnThresholds(e) {
			if tc >= t.at {
				toolCallWarning = pyx.JsonObj{{K: "level", V: t.level}, {K: "tool_calls", V: tc}, {K: "message", V: t.message}}
				break
			}
		}
	}
	var regimeChange any
	if pyx.GT(fp, pyx.Fl(0.50)) {
		regimeChange = pyx.JsonObj{{K: "fill_pct", V: pyx.RoundN(pyx.MulN(fp, pyx.I(100)), 1).Value()},
			{K: "message", V: "System prompt erosion accelerating, middle content at highest risk"}}
	}

	multiplier, effective := ptContinuity(compactions, recovery.evidence)
	baseScore := resourceHealth
	resourceHealth = pyx.MulN(resourceHealth, pyx.Fl(multiplier))
	compactionDrag := pyx.MulN(baseScore, pyx.SubN(pyx.I(1), pyx.Fl(multiplier)))
	if pyx.GE(compactionDrag, pyx.I(3)) && (topDrag == nil || pyx.GT(compactionDrag, pyx.MulN(topDragPoints, pyx.Fl(multiplier)))) {
		topDragPoints = pyx.RoundN(compactionDrag, 1)
		topDrag = pyx.JsonObj{{K: "key", V: "compactions"}, {K: "label", V: "compaction continuity prior"}, {K: "points", V: topDragPoints.Value()}}
	}
	if qd.Unmeasured {
		var raw any = int64(100)
		if qd.HasLastMeasuredScore {
			raw = qd.LastMeasuredScore
		}
		previous := pyx.I(100)
		if f, res := pyx.FloatAny(raw); res == pyx.FloatOK && !math.IsInf(f, 0) && !math.IsNaN(f) {
			previous = pyx.Fl(f)
		}
		resourceHealth = pyx.MinN(pyx.MaxN(pyx.I(0), previous), pyx.MulN(pyx.I(100), pyx.Fl(multiplier)))
	}
	rhRounded := pyx.RoundN(resourceHealth, 1)
	seRounded := pyx.RoundN(sessionEfficiency, 1)
	rhGrade := "?"
	if !qd.Unmeasured {
		rhGrade = PtScoreToGrade(pyx.Round0(resourceHealth))
	}
	seGrade := PtScoreToGrade(pyx.Round0(sessionEfficiency))

	baseSource := fillSource
	if totalMessages == 0 && qd.ContextTokens == nil && fillSource != "host-live" {
		baseSource = "assumed-empty"
	}
	var topDragOut any
	if topDrag != nil {
		topDragOut = topDrag
	}
	signalsOut := make(pyx.JsonObj, len(signals))
	for i, kv := range signals {
		signalsOut[i] = pyx.JsonKV{K: kv.K, V: kv.V.(pyx.Num).Value()}
	}
	return pyx.JsonObj{
		{K: "score", V: rhRounded.Value()},
		{K: "measured", V: !qd.Unmeasured},
		{K: "continuity", V: multiplier},
		{K: "base_score", V: pyx.RoundN(baseScore, 1).Value()},
		{K: "effective_compactions", V: effective},
		{K: "base_source", V: baseSource},
		{K: "grade", V: rhGrade},
		{K: "score_version", V: int64(PtQualityScoreVersion)},
		{K: "resource_health", V: rhRounded.Value()},
		{K: "resource_health_grade", V: rhGrade},
		{K: "session_efficiency", V: seRounded.Value()},
		{K: "session_efficiency_grade", V: seGrade},
		{K: "compactions", V: compactions},
		{K: "recovery_status", V: recovery.status},
		{K: "recovery_score", V: recovery.score},
		{K: "recovery_evidence", V: recovery.evidence},
		{K: "recovery_coverage", V: recovery.coverage},
		{K: "top_drag", V: topDragOut},
		{K: "signals", V: signalsOut},
		{K: "breakdown", V: breakdown},
		{K: "fill_warning", V: fillWarning},
		{K: "tool_call_warning", V: toolCallWarning},
		{K: "regime_change", V: regimeChange},
		{K: "tool_calls", V: tc},
		{K: "fill_denominator", V: fillDen},
		{K: "compact_window", V: cw.Tokens},
		{K: "compact_window_source", V: cw.Source},
		{K: "compact_window_reduced", V: reduced},
		{K: "model_fill_pct", V: pyx.RoundN(pyx.MulN(mf, pyx.I(100)), 1).Value()},
	}
}
