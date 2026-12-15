package quality

// pt_quality_turncost.go: what the next API call of a session costs, for the
// status line and the desktop band (no Python twin).
//
// The status telemetry, which already reads each transcript incrementally from
// its last offset, keeps the last ptQCallRingMax calls of the main thread
// (time, context size, output) and the context size right after the last
// compaction. ptQTurnCost turns that into the quality cache's "turn_cost":
// the session model's rates and the recent call rhythm. The status line takes
// the live context size and the prompt-cache state from its own input and
// prices the next call with them; the band reads `tokopt status-bar`, which
// fills in the same figure from this block. Nothing here reads a transcript.

import (
	"encoding/json"
	"math"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const (
	ptQCallRingMax = 20
	// A call whose context is under half the previous one's, after a previous
	// context of at least this size, follows a compaction (or /clear).
	ptQCompactDropFrom = 100_000
	// The rhythm counts calls in this window before the last call.
	ptQRateWindowS = 30 * 60
)

// ptQTurnCall is one main-thread API call: unix seconds, context tokens
// (fresh + cache read + cache write) and output tokens, under the message id.
type ptQTurnCall struct {
	id            string
	ts, ctx, outp int64
}

type ptQCallRing []ptQTurnCall

// ptQNumOrZero is a JSON number as int64 (floats truncated), 0 otherwise.
func ptQNumOrZero(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int64(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f)
		}
	}
	return 0
}

// ptQCallRingOf reads the stored ring: [[id, ts, ctx, out], ...]. Anything
// else is an empty ring.
func ptQCallRingOf(v any) ptQCallRing {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var out ptQCallRing
	for _, e := range list {
		row, ok := e.([]any)
		if !ok || len(row) != 4 {
			continue
		}
		id, _ := row[0].(string)
		out = append(out, ptQTurnCall{id: id, ts: ptQNumOrZero(row[1]), ctx: ptQNumOrZero(row[2]), outp: ptQNumOrZero(row[3])})
	}
	if len(out) > ptQCallRingMax {
		out = out[len(out)-ptQCallRingMax:]
	}
	return out
}

func (r ptQCallRing) value() []any {
	out := make([]any, 0, len(r))
	for _, c := range r {
		out = append(out, []any{c.id, c.ts, c.ctx, c.outp})
	}
	return out
}

// ptQCallRingAdd adds one assistant usage record. The records of one reply
// share the message id: the last one replaces the entry (its output is the
// largest). Returns the ring and the post-compaction context.
func ptQCallRingAdd(_ *platform.Env, r ptQCallRing, postCompact int64, message pyx.Dict, timestamp any, ctx, outp int64) (ptQCallRing, int64) {
	if ctx <= 0 {
		return r, postCompact // a synthetic or empty reply
	}
	if m, _ := pyx.DictGetOr(message, "model", "").(string); m == "<synthetic>" {
		return r, postCompact
	}
	id, _ := pyx.DictGetOr(message, "id", "").(string)
	var ts int64
	if s, ok := timestamp.(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			ts = t.Unix()
		}
	}
	c := ptQTurnCall{id: id, ts: ts, ctx: ctx, outp: outp}
	if n := len(r); n > 0 && id != "" && r[n-1].id == id {
		if c.ts == 0 {
			c.ts = r[n-1].ts
		}
		r[n-1] = c
		return r, postCompact
	}
	if n := len(r); n > 0 && r[n-1].ctx >= ptQCompactDropFrom && ctx*2 < r[n-1].ctx {
		postCompact = ctx
	}
	r = append(r, c)
	if len(r) > ptQCallRingMax {
		r = append(ptQCallRing(nil), r[len(r)-ptQCallRingMax:]...)
	}
	return r, postCompact
}

// ptQTurnCost is the quality cache's "turn_cost" block, nil when the session
// has no priced model or no call yet.
func ptQTurnCost(e *platform.Env, model string, tel pyx.Dict) (out pyx.Dict) {
	defer func() {
		if r := recover(); r != nil {
			out = nil // a price table this port cannot read: no figure, never a wrong one
		}
	}()
	ring := ptQCallRingOf(pyx.DictGetOr(tel, "_calls", nil))
	if model == "" || len(ring) == 0 {
		return nil
	}
	tier := PricingTier(e)
	table := prices.ColLoadPrices(&store.ColEnv{Env: e})
	t := table[tier]
	if t == nil {
		t = table["anthropic"]
	}
	key, ok := prices.ColClaudePriceKey(model, t.Models)
	if !ok {
		return nil
	}
	card, ok := t.Models[key]
	if !ok {
		return nil
	}
	in := card["input"]
	rate := func(k string, def float64) float64 {
		if v, ok := card[k]; ok && v > 0 {
			return v
		}
		return def
	}
	last := ring[len(ring)-1]
	// The rhythm: calls per minute over the window before the last call.
	n, first := 0, last.ts
	var outSum int64
	for i := len(ring) - 1; i >= 0; i-- {
		c := ring[i]
		if c.ts <= 0 || last.ts-c.ts > ptQRateWindowS {
			break
		}
		n++
		first = c.ts
		outSum += c.outp
	}
	perMin := 0.0
	if n >= 3 && last.ts > first {
		perMin = float64(n-1) / (float64(last.ts-first) / 60)
	}
	avgOut := int64(0)
	if n > 0 {
		avgOut = outSum / int64(n)
	}
	return pyx.Dict{
		{K: "model", V: model},
		{K: "price_key", V: key},
		{K: "per_mtok", V: pyx.Dict{
			{K: "input", V: in},
			{K: "cache_read", V: rate("cache_read", in)},
			{K: "cache_write_5m", V: rate("cache_write", in*1.25)},
			{K: "cache_write_1h", V: rate("cache_write_1h", in*2)},
			{K: "output", V: rate("output", in*5)},
		}},
		{K: "calls_per_min", V: math.Round(perMin*100) / 100},
		{K: "last_call_ts", V: last.ts},
		{K: "last_ctx", V: last.ctx},
		{K: "avg_output", V: avgOut},
		{K: "post_compact_ctx", V: ptQNumOrZero(pyx.DictGetOr(tel, "post_compact_ctx", nil))},
	}
}
