package transcript

// Port of sessions._parse_session_jsonl (Claude transcripts), line for line,
// plus _aggregate_request_usage, _daily_usage_from_merged and
// trends._compute_call_gap_stats. The topic is left to Python: the parser
// returns the first candidate user records and Python runs
// _extract_topic(_task_user_text(record)) on them (credential redaction).

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const topicCandidates = 16

// ordInt is a str->int dict with insertion order.
type ordInt struct {
	keys []string
	vals map[string]int64
}

func newOrdInt() *ordInt { return &ordInt{vals: map[string]int64{}} }

func (o *ordInt) add(k string, d int64) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] += d
}

func (o *ordInt) encode() []byte {
	out := make(pyx.Obj, len(o.keys))
	for i, k := range o.keys {
		out[i] = pyx.Kv{K: k, V: pyx.JsonInt(o.vals[k])}
	}
	return out.Encode()
}

type modelBuckets struct{ fresh, cr, cc, cc1h, cc5m, out int64 }

func (m *modelBuckets) addReq(b Buckets) {
	m.fresh += b.Inp
	m.cr += b.Cr
	m.cc += b.Cc
	m.cc1h += b.Cc1h
	m.cc5m += b.Cc5m
	m.out += b.Out
}

func (m *modelBuckets) encode() []byte {
	return pyx.Obj{{K: "fresh_input", V: pyx.JsonInt(m.fresh)}, {K: "cache_read", V: pyx.JsonInt(m.cr)}, {K: "cache_create", V: pyx.JsonInt(m.cc)},
		{K: "cache_create_1h", V: pyx.JsonInt(m.cc1h)}, {K: "cache_create_5m", V: pyx.JsonInt(m.cc5m)}, {K: "output", V: pyx.JsonInt(m.out)}}.Encode()
}

// ordBuckets is a str->modelBuckets dict with insertion order.
type ordBuckets struct {
	keys []string
	vals map[string]*modelBuckets
}

func newOrdBuckets() *ordBuckets { return &ordBuckets{vals: map[string]*modelBuckets{}} }

func (o *ordBuckets) get(k string) *modelBuckets {
	b, ok := o.vals[k]
	if !ok {
		b = &modelBuckets{}
		o.vals[k] = b
		o.keys = append(o.keys, k)
	}
	return b
}

func (o *ordBuckets) encode() []byte {
	out := make(pyx.Obj, len(o.keys))
	for i, k := range o.keys {
		out[i] = pyx.Kv{K: k, V: o.vals[k].encode()}
	}
	return out.Encode()
}

// tsInfo keeps what the parser needs from a record timestamp after the line
// is gone: its JSON, and the parsed datetime when Python would parse it.
type tsInfo struct {
	raw    []byte
	truthy bool
	parsed *pyx.DT // set for a truthy str (else Python skips the parse)
}

func newTsInfo(v pyx.Val) tsInfo {
	t := tsInfo{raw: pyx.RawOrNullV(v), truthy: pyx.Truthy(v)}
	if t.truthy && pyx.IsStr(v) {
		p := pyx.IsoTS(v)
		t.parsed = &p
	}
	return t
}

type reqEntry struct {
	b       Buckets
	model   string
	ts      tsInfo
	advisor bool
	day     string // "" = None
}

type dayMetric struct {
	messages                  int64
	skills, subagents, tools  *ordInt
	first, last, durationMins float64
	seen                      bool
}

// pyWS is the character class of Python's \s for str patterns (str.isspace).
const pyWS = `[\t\n\v\f\r\x1c-\x20\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

// slashCommandRE is measure._SLASH_COMMAND_RE.
var slashCommandRE = pyx.LazyRe(
	`<command-name>` + pyWS + `*/?` + pyWS + `*([A-Za-z0-9:_+.-]+)` + pyWS + `*</command-name>`)

// textOf is `block.get("text") or ""` for a text block; a truthy non-str
// would make Python raise, so that falls back.
func textOf(block pyx.Val) string {
	t := pyx.Get(block, "text")
	if !pyx.Truthy(t) {
		return ""
	}
	if !pyx.IsStr(t) {
		pyx.Fb("non-string text block")
	}
	return pyx.StrVal(t)
}

// osrcPromptText is sessions._osrc_prompt_text for a user record.
func osrcPromptText(rec pyx.Val) string {
	message := pyx.Get(rec, "message")
	if !pyx.Truthy(message) {
		return "" // `or {}`: content None
	}
	content := message
	if pyx.IsObj(message) {
		content = pyx.Get(message, "content")
	}
	switch {
	case pyx.IsStr(content):
		return pyx.StrVal(content)
	case pyx.IsArr(content):
		its := pyx.Items(content)
		parts := make([]string, len(its))
		for i, b := range its {
			switch {
			case pyx.IsObj(b) && pyx.StrEq(pyx.Get(b, "type"), "text"):
				parts[i] = textOf(b)
			case pyx.IsStr(b):
				parts[i] = pyx.StrVal(b)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// userContent is `message.get("content") if isinstance(message, dict) else message`
// for record.get("message", {}); present reports whether message was present.
func userContent(rec pyx.Val) (content pyx.Val, present bool) {
	message := pyx.Get(rec, "message")
	if message == nil {
		return nil, false
	}
	if pyx.IsObj(message) {
		return pyx.Get(message, "content"), true
	}
	return message, true
}

// leadingUserText is sessions._leading_user_text(record.get("message", {})).
func leadingUserText(rec pyx.Val) string {
	content, _ := userContent(rec)
	switch {
	case pyx.IsStr(content):
		return pyx.StrVal(content)
	case pyx.IsArr(content):
		its := pyx.Items(content)
		if len(its) == 0 || !pyx.IsObj(its[0]) || !pyx.StrEq(pyx.Get(its[0], "type"), "text") {
			return ""
		}
		return textOf(its[0])
	}
	return ""
}

// taskTextCertainlyEmpty: _task_user_text(record) returns "" for sure.
func taskTextCertainlyEmpty(rec pyx.Val) bool {
	if pyx.Truthy(pyx.Get(rec, "isMeta")) || pyx.Truthy(pyx.Get(rec, "isCompactSummary")) {
		return true
	}
	content, present := userContent(rec)
	if !present {
		return true // {} -> content None
	}
	if pyx.IsStr(content) {
		return false
	}
	if !pyx.IsArr(content) {
		return true
	}
	for _, b := range pyx.Items(content) {
		if pyx.IsStr(b) || (pyx.IsObj(b) && pyx.StrEq(pyx.Get(b, "type"), "text")) {
			return false
		}
	}
	return true
}

func ComputeSession(j *JobState, lines func(func(pyx.Val) bool), job ComputeJob) []byte {
	var ws, we *pyx.DT
	if job.Ws != "" {
		t, ok := pyx.ParseISO(job.Ws)
		if !ok {
			pyx.Fb("window start")
		}
		ws = &t
	}
	if job.We != "" {
		t, ok := pyx.ParseISO(job.We)
		if !ok {
			pyx.Fb("window end")
		}
		we = &t
	}
	windowed := ws != nil || we != nil

	isSidechain := job.Reason != ""
	sidechainReason := job.Reason
	firstUserSeen := false
	var version, slug []byte
	var candidates [][]byte
	moreCandidates := false
	var firstTs, lastTs *pyx.DT
	var messageCount int64
	counted := map[string]bool{}
	var convRecords int64
	skills, subagents, toolCalls := newOrdInt(), newOrdInt(), newOrdInt()
	var reqKeys []string
	reqs := map[string]*reqEntry{}
	var reportedIn, reportedOut int64
	reportedModel := newOrdInt()
	var dayKeys []string
	days := map[string]*dayMetric{}
	delta := map[string]map[string]int64{"skills": {}, "subagents": {}, "tool_calls": {}}

	for rec := range lines {
		if pyx.Jkind(pyx.Get(rec, "isSidechain")) == 't' {
			isSidechain = true
			sidechainReason = "isSidechain"
		}
		typ := pyx.Get(rec, "type")
		recUser := pyx.StrEq(typ, "user")
		recAssistant := pyx.StrEq(typ, "assistant")

		if recUser && !firstUserSeen {
			if prompt := osrcPromptText(rec); prompt != "" {
				firstUserSeen = true
				if !isSidechain && (strings.Contains(prompt, "OSRC::PROGRESS") || strings.Contains(prompt, "OSRC::DONE")) {
					isSidechain = true
					sidechainReason = "osrc_prompt"
				}
			}
		}
		if version == nil {
			if v := pyx.Get(rec, "version"); pyx.Truthy(v) {
				version = pyx.RawOrNullV(v)
			}
		}
		if slug == nil {
			if v := pyx.Get(rec, "slug"); pyx.Truthy(v) {
				slug = pyx.RawOrNullV(v)
			}
		}

		tsV := pyx.Get(rec, "timestamp")
		if windowed {
			switch pyx.Jkind(tsV) {
			case 0, 'n':
				continue // str(None) does not parse: record skipped
			case '"':
				t, ok := pyx.ParseISO(pyx.StrVal(tsV))
				if !ok {
					pyx.Fb("window timestamp shape")
				}
				if ws != nil && t.Us < ws.Us {
					continue
				}
				if we != nil && t.Us >= we.Us {
					continue
				}
			default:
				pyx.Fb("non-string timestamp in window")
			}
		}

		var ts *pyx.DT
		if pyx.Truthy(tsV) && pyx.IsStr(tsV) {
			t := pyx.IsoTS(tsV)
			ts = &t
			if firstTs == nil {
				firstTs = ts
			}
			lastTs = ts
		}
		recordDay := ""
		if ts != nil {
			recordDay = j.localDay(*ts)
		}
		priorMessages := messageCount
		for _, d := range delta {
			clear(d)
		}

		if recUser && !taskTextCertainlyEmpty(rec) {
			// `if rec_type == "user" and topic is None`: Python takes the first hit.
			if len(candidates) < topicCandidates {
				c := pyx.RawJSON(nil, rec)
				if j.Sm.Masked {
					c = pyx.UnmaskJSON(c) // json.loads gives the reader the surrogate back
				}
				candidates = append(candidates, c)
			} else {
				moreCandidates = true
			}
		}
		if recUser || recAssistant {
			convRecords++
		}

		if recAssistant {
			var mid pyx.Val
			if m := pyx.Get(rec, "message"); pyx.IsObj(m) {
				mid = pyx.OrVal(pyx.Get(m, "id"), pyx.Get(rec, "requestId"))
			}
			mid = pyx.OrVal(mid, pyx.Get(rec, "requestId"))
			if pyx.IsNone(mid) {
				messageCount++
			} else if k := pyx.StrKey(mid); !counted[k] {
				counted[k] = true
				messageCount++
			}
		} else if recUser {
			c, _ := userContent(rec)
			allToolResults := false
			if its := pyx.Items(c); len(its) > 0 {
				allToolResults = true
				for _, b := range its {
					if !pyx.IsObj(b) || !pyx.StrEq(pyx.Get(b, "type"), "tool_result") {
						allToolResults = false
						break
					}
				}
			}
			if !allToolResults && !pyx.Truthy(pyx.Get(rec, "isMeta")) && !pyx.Truthy(pyx.Get(rec, "isCompactSummary")) {
				messageCount++
			}
		}

		if recUser {
			lead := pyx.StripSpaceLeft(leadingUserText(rec))
			if strings.HasPrefix(lead, "<command-name>") && strings.Contains(lead, "<command-args>") {
				for _, m := range slashCommandRE().FindAllStringSubmatch(lead, -1) {
					if sk, ok := j.Ctx.ResolveSkill(m[1]); ok {
						skills.add(sk, 1)
						delta["skills"][sk]++
					}
				}
			}
		}

		if recAssistant {
			msg := pyx.Get(rec, "message")
			if !pyx.IsObj(msg) {
				msg = nil // record.get("message", {}) that is not a dict -> {}
			}
			for _, b := range pyx.Items(pyx.Get(msg, "content")) {
				if !pyx.IsObj(b) || !pyx.StrEq(pyx.Get(b, "type"), "tool_use") {
					continue
				}
				name := ""
				if v := pyx.Get(b, "name"); v != nil {
					name = pyx.StrKey(v)
				}
				toolCalls.add(name, 1)
				delta["tool_calls"][name]++
				inp := pyx.Get(b, "input")
				if !pyx.IsObj(inp) {
					inp = nil
				}
				if name == "Skill" {
					sk := "unknown"
					if v := pyx.Get(inp, "skill"); v != nil {
						sk = pyx.StrKey(v)
					}
					skills.add(sk, 1)
					delta["skills"][sk]++
				} else if name == "Task" || name == "Agent" {
					at := "unknown"
					if v := pyx.Get(inp, "subagent_type"); v != nil {
						at = pyx.StrKey(v)
					}
					subagents.add(at, 1)
					delta["subagents"][at]++
				}
			}

			reqID := usageRequestKey(rec, msg)
			if usage := pyx.Get(msg, "usage"); pyx.Truthy(usage) && pyx.IsObj(usage) {
				inTok := pyx.SafeInt(pyx.Get(usage, "input_tokens"))
				outTok := pyx.SafeInt(pyx.Get(usage, "output_tokens"))
				model := recordModel(msg)
				reportedIn += inTok
				reportedOut += outTok
				reportedModel.add(model, inTok+outTok)
				key := reqID
				if key == "" {
					key = "__noreq__" + strconv.Itoa(len(reqKeys))
				}
				var tsi *tsInfo
				for i, p := range j.billedUsageParts(usage, model) {
					pk := key
					if i > 0 {
						pk = key + "#advisor" + strconv.Itoa(i)
					}
					if tsi == nil {
						t := newTsInfo(tsV)
						tsi = &t
					}
					prev := reqs[pk]
					if prev == nil {
						reqs[pk] = &reqEntry{b: p.b, model: p.model, ts: *tsi, advisor: i > 0}
						reqKeys = append(reqKeys, pk)
						continue
					}
					prev.b = maxBuckets(prev.b, p.b)
					if p.model != "" && p.model != "unknown" {
						prev.model = p.model
					}
					if tsi.truthy {
						prev.ts = *tsi
					}
				}
			}
		}

		if recordDay != "" {
			dm := days[recordDay]
			if dm == nil {
				dm = &dayMetric{skills: newOrdInt(), subagents: newOrdInt(), tools: newOrdInt()}
				days[recordDay] = dm
				dayKeys = append(dayKeys, recordDay)
			}
			dm.messages += messageCount - priorMessages
			for _, g := range []struct {
				global *ordInt
				d      map[string]int64
				target *ordInt
			}{{skills, delta["skills"], dm.skills}, {subagents, delta["subagents"], dm.subagents}, {toolCalls, delta["tool_calls"], dm.tools}} {
				if len(g.d) == 0 {
					continue
				}
				// Python walks the running totals in their insertion order.
				for _, k := range g.global.keys {
					if d := g.d[k]; d != 0 {
						g.target.add(k, d)
					}
				}
			}
			epoch := ts.Timestamp()
			if !dm.seen {
				dm.first, dm.last, dm.seen = epoch, epoch, true
			} else {
				dm.first = math.Min(dm.first, epoch)
				dm.last = math.Max(dm.last, epoch)
			}
			dm.durationMins = float64(float64(dm.last-dm.first) / 60)
		}
	}

	if convRecords == 0 {
		return pyx.JsonNull
	}

	// _aggregate_request_usage + _daily_usage_from_merged
	var totIn, totOut, totCR, totCC, totCC1h, totCC5m, apiCalls int64
	var callTimes []pyx.DT
	modelUsage := newOrdInt()
	breakdown := newOrdBuckets()
	daily := map[string]*ordBuckets{}
	var dailyKeys []string
	for _, k := range reqKeys {
		u := reqs[k]
		if u.ts.parsed != nil {
			u.day = j.localDay(*u.ts.parsed)
		}
		totIn += u.b.Inp
		totOut += u.b.Out
		totCR += u.b.Cr
		totCC += u.b.Cc
		totCC1h += u.b.Cc1h
		totCC5m += u.b.Cc5m
		if !u.advisor {
			apiCalls++
			if u.ts.parsed != nil {
				callTimes = append(callTimes, *u.ts.parsed)
			}
		}
		modelUsage.add(u.model, u.b.Inp+u.b.Cc+u.b.Out)
		breakdown.get(u.model).addReq(u.b)
		day := u.day
		if day == "" {
			day = "undated" // UNDATED_USAGE_KEY
		}
		dd := daily[day]
		if dd == nil {
			dd = newOrdBuckets()
			daily[day] = dd
			dailyKeys = append(dailyKeys, day)
		}
		model := u.model
		if model == "" {
			model = "unknown"
		}
		dd.get(model).addReq(u.b)
	}

	// duration: max(0, delta / 60) keeps an int 0 unless positive
	duration := pyx.JsonInt(0)
	if firstTs != nil && lastTs != nil {
		if d := float64(pyx.SecondsBetween(*lastTs, *firstTs) / 60); d > 0 {
			duration = pyx.JsonFloat(d)
		}
	}
	fullInput := totIn + totCR + totCC
	hitRate := 0.0
	if fullInput > 0 {
		hitRate = float64(totCR) / float64(fullInput)
	}
	avg, mx, p95 := gapStats(callTimes)

	dailyUsage := make(pyx.Obj, len(dailyKeys))
	for i, d := range dailyKeys {
		dailyUsage[i] = pyx.Kv{K: d, V: daily[d].encode()}
	}
	dailyMetrics := make(pyx.Obj, len(dayKeys))
	for i, d := range dayKeys {
		m := days[d]
		dailyMetrics[i] = pyx.Kv{K: d, V: pyx.Obj{
			{K: "message_count", V: pyx.JsonInt(m.messages)},
			{K: "skills", V: m.skills.encode()},
			{K: "subagents", V: m.subagents.encode()},
			{K: "tool_calls", V: m.tools.encode()},
			{K: "duration_minutes", V: pyx.JsonFloat(m.durationMins)},
			{K: "first", V: pyx.JsonFloat(m.first)},
			{K: "last", V: pyx.JsonFloat(m.last)},
		}.Encode()}
	}
	requestUsage := make(pyx.Obj, len(reqKeys))
	for i, k := range reqKeys {
		u := reqs[k]
		e := pyx.Obj{{K: "inp", V: pyx.JsonInt(u.b.Inp)}, {K: "out", V: pyx.JsonInt(u.b.Out)}, {K: "cr", V: pyx.JsonInt(u.b.Cr)},
			{K: "cc", V: pyx.JsonInt(u.b.Cc)}, {K: "cc_1h", V: pyx.JsonInt(u.b.Cc1h)}, {K: "cc_5m", V: pyx.JsonInt(u.b.Cc5m)},
			{K: "model", V: pyx.JsonStr(u.model)}, {K: "ts", V: u.ts.raw}}
		if u.advisor {
			e = append(e, pyx.Kv{K: "advisor", V: pyx.JsonBool(true)})
		}
		if u.day == "" {
			e = append(e, pyx.Kv{K: "day", V: pyx.JsonNull})
		} else {
			e = append(e, pyx.Kv{K: "day", V: pyx.JsonStr(u.day)})
		}
		requestUsage[i] = pyx.Kv{K: k, V: e.Encode()}
	}
	orNull := func(b []byte) []byte {
		if b == nil {
			return pyx.JsonNull
		}
		return b
	}
	firstISO := pyx.JsonNull
	if firstTs != nil {
		firstISO = pyx.JsonStr(firstTs.Isoformat())
	}
	reason := pyx.JsonNull
	if sidechainReason != "" {
		reason = pyx.JsonStr(sidechainReason)
	}
	res := pyx.Obj{
		{K: "version", V: orNull(version)},
		{K: "slug", V: orNull(slug)},
		{K: "topic", V: pyx.JsonNull}, // filled in by Python from __topic_candidates
		{K: "duration_minutes", V: duration},
		{K: "total_input_tokens", V: pyx.JsonInt(fullInput)},
		{K: "total_output_tokens", V: pyx.JsonInt(totOut)},
		{K: "total_cache_read", V: pyx.JsonInt(totCR)},
		{K: "total_cache_create", V: pyx.JsonInt(totCC)},
		{K: "total_cache_create_1h", V: pyx.JsonInt(totCC1h)},
		{K: "total_cache_create_5m", V: pyx.JsonInt(totCC5m)},
		{K: "cache_hit_rate", V: pyx.JsonFloat(hitRate)},
		{K: "avg_call_gap_seconds", V: avg},
		{K: "max_call_gap_seconds", V: mx},
		{K: "p95_call_gap_seconds", V: p95},
		{K: "model_usage", V: modelUsage.encode()},
		{K: "model_usage_breakdown", V: breakdown.encode()},
		{K: "daily_usage", V: dailyUsage.Encode()},
		{K: "daily_metrics", V: dailyMetrics.Encode()},
		{K: "request_usage", V: requestUsage.Encode()},
		{K: "reported_input_tokens", V: pyx.JsonInt(reportedIn)},
		{K: "reported_output_tokens", V: pyx.JsonInt(reportedOut)},
		{K: "reported_model_usage", V: reportedModel.encode()},
		{K: "skills_used", V: skills.encode()},
		{K: "subagents_used", V: subagents.encode()},
		{K: "tool_calls", V: toolCalls.encode()},
		{K: "message_count", V: pyx.JsonInt(messageCount)},
		{K: "api_calls", V: pyx.JsonInt(apiCalls)},
		{K: "first_ts", V: firstISO},
		{K: "is_sidechain", V: pyx.JsonBool(isSidechain)},
		{K: "sidechain_reason", V: reason},
		{K: "__topic_candidates", V: pyx.EncodeArr(candidates)},
		{K: "__topic_more", V: pyx.JsonBool(moreCandidates)},
	}
	// A stand-in outside the candidates (which carry the escapes again) is a
	// lone surrogate in a name, id or version that Python carries on.
	for _, p := range res {
		if p.K != "__topic_candidates" && j.Sm.LeakedBytes(p.V) {
			pyx.Fb("surrogate escape")
		}
	}
	return res.Encode()
}

// gapStats is trends._compute_call_gap_stats.
func gapStats(times []pyx.DT) (avg, mx, p95 []byte) {
	if len(times) < 2 {
		return pyx.JsonNull, pyx.JsonNull, pyx.JsonNull
	}
	var gaps []float64
	for i := 1; i < len(times); i++ {
		if d := pyx.SecondsBetween(times[i], times[i-1]); d >= 0 {
			gaps = append(gaps, d)
		}
	}
	if len(gaps) == 0 {
		return pyx.JsonNull, pyx.JsonNull, pyx.JsonNull
	}
	sorted := append([]float64(nil), gaps...)
	sort.Float64s(sorted)
	n := len(sorted)
	idx := int(math.Ceil(float64(float64(n)*0.95))) - 1
	idx = max(0, min(n-1, idx))
	m := gaps[0]
	for _, g := range gaps[1:] {
		if g > m {
			m = g
		}
	}
	return pyx.JsonFloat(float64(pyx.Sum(gaps) / float64(len(gaps)))), pyx.JsonFloat(m), pyx.JsonFloat(sorted[idx])
}
