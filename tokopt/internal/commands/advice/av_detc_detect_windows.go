//go:build windows

package advice

// av_detc_detect_windows.go: deterministic_candidates.py detectors
// (detect_sequences, detect_subagents, detect_polling, detect_check_turns)
// and assembly (_turn_parts, _price_turns, _finish_example, analyse).
//
// Python keeps a candidate's turns in a set and sums their prices in set
// iteration order, which detcSet reproduces (av_detc_set_windows.go).

import (
	"encoding/binary"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	detcMinSeqLen         = 3   // MIN_SEQ_LEN
	detcMaxSeqLen         = 8   // MAX_SEQ_LEN
	detcMinSeqSessions    = 3   // MIN_SEQ_SESSIONS
	detcMinSubagentLaunch = 5   // MIN_SUBAGENT_LAUNCHES
	detcMinPollRuns       = 4   // MIN_POLL_RUNS
	detcMinCheckTurns     = 3   // MIN_CHECK_TURNS
	detcMaxCandidates     = 10  // MAX_CANDIDATES
	detcShortReplyChars   = 200 // SHORT_REPLY_CHARS
	detcExampleCap        = 200 // EXAMPLE_CAP
)

var detcSuggestions = map[string]string{
	"repeated_sequence":  "Wrap this exact sequence in one script (or a skill/hook that runs it) and let the model read only the result.",
	"templated_subagent": "Same prompt shape launched repeatedly: if the work is mechanical, make it a parameterised script or scheduled job; keep a subagent only for the judgment step.",
	"polling_loop":       "Replace the model re-check loop with a script that waits (until <condition>; exit code) or a hook/scheduled job that notifies on completion.",
	"parameter_sweep":    "Same command shape run with different parameters: drive the values from one script loop (for x in ...; do cmd \"$x\"; done) or a matrix/table run, and let the model read only the results.",
	"check_only_turn":    "Run it from a hook, pre-commit or make target and read the exit code; the model does not need a turn to learn that it passed.",
}

type detcTurnRef struct{ si, ti int }

// detcCand is _Cand.
type detcCand struct {
	kind, example string
	times         int64
	sessions      map[int]bool
	turns         *detcSet
	seqLen        int // extra["sequence_length"]; 0 = absent
}

func newDetcCand(kind, example string) *detcCand {
	return &detcCand{kind: kind, example: example, sessions: map[int]bool{}, turns: &detcSet{}}
}

// detcDistinctOK is _distinct_ok(calls).
func detcDistinctOK(calls []*detcCall) bool {
	keys := map[string]bool{}
	anyKind := false
	for _, c := range calls {
		keys[c.key] = true
		switch c.kind {
		case "bash", "grep", "glob", "agent", "other":
			anyKind = true
		}
	}
	return len(keys) >= 2 && anyKind
}

// detcSequences is detect_sequences(traces, deadline): ordered runs of 3+
// calls seen in 3+ sessions. An n-gram is the byte string of its interned ids
// (4 bytes each), a substring of its session's encoding.
func detcSequences(traces []*detcTrace, over func() bool) ([]*detcCand, bool) {
	intern := map[string]uint32{}
	encs := make([]string, len(traces))
	lens := make([]int, len(traces))
	for i, tr := range traces {
		b := make([]byte, 4*len(tr.calls))
		for j, c := range tr.calls {
			id, ok := intern[c.key]
			if !ok {
				id = uint32(len(intern))
				intern[c.key] = id
			}
			binary.LittleEndian.PutUint32(b[4*j:], id)
		}
		encs[i], lens[i] = string(b), len(tr.calls)
	}
	gram := func(si, pos, k int) string { return encs[si][4*pos : 4*(pos+k)] }

	sessCount := map[string]int{}
	for si := range encs {
		seen := map[string]bool{}
		for p := 0; p < lens[si]; p++ {
			if g := gram(si, p, 1); !seen[g] {
				seen[g] = true
				sessCount[g]++
			}
		}
	}
	goodPrev := map[string]bool{}
	for g, c := range sessCount {
		if c >= detcMinSeqSessions {
			goodPrev[g] = true
		}
	}
	goodByK := map[int]map[string]bool{}
	var ks []int
	k := 1
	for len(goodPrev) > 0 && k < detcMaxSeqLen {
		k++
		counts := map[string]int{}
		for si := range encs {
			if over() {
				return nil, true
			}
			if lens[si] < k {
				continue
			}
			seen := map[string]bool{}
			for p := 0; p+k <= lens[si]; p++ {
				g := gram(si, p, k)
				if seen[g] {
					continue
				}
				seen[g] = true
				if goodPrev[g[:4*(k-1)]] && goodPrev[g[4:]] {
					counts[g]++
				}
			}
		}
		goodPrev = map[string]bool{}
		for g, c := range counts {
			if c >= detcMinSeqSessions {
				goodPrev[g] = true
			}
		}
		if k >= detcMinSeqLen && len(goodPrev) > 0 {
			goodByK[k] = goodPrev
			ks = append(ks, k)
		}
	}
	if len(ks) == 0 {
		return nil, false
	}

	// Occurrences for the surviving n-grams only (first-occurrence order).
	var occOrder []string
	occ := map[string][]detcTurnRef{} // (session, position)
	for si := range encs {
		if over() {
			return nil, true
		}
		for _, k := range ks {
			good := goodByK[k]
			for pos := 0; pos+k <= lens[si]; pos++ {
				if g := gram(si, pos, k); good[g] {
					if _, has := occ[g]; !has {
						occOrder = append(occOrder, g)
					}
					occ[g] = append(occ[g], detcTurnRef{si, pos})
				}
			}
		}
	}

	type ranked struct {
		k, nsess int
		g        string
		places   []detcTurnRef
	}
	var rk []ranked
	for _, g := range occOrder {
		places := occ[g]
		sessions := map[int]bool{}
		for _, p := range places {
			sessions[p.si] = true
		}
		if len(sessions) < detcMinSeqSessions {
			continue
		}
		k := len(g) / 4
		p0 := places[0]
		if !detcDistinctOK(traces[p0.si].calls[p0.ti : p0.ti+k]) {
			continue
		}
		rk = append(rk, ranked{k, len(sessions), g, places})
	}
	// Longest first; a shorter run inside an accepted longer run in the same sessions is noise.
	sort.SliceStable(rk, func(a, b int) bool {
		if rk[a].k != rk[b].k {
			return rk[a].k > rk[b].k
		}
		return rk[a].nsess > rk[b].nsess
	})
	covered := map[string]int{}
	var cands []*detcCand
	for _, r := range rk {
		if n, has := covered[r.g]; has && n == r.nsess {
			continue
		}
		for kk := detcMinSeqLen; kk <= r.k; kk++ {
			for s := 0; s <= r.k-kk; s++ {
				sub := r.g[4*s : 4*(s+kk)]
				if _, has := covered[sub]; !has {
					covered[sub] = r.nsess
				}
			}
		}
		p0 := r.places[0]
		calls0 := traces[p0.si].calls[p0.ti : p0.ti+r.k]
		shapes := make([]string, len(calls0))
		for i, c := range calls0 {
			shapes[i] = c.shape
		}
		cand := newDetcCand("repeated_sequence", strings.Join(shapes, " -> "))
		var order []int
		bySession := map[int][]int{}
		for _, p := range r.places {
			if _, has := bySession[p.si]; !has {
				order = append(order, p.si)
			}
			bySession[p.si] = append(bySession[p.si], p.ti)
		}
		for _, si := range order {
			plist := append([]int(nil), bySession[si]...)
			sort.Ints(plist)
			lastEnd := -1
			for _, pos := range plist {
				if pos < lastEnd {
					continue
				}
				lastEnd = pos + r.k
				cand.times++
				cand.sessions[si] = true
				for _, c := range traces[si].calls[pos : pos+r.k] {
					cand.turns.add(detcTurnRef{si, c.turn})
				}
			}
		}
		cand.seqLen = r.k
		cands = append(cands, cand)
		if len(cands) >= 400 {
			break
		}
	}
	return cands, false
}

// detcSubagents is detect_subagents(traces).
func detcSubagents(traces []*detcTrace) []*detcCand {
	var order []string
	groups := map[string]*detcCand{}
	for si, tr := range traces {
		for _, c := range tr.calls {
			if c.kind != "agent" || c.promptKey == "" {
				continue
			}
			cand := groups[c.promptKey]
			if cand == nil {
				cand = newDetcCand("templated_subagent", c.promptKey)
				groups[c.promptKey] = cand
				order = append(order, c.promptKey)
			}
			cand.times++
			cand.sessions[si] = true
			cand.turns.add(detcTurnRef{si, c.turn})
		}
	}
	var out []*detcCand
	for _, k := range order {
		if c := groups[k]; c.times >= detcMinSubagentLaunch {
			out = append(out, c)
		}
	}
	return out
}

// detcPolling is detect_polling(traces).
func detcPolling(traces []*detcTrace) []*detcCand {
	re := detcRe()
	type gkey struct{ key, kind string }
	var order []gkey
	groups := map[gkey]*detcCand{}
	group := func(k gkey, example string) *detcCand {
		c := groups[k]
		if c == nil {
			c = newDetcCand(k.kind, example)
			groups[k] = c
			order = append(order, k)
		}
		return c
	}
	for si, tr := range traces {
		var runOrder []string
		runs := map[string][]*detcCall{}
		flush := func() {
			for _, key := range runOrder {
				calls := runs[key]
				if len(calls) < detcMinPollRuns {
					continue
				}
				var litOrder []string
				byLit := map[string][]*detcCall{}
				for _, c := range calls {
					l := c.lit
					if l == "" {
						l = c.shape
					}
					if _, has := byLit[l]; !has {
						litOrder = append(litOrder, l)
					}
					byLit[l] = append(byLit[l], c)
				}
				var loopCalls []*detcCall
				for _, l := range litOrder {
					if lc := byLit[l]; len(lc) >= detcMinPollRuns {
						loopCalls = append(loopCalls, lc...)
					}
				}
				if len(loopCalls) == 0 {
					var waiting []*detcCall
					for _, c := range calls {
						if pyx.ReSearch(re.sleepSeg, c.lit) != nil {
							waiting = append(waiting, c)
						}
					}
					if len(waiting) >= detcMinPollRuns {
						loopCalls = waiting
					}
				}
				switch {
				case len(loopCalls) > 0:
					cand := group(gkey{key, "polling_loop"}, loopCalls[0].shape)
					cand.times += int64(len(loopCalls))
					cand.sessions[si] = true
					for _, c := range loopCalls {
						cand.turns.add(detcTurnRef{si, c.turn})
					}
				case len(byLit) >= 2:
					cand := group(gkey{key, "parameter_sweep"}, calls[0].shape)
					cand.times += int64(len(calls))
					cand.sessions[si] = true
					for _, c := range calls {
						cand.turns.add(detcTurnRef{si, c.turn})
					}
				}
			}
			runOrder, runs = nil, map[string][]*detcCall{}
		}
		for _, c := range tr.calls {
			switch c.kind {
			case "edit":
				flush()
			case "bash":
				if _, has := runs[c.key]; !has {
					runOrder = append(runOrder, c.key)
				}
				runs[c.key] = append(runs[c.key], c)
			}
		}
		flush()
	}
	out := make([]*detcCand, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k])
	}
	return out
}

// detcCheckTurns is detect_check_turns(traces).
func detcCheckTurns(traces []*detcTrace) []*detcCand {
	var order []string
	groups := map[string]*detcCand{}
	for si, tr := range traces {
		for _, ut := range tr.uturns {
			if len(ut.calls) != 1 {
				continue
			}
			call := tr.calls[ut.calls[0]]
			if call.kind != "bash" || !call.chk || call.ok != 1 {
				continue
			}
			var reply int64
			for _, t := range ut.turns {
				reply += tr.turns[t].reply
			}
			if reply > detcShortReplyChars {
				continue
			}
			cand := groups[call.key]
			if cand == nil {
				cand = newDetcCand("check_only_turn", call.shape)
				groups[call.key] = cand
				order = append(order, call.key)
			}
			cand.times++
			cand.sessions[si] = true
			for _, t := range ut.turns {
				cand.turns.add(detcTurnRef{si, t})
			}
		}
	}
	var out []*detcCand
	for _, k := range order {
		if c := groups[k]; c.times >= detcMinCheckTurns {
			out = append(out, c)
		}
	}
	return out
}

// ---- assembly -------------------------------------------------------------------------

type detcPart struct {
	model string
	b     analytics.DbCoachBuckets // inp, out, cr, cc, cc_1h, cc_5m
}

// turnParts is _turn_parts(t, split): the billed parts of one turn.
func (s *detcScan) turnParts(t *detcTurn) []detcPart {
	if t.usage != nil {
		var out []detcPart
		for _, p := range analytics.DbCoachBilledParts(s.x.Db, t.usage, t.model, s.tier) {
			out = append(out, detcPart{p.Model, p.B})
		}
		if len(out) > 0 {
			return out
		}
	}
	return []detcPart{{t.model, analytics.DbCoachBuckets{t.fresh, t.out, t.cr, t.cc, t.cc1h, t.cc5m}}}
}

// price is the injected price(model, fresh, out, cache_read, cache_create, cc_1h, cc_5m)
// of _deterministic_candidates_data; ok=false is None.
func (s *detcScan) price(model string, b analytics.DbCoachBuckets) (float64, bool) {
	if model == "" || model == "unknown" {
		return 0, false
	}
	if b[4] != 0 || b[5] != 0 {
		c1, c5 := b[4], b[5]
		return dbcore.DbPricingModelCost(s.x.Db, model, b[0], b[1], b[2], b[3], s.tier, &c1, &c5, false), true
	}
	return dbcore.DbPricingModelCost(s.x.Db, model, b[0], b[1], b[2], b[3], s.tier, nil, nil, false), true
}

type detcStats struct {
	in, cr, out, total int64
	cost               float64 // round(cost, 4)
	complete           bool
	turns              int64
}

// priceTurns is _price_turns(traces, turns, price, split).
func (s *detcScan) priceTurns(traces []*detcTrace, turns *detcSet) detcStats {
	var fresh, cr, cc, out, priced, unpriced int64
	cost := 0.0
	for _, r := range turns.refs() {
		t := traces[r.si].turns[r.ti]
		turnCost := 0.0
		turnUnpriced := false
		for _, p := range s.turnParts(t) {
			fresh += p.b[0]
			out += p.b[1]
			cr += p.b[2]
			cc += p.b[3]
			c, ok := s.price(p.model, p.b)
			if !ok || (c == 0 && (p.b[0] != 0 || p.b[2] != 0 || p.b[3] != 0 || p.b[1] != 0)) {
				turnUnpriced = true
			} else {
				turnCost = float64(turnCost + c)
			}
		}
		if turnUnpriced {
			unpriced++
		} else {
			cost = float64(cost + turnCost)
			priced++
		}
	}
	in := fresh + cr + cc
	return detcStats{in: in, cr: cr, out: out, total: in + out,
		cost: pyx.RoundN(pyx.Fl(cost), 4).F, complete: unpriced == 0, turns: priced + unpriced}
}

func (st detcStats) obj() pyx.JsonObj {
	return pyx.JsonObj{
		{K: "input_tokens", V: st.in},
		{K: "cache_read_tokens", V: st.cr},
		{K: "output_tokens", V: st.out},
		{K: "total_tokens", V: st.total},
		{K: "cost_usd", V: st.cost},
		{K: "cost_complete", V: st.complete},
		{K: "turns", V: st.turns},
	}
}

// detcFinishExample is _finish_example(text, redact).
func detcFinishExample(text string, red *detcRedactor) string {
	out := pyx.StripSpace(pyx.ReSub(detcRe().ws, red.redact(text), detcConst(" "), 0))
	if pyx.RuneLen(out) <= detcExampleCap {
		return out
	}
	return pyx.RuneHead(out, detcExampleCap-3) + "..."
}

// analyse is analyse(traces, price, redact, deadline, split): the candidate
// entries, the union totals and whether the sequence search ran out of time.
func (s *detcScan) analyse(traces []*detcTrace, totalDeadline float64) ([]any, pyx.JsonObj, bool) {
	cands := detcCheckTurns(traces)
	cands = append(cands, detcPolling(traces)...)
	cands = append(cands, detcSubagents(traces)...)
	seq, partial := detcSequences(traces, func() bool { return detcMono() >= totalDeadline })
	cands = append(cands, seq...)
	type scored struct {
		c  *detcCand
		st detcStats
	}
	sc := make([]scored, 0, len(cands))
	for _, c := range cands {
		sc = append(sc, scored{c, s.priceTurns(traces, c.turns)})
	}
	sort.SliceStable(sc, func(a, b int) bool {
		x, y := sc[a], sc[b]
		if x.st.total != y.st.total {
			return x.st.total > y.st.total
		}
		if x.st.cost != y.st.cost {
			return x.st.cost > y.st.cost
		}
		return x.c.times > y.c.times
	})
	if len(sc) > detcMaxCandidates {
		sc = sc[:detcMaxCandidates]
	}
	out := []any{}
	union := &detcSet{}
	for _, e := range sc {
		c, st := e.c, e.st
		union.union(c.turns)
		entry := pyx.JsonObj{
			{K: "kind", V: c.kind},
			{K: "example", V: detcFinishExample(c.example, s.red)},
			{K: "times_seen", V: c.times},
			{K: "sessions_seen", V: int64(len(c.sessions))},
			{K: "tokens", V: pyx.JsonObj{{K: "input_tokens", V: st.in}, {K: "cache_read_tokens", V: st.cr}, {K: "output_tokens", V: st.out},
				{K: "total_tokens", V: st.total}}},
			{K: "cost_usd", V: st.cost},
			{K: "cost_complete", V: st.complete},
			{K: "suggestion", V: detcSuggestions[c.kind]},
			{K: "basis", V: detcBasis},
		}
		if c.seqLen > 0 {
			entry = append(entry, pyx.JsonKV{K: "sequence_length", V: int64(c.seqLen)})
		}
		if c.kind == "templated_subagent" {
			entry = append(entry, pyx.JsonKV{K: "tokens_scope", V: detcTemplatedTokenNote})
		}
		out = append(out, entry)
	}
	return out, s.priceTurns(traces, union).obj(), partial
}
