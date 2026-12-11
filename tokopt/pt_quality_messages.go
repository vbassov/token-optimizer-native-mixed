package main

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
	ptQNudgeCooldownS     = 300
	ptQNudgeSessionCap    = 3
	ptQSizeNudgeMinTokens = 300_000
	ptQLoopSessionCap     = 2
	ptQLoopLastMessages   = 4
	ptQAdvisoryMaxAgeS    = 300
)

// ptQTickMessages is the decided outcome of the post-write part.
type ptQTickMessages struct {
	result      pyx.JsonObj        // result after the nudge/warning bookkeeping
	secondWrite bool               // `if system_messages or fresh_msg`
	stdout      string             // the print(), with its newline ("" for none)
	stderr      string             // context_pressure.log_suppression
	events      []*ptQPlannedEvent // trends compression events to insert
	checkpoints func()             // the progressive / quality / milestone checkpoints, run after the print
	markers     []ptQMarkerOp      // once-per-session markers to claim / write
	nudges      []ptQNudgeRow      // nudge_events rows (record_emitted)
}

// ptQAbsTokens is _absolute_context_tokens's {"tokens", "window", "source"} (nil = None).
type ptQAbsTokens struct {
	tokens int64
	window *int64 // nil: None
	source string
}

// absoluteContextTokens is _absolute_context_tokens(quality_data, session_id).
func absoluteContextTokens(e *platform.Env, qd *ptQualityData, sessionID string) *ptQAbsTokens {
	var window *int64
	if qd.ModelContextWindow != nil && *qd.ModelContextWindow > 0 {
		window = qd.ModelContextWindow
	}
	f := platform.PtQReadJSON(e.CacheDir+string(os.PathSeparator)+"live-fill.json", false)
	if f.State == platform.JsonFileOK {
		live, ok := f.V.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("live-fill.json that is not a dict")
		}
		var age *float64
		if ts := pyx.PtQGet(live, "timestamp", nil); pyx.PtQTruthy(ts) {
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
			liveSID := pyx.PtSanitizeSessionID(ptQPyStr(ptQOr(pyx.PtQGet(live, "session_id", nil), "")))
			wantSID := pyx.PtSanitizeSessionID(sessionID)
			tokens, isNum := pyx.PtQNumOf(pyx.PtQGet(live, "context_tokens", nil))
			if age != nil && 0 <= *age && *age < ptQAdvisoryMaxAgeS && wantSID != "" && liveSID == wantSID &&
				isNum && pyx.GT(tokens, pyx.I(0)) {
				var w pyx.Num
				hasW := window != nil
				if hasW {
					w = pyx.I(*window)
				}
				pct, pctNum := pyx.PtQNumOf(pyx.PtQGet(live, "used_percentage", nil))
				if !hasW && pctNum && pyx.GT(pct, pyx.I(0)) && pyx.LE(pct, pyx.I(100)) {
					w = pyx.I(pyx.Round0(pyx.DivN(tokens, pyx.DivN(pct, pyx.Fl(100.0)))))
					hasW = true
				}
				if hasW && pyx.GT(w, pyx.I(0)) && pyx.LE(tokens, pyx.MulN(w, pyx.Fl(1.02))) {
					win := ptQIntTrunc(w)
					return &ptQAbsTokens{ptQIntTrunc(tokens), &win, "host-live"}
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
			return &ptQAbsTokens{ptQIntTrunc(*qd.ContextTokens), window, "transcript"}
		}
		return nil
	}
	return nil
}

func ptQOr(v, def any) any {
	if pyx.PtQTruthy(v) {
		return v
	}
	return def
}

func ptQIntTrunc(n pyx.Num) int64 {
	if n.IsF {
		if n.F != n.F || n.F-n.F != 0 || n.F >= 9.2e18 || n.F <= -9.2e18 {
			pyx.PtQFail("int() of a huge or non-finite float")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

// checkRealtimeLoops is _check_realtime_loops(quality_data): the best
// warning's (type, confidence, count), or ok=false for none.
func ptQCheckRealtimeLoops(qd *ptQualityData) (string, float64, int64, bool) {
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
			if !pyx.PtQTruthy(pyx.PtQGet(item, "is_failure", nil)) {
				continue
			}
			size, ok := pyx.PtQNumOf(pyx.PtQGet(item, "size", int64(0)))
			if !ok || !pyx.LT(size, pyx.I(400)) {
				continue
			}
			nShort++
			name := ptQOr(pyx.PtQGet(item, "tool_name", nil), "unknown")
			key, ok := name.(string)
			if !ok {
				pyx.PtQFail("non-str tool_name in a loop check")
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

// planTickMessages decides the post-write part of quality_cache for plan p.
func planTickMessages(e *platform.Env, p *ptQCachePlan) ptQTickMessages {
	result := ptQDeepCopy(p.result).(pyx.JsonObj)
	var msgs []string
	set := func(k string, v any) { result = jsonObjSet(result, k, v) }

	for _, w := range [][2]string{{"fill_warning", "_last_fill_warn_level"}, {"tool_call_warning", "_last_tool_call_warn_level"}} {
		warn, ok := pyx.PtQGet(result, w[0], nil).(pyx.JsonObj)
		if !ok {
			continue
		}
		level := pyx.PtQGet(warn, "level", nil)
		if level != "WARNING" && level != "CRITICAL" {
			continue
		}
		if prev, has := pyx.JsonObjGet(p.prev, w[1]); has && prev == level {
			continue
		}
		set(w[1], level)
		msg, isStr := pyx.PtQGet(warn, "message", nil).(string)
		if !isStr {
			pyx.PtQFail("non-str warning message")
		}
		msgs = append(msgs, "[Token Optimizer] "+level.(string)+": "+msg)
	}

	// measure.py reads these with _int_env at import (a bad value warns on
	// stderr whatever the tick does).
	for _, k := range []string{"TOKEN_OPTIMIZER_FRESH_NUDGE_QUALITY", "TOKEN_OPTIMIZER_FRESH_NUDGE_MIN_FILL",
		"TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS"} {
		intEnv(e, k, 0)
	}
	measured := pyx.PtQGet(result, "measured", nil) == true
	tel := absoluteContextTokens(e, p.qd, p.sessionID)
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
	out := ptQTickMessages{result: result, secondWrite: len(msgs) > 0 || freshMsg != "", events: fx.events, markers: fx.markers}
	emitMsgs := true
	if len(msgs) > 0 {
		stem := ptQStemOf(p.filepath)
		for _, r := range stem {
			if !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')) {
				pyx.PtQFail("context_pressure would read another cache file (isalnum sanitizer)")
			}
		}
		fill, st := pyx.FloatAny(ptQOr(pyx.PtQGet(result, "fill_pct", int64(0)), int64(0)))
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
			out.stderr = "[Token Optimizer] Suppressed quality_system_messages (context pressure: " + pressure + ")\n"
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
		model := resolveSessionModel(e, p.sessionID) // its trends tier has its own except
		var tokens any
		if tel != nil {
			tokens = tel.tokens
		}
		out.nudges = nudgeRows(e, p.sessionID, kinds, tokens, model, p.filepath)
		out.stdout = pyx.JsonDumps(pyx.JsonObj{{K: "systemMessage", V: strings.Join(emitted, "\n\n")}}, true, false) + "\n"
	}
	// _write_quality_cache(second write) only happens with messages: without
	// it the file still holds the first write's result.
	written := p.result
	if out.secondWrite {
		written = result
	}
	tickCheckpoints(e, p, result, written, true)
	out.checkpoints = func() { tickCheckpoints(e, p, result, written, false) }
	return out
}

// loopWarning is _maybe_loop_warning (feature already enabled).
func loopWarning(e *platform.Env, result *pyx.JsonObj, p *ptQCachePlan) (string, *ptQPlannedEvent) {
	count := pyx.PtQMustNum(pyx.PtQGet(*result, "_loop_warning_count", int64(0)))
	if pyx.GE(count, pyx.I(ptQLoopSessionCap)) {
		return "", nil
	}
	kind, conf, n, ok := ptQCheckRealtimeLoops(p.qd)
	if !ok || conf < 0.6 {
		return "", nil
	}
	*result = jsonObjSet(*result, "_loop_warning_count", pyx.AddN(count, pyx.I(1)).Value())
	loopN := max(1, n)
	var chars int64
	if msgs := p.qd.Messages; len(msgs) > 0 {
		recent := msgs
		if k := int(loopN * 2); len(recent) > k {
			recent = recent[len(recent)-k:]
		}
		for _, m := range recent {
			chars += m.TextLen
		}
	}
	observed := int64(max(float64(chars)/4.0, 500))
	ev := planCompressionEvent(e, ptQCompressionEvent{feature: "loop_detection",
		originalText: strings.Repeat(" ", int(observed*4)), compressedText: "loop:" + kind,
		sessionID: p.sessionID, detail: "type=" + kind + " confidence=" + strconv.FormatFloat(conf, 'f', 2, 64) +
			" count=" + pyx.Itoa64(loopN) + " observed_chars=" + pyx.Itoa64(chars) + " observed_tokens=" + pyx.Itoa64(observed),
		tier: "estimated"})
	if kind == "message_loop" {
		return "[Token Optimizer] Loop: " + pyx.Itoa64(n) + " similar messages in last 4 turns. Try a different approach.", ev
	}
	return "[Token Optimizer] Retry loop: " + pyx.Itoa64(n) + " similar short results. Same approach may keep failing.", ev
}

func ptQListHasInt(l []any, n int64) bool {
	for _, v := range l {
		if x, ok := pyx.PtQNumOf(v); ok && !pyx.LT(x, pyx.I(n)) && !pyx.LT(pyx.I(n), x) {
			return true
		}
	}
	return false
}
