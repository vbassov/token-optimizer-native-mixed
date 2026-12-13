package quality

// pt_quality_messages.go: what quality_cache does after its first cache
// write (quality_archive.py 5411-5590) for the PostToolUse tick: the fill and
// tool-call warnings, the fresh-session and /compact nudges, the loop warning
// (_maybe_loop_warning / _check_realtime_loops, 4493-4553 and 5083-5145), the
// context-size advisory, the second cache write, the context_pressure gate,
// nudge_followthrough.record_emitted and the systemMessage on stdout; then the
// progressive and quality/milestone checkpoints (4260-4402).
//
// Ported here: everything a session under 300K live-context tokens can reach
// (the size-based nudges, the advisory and its shadow log all need >= 300K)
// and checkpoint ticks that capture nothing. A tick that would fire a
// size-based message or capture a checkpoint (continuity.compact_capture)
// hands off until those are ported.

import (
	"os"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	PtQNudgeCooldownS     = 300
	PtQNudgeSessionCap    = 3
	PtQSizeNudgeMinTokens = 300_000
	ptQLoopSessionCap     = 2
	ptQLoopLastMessages   = 4
	ptQAdvisoryMaxAgeS    = 300
)

// PtQTickMessages is the decided outcome of the post-write part.
type PtQTickMessages struct {
	Result      pyx.Dict           // result after the nudge/warning bookkeeping
	SecondWrite bool               // `if system_messages or fresh_msg`
	Stdout      string             // the print(), with its newline ("" for none)
	Stderr      string             // context_pressure.log_suppression
	Events      []*PtQPlannedEvent // trends compression events to insert
	checkpoints func()             // the progressive / quality / milestone checkpoints, run after the print
	Markers     []PtQMarkerOp      // once-per-session markers to claim / write
	Nudges      []PtQNudgeRow      // nudge_events rows (record_emitted)
}

// Written is the cache file's content after the tick: Result when its
// bookkeeping is kept (SecondWrite), else the plan's result. The tick writes
// it once (Python wrote p.Result, then Result over it).
func (m *PtQTickMessages) Written(p *PtQCachePlan) pyx.Dict {
	if m.SecondWrite {
		return m.Result
	}
	return p.Result
}

// PtQAbsTokens is _absolute_context_tokens's {"tokens", "window", "source"} (nil = None).
type PtQAbsTokens struct {
	Tokens int64
	window *int64 // nil: None
	source string
}

// AbsoluteContextTokens is _absolute_context_tokens(quality_data, session_id).
func AbsoluteContextTokens(e *platform.Env, qd *PtQualityData, sessionID string) *PtQAbsTokens {
	var window *int64
	if qd.ModelContextWindow != nil && *qd.ModelContextWindow > 0 {
		window = qd.ModelContextWindow
	}
	f := platform.ReadJSONOrSkip(e.CacheDir+string(os.PathSeparator)+"live-fill.json", false)
	if f.State == platform.JsonFileOK {
		live, ok := f.V.(pyx.Dict)
		if !ok {
			pyx.Fail("live-fill.json that is not a dict")
		}
		var age *float64
		if ts := pyx.DictGetOr(live, "timestamp", nil); pyx.PtQTruthy(ts) {
			v, st := pyx.FloatAny(ts)
			if st == pyx.FloatOK {
				a := float64(e.Now.UnixNano())/1e9 - v/1000.0
				age = &a
			} else {
				age = nil // TypeError/ValueError: the host tier is skipped
				goto transcript
			}
		}
		{
			liveSID := pyx.SanitizeSessionID(PtQPyStr(PtQOr(pyx.DictGetOr(live, "session_id", nil), "")))
			wantSID := pyx.SanitizeSessionID(sessionID)
			tokens, isNum := pyx.NumOf(pyx.DictGetOr(live, "context_tokens", nil))
			if age != nil && 0 <= *age && *age < ptQAdvisoryMaxAgeS && wantSID != "" && liveSID == wantSID &&
				isNum && pyx.GT(tokens, pyx.I(0)) {
				var w pyx.Num
				hasW := window != nil
				if hasW {
					w = pyx.I(*window)
				}
				pct, pctNum := pyx.NumOf(pyx.DictGetOr(live, "used_percentage", nil))
				if !hasW && pctNum && pyx.GT(pct, pyx.I(0)) && pyx.LE(pct, pyx.I(100)) {
					w = pyx.I(pyx.Round0(pyx.DivN(tokens, pyx.DivN(pct, pyx.Fl(100.0)))))
					hasW = true
				}
				if hasW && pyx.GT(w, pyx.I(0)) && pyx.LE(tokens, pyx.MulN(w, pyx.Fl(1.02))) {
					win := PtQIntTrunc(w)
					return &PtQAbsTokens{PtQIntTrunc(tokens), &win, "host-live"}
				}
				return nil
			}
		}
	} else if f.State == platform.JsonFileBadUTF8 {
		// a ValueError: caught, the transcript tier follows
	}
transcript:
	if qd.ContextTokens != nil && window != nil && pyx.GT(*qd.ContextTokens, pyx.I(0)) {
		if pyx.LE(*qd.ContextTokens, pyx.MulN(pyx.I(*window), pyx.Fl(1.02))) {
			return &PtQAbsTokens{PtQIntTrunc(*qd.ContextTokens), window, "transcript"}
		}
		return nil
	}
	return nil
}

func PtQOr(v, def any) any {
	if pyx.PtQTruthy(v) {
		return v
	}
	return def
}

func PtQIntTrunc(n pyx.Num) int64 {
	if n.IsF {
		if n.F != n.F || n.F-n.F != 0 || n.F >= 9.2e18 || n.F <= -9.2e18 {
			pyx.Fail("int() of a huge or non-finite float")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

// checkRealtimeLoops is _check_realtime_loops(quality_data): the best
// warning's (type, confidence, count), or ok=false for none.
func ptQCheckRealtimeLoops(qd *PtQualityData) (string, float64, int64, bool) {
	type warning struct {
		kind  string
		conf  float64
		count int64
	}
	var warns []warning
	var userMsgs []ptQMessage
	for _, m := range qd.Messages {
		if m.Role == "user" && m.Substantive {
			userMsgs = append(userMsgs, m)
		}
	}
	if len(userMsgs) >= ptQLoopLastMessages {
		recent := userMsgs[len(userMsgs)-ptQLoopLastMessages:]
		var total, maxLen int64
		for _, m := range recent {
			total += m.TextLen
			maxLen = max(maxLen, m.TextLen)
		}
		if maxLen > 0 {
			avg := float64(total) / float64(len(recent))
			all := true
			for _, m := range recent {
				d := float64(m.TextLen) - avg
				if d < 0 {
					d = -d
				}
				if !(d/max(avg, 1) < 0.2) {
					all = false
					break
				}
			}
			if avg > 50 && all {
				warns = append(warns, warning{"message_loop", 0.7, int64(len(recent))})
			}
		}
	}
	if meta := qd.ToolResultMeta; len(meta) >= 3 {
		recent := meta
		if len(recent) > 5 {
			recent = recent[len(recent)-5:]
		}
		counts := map[string]int64{}
		var order []string
		nShort := 0
		for _, item := range recent {
			if !pyx.PtQTruthy(pyx.DictGetOr(item, "is_failure", nil)) {
				continue
			}
			size, ok := pyx.NumOf(pyx.DictGetOr(item, "size", int64(0)))
			if !ok || !pyx.LT(size, pyx.I(400)) {
				continue
			}
			nShort++
			name := PtQOr(pyx.DictGetOr(item, "tool_name", nil), "unknown")
			key, ok := name.(string)
			if !ok {
				pyx.Fail("non-str tool_name in a loop check")
			}
			if counts[key] == 0 {
				order = append(order, key)
			}
			counts[key]++
		}
		if nShort >= 3 {
			var most int64
			for _, k := range order {
				most = max(most, counts[k])
			}
			if most >= 3 {
				warns = append(warns, warning{"retry_churn", 0.75, most})
			}
		}
	}
	if len(warns) == 0 {
		return "", 0, 0, false
	}
	best := warns[0]
	for _, w := range warns[1:] {
		if w.conf > best.conf {
			best = w
		}
	}
	return best.kind, best.conf, best.count, true
}

// PlanTickMessages decides the post-write part of quality_cache for plan p.
func PlanTickMessages(e *platform.Env, p *PtQCachePlan) PtQTickMessages {
	result := PtQDeepCopy(p.Result).(pyx.Dict)
	var msgs []string
	set := func(k string, v any) { result = JsonObjSet(result, k, v) }

	for _, w := range [][2]string{{"fill_warning", "_last_fill_warn_level"}, {"tool_call_warning", "_last_tool_call_warn_level"}} {
		warn, ok := pyx.DictGetOr(result, w[0], nil).(pyx.Dict)
		if !ok {
			continue
		}
		level := pyx.DictGetOr(warn, "level", nil)
		if level != "WARNING" && level != "CRITICAL" {
			continue
		}
		if prev, has := pyx.DictGet(p.Prev, w[1]); has && prev == level {
			continue
		}
		set(w[1], level)
		msg, isStr := pyx.DictGetOr(warn, "message", nil).(string)
		if !isStr {
			pyx.Fail("non-str warning message")
		}
		msgs = append(msgs, "[Token Optimizer] "+level.(string)+": "+msg)
	}

	// measure.py reads these with _int_env at import (a bad value warns on
	// stderr whatever the tick does).
	for _, k := range []string{"TOKEN_OPTIMIZER_FRESH_NUDGE_QUALITY", "TOKEN_OPTIMIZER_FRESH_NUDGE_MIN_FILL",
		"TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS"} {
		IntEnv(e, k, 0)
	}
	measured := pyx.DictGetOr(result, "measured", nil) == true
	tel := AbsoluteContextTokens(e, p.Qd, p.SessionID)
	fx := &ptQTickEffects{}
	// _maybe_fresh_session_nudge, then (only without it) _maybe_nudge.
	nudgeMsg, freshMsg, remedyFired := "", "", false
	if measured && featureEnabled(e, "quality_nudges") {
		if freshMsg = freshSessionNudge(e, &result, p, tel, fx); freshMsg != "" {
			remedyFired = true // it takes precedence: _maybe_nudge does not run
		} else if nudgeMsg = compactNudge(e, &result, p, tel, fx); nudgeMsg != "" {
			msgs = append(msgs, nudgeMsg)
			remedyFired = true
		}
	}
	if featureEnabled(e, "loop_detection") {
		if msg, ev := loopWarning(e, &result, p); msg != "" {
			msgs = append(msgs, msg)
			fx.events = append(fx.events, ev)
		}
	}
	advisoryMsg := ""
	if measured && featureEnabled(e, "context_size_advisory") {
		if advisoryMsg = contextSizeAdvisory(e, &result, p, tel, remedyFired, fx); advisoryMsg != "" {
			msgs = append(msgs, advisoryMsg)
		}
	}
	// The cache is written again when any message came out, or when only the
	// fresh nudge fired (its once-per-session flag must survive).
	out := PtQTickMessages{Result: result, SecondWrite: len(msgs) > 0 || freshMsg != "", Events: fx.events, Markers: fx.markers}
	emitMsgs := true
	if len(msgs) > 0 {
		stem := PtQStemOf(p.Filepath)
		for _, r := range stem {
			if !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')) {
				pyx.Fail("context_pressure would read another cache file (isalnum sanitizer)")
			}
		}
		fill, st := pyx.FloatAny(PtQOr(pyx.DictGetOr(result, "fill_pct", int64(0)), int64(0)))
		pressure := "normal"
		if st == pyx.FloatOK {
			switch {
			case fill >= 90:
				pressure = "critical"
			case fill >= 75:
				pressure = "high"
			}
		}
		if pressure != "normal" {
			out.Stderr = "[Token Optimizer] Suppressed quality_system_messages (context pressure: " + pressure + ")\n"
			emitMsgs = false
		}
	}
	// The fresh-session nudge bypasses the pressure suppression and goes last.
	emitted := []string{}
	if emitMsgs {
		emitted = append(emitted, msgs...)
	}
	if freshMsg != "" {
		emitted = append(emitted, freshMsg)
	}
	if len(emitted) > 0 {
		// record_emitted: a row per fresh / compact nudge / advisory that was
		// shown. It resolves the session model and runs _init_trends_db even
		// when no row follows (loop and fill warnings only).
		var kinds []string
		if freshMsg != "" {
			kinds = append(kinds, "fresh_session")
		}
		if nudgeMsg != "" && emitMsgs {
			kinds = append(kinds, "compact_tip")
		}
		if advisoryMsg != "" && emitMsgs {
			kinds = append(kinds, "context_size")
		}
		model := ResolveSessionModel(e, p.SessionID) // its trends tier has its own except
		var tokens any
		if tel != nil {
			tokens = tel.Tokens
		}
		out.Nudges = NudgeRows(e, p.SessionID, kinds, tokens, model, p.Filepath)
		out.Stdout = pyx.Dumps(pyx.Dict{{K: "systemMessage", V: strings.Join(emitted, "\n\n")}}, true, false) + "\n"
	}
	// _write_quality_cache(second write) only happens with messages: without
	// it the file holds the plan's result.
	written := out.Written(p)
	TickCheckpoints(e, p, result, written, true)
	out.checkpoints = func() { TickCheckpoints(e, p, result, written, false) }
	return out
}

// loopWarning is _maybe_loop_warning (feature already enabled).
func loopWarning(e *platform.Env, result *pyx.Dict, p *PtQCachePlan) (string, *PtQPlannedEvent) {
	count := pyx.MustNum(pyx.DictGetOr(*result, "_loop_warning_count", int64(0)))
	if pyx.GE(count, pyx.I(ptQLoopSessionCap)) {
		return "", nil
	}
	kind, conf, n, ok := ptQCheckRealtimeLoops(p.Qd)
	if !ok || conf < 0.6 {
		return "", nil
	}
	*result = JsonObjSet(*result, "_loop_warning_count", pyx.AddN(count, pyx.I(1)).Value())
	loopN := max(1, n)
	var chars int64
	if msgs := p.Qd.Messages; len(msgs) > 0 {
		recent := msgs
		if k := int(loopN * 2); len(recent) > k {
			recent = recent[len(recent)-k:]
		}
		for _, m := range recent {
			chars += m.TextLen
		}
	}
	observed := int64(max(float64(chars)/4.0, 500))
	ev := PlanCompressionEvent(e, PtQCompressionEvent{Feature: "loop_detection",
		OriginalText: strings.Repeat(" ", int(observed*4)), CompressedText: "loop:" + kind,
		SessionID: p.SessionID, Detail: "type=" + kind + " confidence=" + strconv.FormatFloat(conf, 'f', 2, 64) +
			" count=" + pyx.Itoa64(loopN) + " observed_chars=" + pyx.Itoa64(chars) + " observed_tokens=" + pyx.Itoa64(observed),
		Tier: "estimated"})
	if kind == "message_loop" {
		return "[Token Optimizer] Loop: " + pyx.Itoa64(n) + " similar messages in last 4 turns. Try a different approach.", ev
	}
	return "[Token Optimizer] Retry loop: " + pyx.Itoa64(n) + " similar short results. Same approach may keep failing.", ev
}

func ptQListHasInt(l []any, n int64) bool {
	for _, v := range l {
		if x, ok := pyx.NumOf(v); ok && !pyx.LT(x, pyx.I(n)) && !pyx.LT(pyx.I(n), x) {
			return true
		}
	}
	return false
}
