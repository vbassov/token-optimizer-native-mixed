package transcript

// Port of sessions.parse_session_turns (Claude transcripts), line for line.

import (
	"math"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type turn struct {
	index                              int64
	inp, out, cr, cc, cc1h, cc5m       int64
	model                              string
	ts                                 []byte // raw record timestamp (JSON)
	gap                                *int64
	tools                              []string
	cost                               float64
	reqKey                             string // "" = None
	msgID                              string // the API message id (message.id), "" = None
	ctxCache, resumeRead, resumeCreate int64
	opt                                []string // optional keys in insertion order
}

func (t *turn) has(k string) bool {
	for _, o := range t.opt {
		if o == k {
			return true
		}
	}
	return false
}

func (t *turn) setOpt(k string, v int64) {
	switch k {
	case "ctx_cache":
		t.ctxCache = v
	case "resume_cache_read":
		t.resumeRead = v
	case "resume_cache_creation":
		t.resumeCreate = v
	}
	if !t.has(k) {
		t.opt = append(t.opt, k)
	}
}

func (t *turn) opt64(k string) int64 {
	switch k {
	case "ctx_cache":
		return t.ctxCache
	case "resume_cache_read":
		return t.resumeRead
	}
	return t.resumeCreate
}

func (t *turn) encode() []byte {
	o := pyx.Obj{
		{K: "turn_index", V: pyx.JSONInt(t.index)},
		{K: "role", V: pyx.JSONStr("assistant")},
		{K: "input_tokens", V: pyx.JSONInt(t.inp)},
		{K: "output_tokens", V: pyx.JSONInt(t.out)},
		{K: "cache_read", V: pyx.JSONInt(t.cr)},
		{K: "cache_creation", V: pyx.JSONInt(t.cc)},
		{K: "cache_creation_1h", V: pyx.JSONInt(t.cc1h)},
		{K: "cache_creation_5m", V: pyx.JSONInt(t.cc5m)},
		{K: "model", V: pyx.JSONStr(t.model)},
		{K: "timestamp", V: t.ts},
	}
	if t.gap == nil {
		o = append(o, pyx.Kv{K: "gap_since_prev_seconds", V: pyx.JSONNull})
	} else {
		o = append(o, pyx.Kv{K: "gap_since_prev_seconds", V: pyx.JSONInt(*t.gap)})
	}
	tools := make([][]byte, len(t.tools))
	for i, n := range t.tools {
		tools[i] = pyx.JSONStr(n)
	}
	o = append(o, pyx.Kv{K: "tools_used", V: pyx.EncodeArr(tools)}, pyx.Kv{K: "cost_usd", V: pyx.JSONFloat(t.cost)})
	if t.reqKey == "" {
		o = append(o, pyx.Kv{K: "request_id", V: pyx.JSONNull})
	} else {
		o = append(o, pyx.Kv{K: "request_id", V: pyx.JSONStr(t.reqKey)})
	}
	// message_id: what the desktop app's rows name a reply by (the transcript's message.id).
	if t.msgID == "" {
		o = append(o, pyx.Kv{K: "message_id", V: pyx.JSONNull})
	} else {
		o = append(o, pyx.Kv{K: "message_id", V: pyx.JSONStr(t.msgID)})
	}
	for _, k := range t.opt {
		o = append(o, pyx.Kv{K: k, V: pyx.JSONInt(t.opt64(k))})
	}
	return o.Encode()
}

func ComputeTurns(j *JobState, lines func(func(pyx.Val) bool)) []byte {
	var turns []*turn
	byKey := map[string]*turn{}
	partsByKey := map[string][]part{}
	var turnIndex int64
	var prevCall *pyx.DT

	for rec := range lines {
		if !pyx.StrEq(pyx.Get(rec, "type"), "assistant") {
			continue
		}
		msg := pyx.Get(rec, "message")
		if !pyx.IsObj(msg) {
			continue
		}
		usage := pyx.Get(msg, "usage")
		if !pyx.Truthy(usage) || !pyx.IsObj(usage) {
			continue
		}
		inp := pyx.SafeInt(pyx.Get(usage, "input_tokens"))
		out := pyx.SafeInt(pyx.Get(usage, "output_tokens"))
		cr := pyx.SafeInt(pyx.Get(usage, "cache_read_input_tokens"))
		var nested pyx.Val
		if c := pyx.Get(usage, "cache_creation"); pyx.IsObj(c) {
			nested = c
		}
		cc1h := pyx.SafeInt(pyx.OrVal(pyx.Get(nested, "ephemeral_1h_input_tokens"), pyx.Get(usage, "ephemeral_1h_input_tokens")))
		cc5m := pyx.SafeInt(pyx.OrVal(pyx.Get(nested, "ephemeral_5m_input_tokens"), pyx.Get(usage, "ephemeral_5m_input_tokens")))
		cc := pyx.SafeInt(pyx.Get(usage, "cache_creation_input_tokens"))
		if cc == 0 {
			cc = cc1h + cc5m
		}
		model := recordModel(msg)

		var tools []string
		for _, b := range pyx.Items(pyx.Get(msg, "content")) {
			if !pyx.IsObj(b) || !pyx.StrEq(pyx.Get(b, "type"), "tool_use") {
				continue
			}
			if name := pyx.Get(b, "name"); name == nil {
				tools = append(tools, "")
			} else {
				tools = append(tools, pyx.StrKey(name))
			}
		}

		reqKey := usageRequestKey(rec, msg)
		var prior *turn
		if reqKey != "" {
			prior = byKey[reqKey]
		}

		tsV := pyx.Get(rec, "timestamp")
		var gap *int64
		if prior == nil && pyx.Truthy(tsV) && pyx.IsStr(tsV) {
			t := pyx.IsoTS(tsV)
			if prevCall != nil {
				d := pyx.SecondsBetween(t, *prevCall)
				var g int64
				if d > 0 {
					g = int64(math.RoundToEven(d))
				}
				gap = &g
			}
			prevCall = &t
		}
		parts := j.billedUsageParts(usage, model)
		cost := j.priceParts(parts, true)

		t := &turn{index: turnIndex, inp: inp, out: out, cr: cr, cc: cc, cc1h: cc1h, cc5m: cc5m,
			model: model, gap: gap, tools: tools, cost: pyx.Round6(cost), reqKey: reqKey}
		if v := pyx.Get(msg, "id"); pyx.Truthy(v) {
			t.msgID = pyx.StrKey(v)
		}
		if it := executorUsage(usage, true); it != nil {
			t.setOpt("ctx_cache", contextTokenCount(it)-pyx.SafeInt(pyx.Get(it, "input_tokens")))
		}
		if it := executorUsage(usage, false); it != nil {
			read := pyx.SafeInt(pyx.Get(it, "cache_read_input_tokens"))
			t.setOpt("resume_cache_read", read)
			t.setOpt("resume_cache_creation", contextTokenCount(it)-read-pyx.SafeInt(pyx.Get(it, "input_tokens")))
		}

		if prior != nil {
			latest := t.out >= prior.out
			prior.inp = max(prior.inp, t.inp)
			prior.out = max(prior.out, t.out)
			prior.cr = max(prior.cr, t.cr)
			prior.cc = max(prior.cc, t.cc)
			prior.cc1h = max(prior.cc1h, t.cc1h)
			prior.cc5m = max(prior.cc5m, t.cc5m)
			before := len(prior.tools)
			for _, name := range t.tools {
				found := false
				for _, p := range prior.tools[:before] {
					if p == name {
						found = true
						break
					}
				}
				if !found {
					prior.tools = append(prior.tools, name)
				}
			}
			if model != "" && model != "unknown" {
				prior.model = model
			}
			for _, k := range []string{"ctx_cache", "resume_cache_read", "resume_cache_creation"} {
				if t.has(k) && (latest || !prior.has(k)) {
					prior.setOpt(k, t.opt64(k))
				}
			}
			merged := partsByKey[reqKey]
			for i, p := range parts {
				if i == len(merged) {
					merged = append(merged, p)
					continue
				}
				merged[i].b = maxBuckets(merged[i].b, p.b)
				if p.model != "" && p.model != "unknown" {
					merged[i].model = p.model
				}
			}
			partsByKey[reqKey] = merged
			prior.cost = pyx.Round6(j.priceParts(merged, true))
			continue
		}
		t.ts = pyx.RawOrNullV(tsV) // copy: the parser reuses its memory
		turns = append(turns, t)
		if reqKey != "" {
			byKey[reqKey] = t
			partsByKey[reqKey] = append([]part(nil), parts...)
		}
		turnIndex++
	}
	out := make([][]byte, len(turns))
	for i, t := range turns {
		out[i] = t.encode()
	}
	return pyx.EncodeArr(out)
}
