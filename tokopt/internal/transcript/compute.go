package main

// Native ports of sessions.parse_session_turns and
// sessions._parse_session_jsonl, run over the turns/session projections.
//
// A job (computeJob) yields one line: a JSON header, a tab, then the result
// JSON (or nothing). Header status is "ok", "fallback" (the file cannot be
// handled) or "need_models" (resolve these model strings and rerun).

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

const largeBytes = 96 * 1024 * 1024 // transcript_stream.LARGE_BYTES

type priceCard struct {
	Kind        string             `json:"kind"` // claude | flat | none | error
	Priced      bool               `json:"priced"`
	Rates       map[string]float64 `json:"rates"`
	LC          map[string]float64 `json:"lc"`
	LCThreshold float64            `json:"lc_threshold"`
}

type computeCtx struct {
	V      int                   `json:"v"`
	Models map[string]*priceCard `json:"models"`
	Skills struct {
		OK        bool              `json:"ok"`
		Names     []string          `json:"names"`
		NameToDir map[string]string `json:"name_to_dir"`
	} `json:"skills"`
	TZ    [][2]int64 `json:"tz"` // [first second, UTC offset seconds], ascending
	TZMax int64      `json:"tz_max"`

	installed map[string]bool
	cardHash  map[string]string // model -> digest of its card (compute_cache.go)
	keyBase   map[string][]byte // kind -> context parts in its cache key
}

func (c *computeCtx) offsetAt(sec int64) (int64, bool) {
	if len(c.TZ) == 0 || sec < c.TZ[0][0] || sec >= c.TZMax {
		return 0, false
	}
	i := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > sec }) - 1
	return c.TZ[i][1], true
}

// resolveSkill is sessions._resolve_installed_skill.
func (c *computeCtx) resolveSkill(name string) (string, bool) {
	if name == "" || !c.Skills.OK {
		return "", false
	}
	if c.installed[name] {
		return name, true
	}
	if d, ok := c.Skills.NameToDir[name]; ok {
		return d, true
	}
	if parent, child, found := strings.Cut(name, ":"); found {
		for _, cand := range []string{parent, child} {
			if c.installed[cand] {
				return cand, true
			}
			if d, ok := c.Skills.NameToDir[cand]; ok {
				return d, true
			}
		}
	}
	return "", false
}

// job state shared by the ports.
type jobState struct {
	ctx     *computeCtx
	missing map[string]bool
	deps    computeDeps   // what the result read from the context (result cache)
	sm      pyx.SurMasker // lone surrogate escapes of the projection (json_surrogate.go)
}

var noneCard = &priceCard{Kind: "none"}

func (j *jobState) card(model string) *priceCard {
	if m, ok := j.ctx.Models[model]; ok {
		j.deps.noteCard(model)
		return m
	}
	j.missing[model] = true
	return noneCard // result is discarded when anything is missing
}

// localDay is computeCtx.localDay, recording the second for the result cache.
func (j *jobState) localDay(t pyx.DT) string {
	j.deps.noteSecond(pyx.DivideNearest(t.Us, 1_000_000))
	return j.ctx.localDay(t)
}

// ---- pricing (pricing._get_model_cost, runtime._price_usage_parts) ----------

type buckets struct{ inp, out, cr, cc, cc1h, cc5m int64 }

func (b buckets) zero() bool {
	return b.inp == 0 && b.out == 0 && b.cr == 0 && b.cc == 0 && b.cc1h == 0 && b.cc5m == 0
}

func maxBuckets(a, b buckets) buckets {
	return buckets{max(a.inp, b.inp), max(a.out, b.out), max(a.cr, b.cr),
		max(a.cc, b.cc), max(a.cc1h, b.cc1h), max(a.cc5m, b.cc5m)}
}

type part struct {
	model string
	b     buckets
}

func rate(rates map[string]float64, k string) float64 {
	v, ok := rates[k]
	if !ok {
		pyx.Fb("rate card without " + k) // Python raises KeyError here
	}
	return v
}

// term is `tokens * rate / 1e6` with every step rounded (no fused ops).
func term(n int64, r float64) float64 {
	p := float64(float64(n) * r)
	return float64(p / 1e6)
}

// modelCost is _get_model_cost; split passes cache_create_1h/_5m (TTL tiers).
func modelCost(m *priceCard, b buckets, perRequest, split bool) float64 {
	full := b.inp + b.cr + b.cc
	switch m.Kind {
	case "none":
		return 0.0
	case "flat": // OpenAI / Gemini cards
		rates := m.Rates
		if m.LC != nil && float64(full) > m.LCThreshold {
			rates = m.LC
		}
		cw := rates["cache_write"] // rates.get("cache_write", 0)
		a := term(b.inp, rate(rates, "input"))
		a = float64(a + term(b.out, rate(rates, "output")))
		a = float64(a + term(b.cr, rate(rates, "cache_read")))
		return float64(a + term(b.cc, cw))
	case "claude":
		rates := m.Rates
		if perRequest && m.LC != nil && float64(full) > m.LCThreshold {
			rates = m.LC
		}
		var ccw float64
		if split {
			// split_1h * rates.get("cache_write_1h", rates["cache_write"]) / 1e6
			//   + (split_5m + unsplit) * rates["cache_write"] / 1e6
			unsplit := max(0, b.cc-b.cc1h-b.cc5m)
			cw := rate(rates, "cache_write")
			cw1h, ok := rates["cache_write_1h"]
			if !ok {
				cw1h = cw
			}
			ccw = float64(term(b.cc1h, cw1h) + term(b.cc5m+unsplit, cw))
		} else {
			ccw = term(b.cc, rate(rates, "cache_write"))
		}
		a := term(b.inp, rate(rates, "input"))
		a = float64(a + term(b.out, rate(rates, "output")))
		a = float64(a + term(b.cr, rate(rates, "cache_read")))
		return float64(a + ccw)
	}
	pyx.Fb("price card " + m.Kind)
	return 0
}

// priceParts is _price_usage_parts as measure.py binds it: ttl_split defaults
// to True, so a part with a 1h/5m split prices its cache writes by tier.
func (j *jobState) priceParts(parts []part, perRequest bool) float64 {
	total := 0.0
	for _, p := range parts {
		split := p.b.cc1h != 0 || p.b.cc5m != 0
		total = float64(total + modelCost(j.card(p.model), p.b, perRequest, split))
	}
	return total
}

// ---- usage helpers (runtime.py) ---------------------------------------------
//
// All take the decoded usage (or iteration) object; nil or a non-dict value
// behaves like Python's non-dict branches.

func usageBuckets(u pyx.Val) buckets {
	if !pyx.IsObj(u) {
		return buckets{}
	}
	var nested pyx.Val
	if cc := pyx.Get(u, "cache_creation"); pyx.IsObj(cc) {
		nested = cc
	}
	cc1h := pyx.SafeInt(pyx.OrVal(pyx.Get(nested, "ephemeral_1h_input_tokens"), pyx.Get(u, "ephemeral_1h_input_tokens")))
	cc5m := pyx.SafeInt(pyx.OrVal(pyx.Get(nested, "ephemeral_5m_input_tokens"), pyx.Get(u, "ephemeral_5m_input_tokens")))
	cc := pyx.SafeInt(pyx.Get(u, "cache_creation_input_tokens"))
	if cc == 0 {
		cc = cc1h + cc5m
	}
	return buckets{max(0, pyx.SafeInt(pyx.Get(u, "input_tokens"))), max(0, pyx.SafeInt(pyx.Get(u, "output_tokens"))),
		max(0, pyx.SafeInt(pyx.Get(u, "cache_read_input_tokens"))), max(0, cc), max(0, cc1h), max(0, cc5m)}
}

func (j *jobState) billedUsageParts(usage pyx.Val, model string) []part {
	agg := usageBuckets(usage)
	iters := pyx.Get(usage, "iterations")
	if !pyx.IsArr(iters) {
		return []part{{model, agg}}
	}
	var exSum, advSum buckets
	var advisors []part
	add := func(s *buckets, b buckets) {
		s.inp += b.inp
		s.out += b.out
		s.cr += b.cr
		s.cc += b.cc
		s.cc1h += b.cc1h
		s.cc5m += b.cc5m
	}
	for _, it := range pyx.Items(iters) {
		if !pyx.IsObj(it) {
			continue
		}
		switch typ := pyx.Get(it, "type"); {
		case pyx.StrEq(typ, "message"):
			add(&exSum, usageBuckets(it))
		case pyx.StrEq(typ, "advisor_message"):
			b := usageBuckets(it)
			if b.zero() {
				continue
			}
			adv := model
			if am := pyx.Get(it, "model"); pyx.IsStr(am) {
				if s := pyx.StrVal(am); s != "" && j.card(s).Priced {
					adv = s
				}
			}
			advisors = append(advisors, part{adv, b})
			add(&advSum, b)
		}
	}
	if len(advisors) == 0 {
		return []part{{model, agg}}
	}
	ex := agg
	if agg.inp >= exSum.inp+advSum.inp && agg.out >= exSum.out+advSum.out && agg.cr >= exSum.cr+advSum.cr &&
		agg.cc >= exSum.cc+advSum.cc && agg.cc1h >= exSum.cc1h+advSum.cc1h && agg.cc5m >= exSum.cc5m+advSum.cc5m {
		ex = buckets{agg.inp - advSum.inp, agg.out - advSum.out, agg.cr - advSum.cr,
			agg.cc - advSum.cc, agg.cc1h - advSum.cc1h, agg.cc5m - advSum.cc5m}
	}
	return append([]part{{model, ex}}, advisors...)
}

func contextTokenCount(u pyx.Val) int64 {
	if !pyx.IsObj(u) {
		return 0
	}
	creation := pyx.SafeInt(pyx.Get(u, "cache_creation_input_tokens"))
	if creation == 0 {
		var nested pyx.Val
		if cc := pyx.Get(u, "cache_creation"); pyx.IsObj(cc) {
			nested = cc
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			creation += pyx.SafeInt(pyx.OrVal(pyx.Get(nested, k), pyx.Get(u, k)))
		}
	}
	return pyx.SafeInt(pyx.Get(u, "input_tokens")) + pyx.SafeInt(pyx.Get(u, "cache_read_input_tokens")) + creation
}

func validContextUsage(u pyx.Val) bool {
	var values []pyx.Val
	for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v := pyx.Get(u, k); v != nil {
			values = append(values, v)
		}
	}
	if pyx.SafeInt(pyx.Get(u, "cache_creation_input_tokens")) == 0 {
		nested := pyx.Get(u, "cache_creation") // usage.get("cache_creation", {})
		if nested != nil && !pyx.IsObj(nested) {
			return false
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			nv := pyx.Get(nested, k)
			if nv != nil {
				values = append(values, nv)
			}
			if v := pyx.Get(u, k); v != nil && !pyx.Truthy(nv) {
				values = append(values, v)
			}
		}
	}
	for _, v := range values {
		if !pyx.FloatValid(v) {
			return false
		}
	}
	return true
}

// executorUsage is _context_usage (last=true) / _resume_usage (last=false):
// returns the chosen iteration, or nil when the aggregate usage is used.
func executorUsage(usage pyx.Val, last bool) pyx.Val {
	its := pyx.Items(pyx.Get(usage, "iterations"))
	for n := range its {
		it := its[n]
		if last {
			it = its[len(its)-1-n]
		}
		if pyx.IsObj(it) && pyx.StrEq(pyx.Get(it, "type"), "message") {
			if validContextUsage(it) && contextTokenCount(it) > 0 {
				return it
			}
			return nil
		}
	}
	return nil
}

// recordModel is sessions._record_model.
func recordModel(msg pyx.Val) string {
	if v := pyx.Get(msg, "model"); pyx.IsStr(v) {
		if s := pyx.StrVal(v); s != "" {
			return s
		}
	}
	return "unknown"
}

// usageRequestKey is sessions._usage_request_key ("" means None).
func usageRequestKey(rec, msg pyx.Val) string {
	if v := pyx.Get(rec, "requestId"); pyx.Truthy(v) {
		return pyx.StrKey(v)
	}
	if v := pyx.Get(msg, "id"); pyx.Truthy(v) {
		return pyx.StrKey(v)
	}
	return ""
}

// ---- driver -----------------------------------------------------------------

type computeJob struct {
	idx            int
	kind, src      string
	reason, ws, we string
}

func header(j computeJob, status string, extra pyx.Obj) []byte {
	o := pyx.Obj{{K: "i", V: pyx.JsonInt(int64(j.idx))}, {K: "status", V: pyx.JsonStr(status)}}
	return append(o, extra...).Encode()
}

func computeOne(ctx *computeCtx, j computeJob, p *fastjson.Parser) (line []byte) {
	profName := map[string]string{"turns": "turns", "session": "session", "product": "product"}[j.kind]
	if profName == "" && j.kind != "counted" {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("unknown kind")}})
	}
	st, err := os.Stat(j.src)
	if err != nil {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("stat")}})
	}
	// transcript_product.scan reads every transcript itself, whatever its size.
	if j.kind != "product" && st.Size() > largeBytes {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("large transcript")}})
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	if b, ok := cachedResult(ctx, j, size, mtime); ok {
		h := header(j, "ok", pyx.Obj{{K: "size", V: pyx.JsonInt(size)}, {K: "mtime_ns", V: pyx.JsonInt(mtime)}})
		return append(append(h, '\t'), b...)
	}
	if j.kind == "counted" {
		return computeCountedJob(ctx, j, size, mtime, p)
	}
	data, changed, err := projectionOf(profiles[profName], j.src, size, mtime)
	if err != nil || changed {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("projection")}})
	}
	f := bytes.NewReader(data)

	js := &jobState{ctx: ctx, missing: map[string]bool{}}
	var result []byte
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr(reason)}})
		}
	}()
	switch j.kind {
	case "turns":
		result = computeTurns(js, projectionLines(f, p, &js.sm))
	case "product":
		result = computeProduct(projectionRawLines(f, p, &js.sm))
	default:
		result = computeSession(js, sessionProjectionLines(f, p, &js.sm), j) // checks its own result
	}
	if j.kind != "session" && js.sm.LeakedBytes(result) {
		pyx.Fb("surrogate escape") // a lone surrogate in a name or id Python carries on
	}
	if len(js.missing) > 0 {
		names := make([]string, 0, len(js.missing))
		for m := range js.missing {
			names = append(names, m)
		}
		sort.Strings(names)
		items := make([][]byte, len(names))
		for i, n := range names {
			items[i] = pyx.JsonStr(n)
		}
		return header(j, "need_models", pyx.Obj{{K: "models", V: pyx.EncodeArr(items)}})
	}
	storeResult(ctx, j, &js.deps, size, mtime, result)
	h := header(j, "ok", pyx.Obj{{K: "size", V: pyx.JsonInt(size)}, {K: "mtime_ns", V: pyx.JsonInt(mtime)}})
	return append(append(h, '\t'), result...)
}

// computeCountedJob runs the "counted" kind (counted.go) over the raw file:
// exactly the bytes the stat described, and only while it still has that
// size and mtime.
func computeCountedJob(ctx *computeCtx, j computeJob, size, mtime int64, p *fastjson.Parser) (line []byte) {
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr(reason)}})
		}
	}()
	f, err := os.Open(j.src)
	if err != nil {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("open")}})
	}
	defer f.Close()
	result := computeCounted(io.LimitReader(f, size), j.reason == "1", p)
	if st, err := os.Stat(j.src); err != nil || st.Size() != size || st.ModTime().UnixNano() != mtime {
		return header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("changed")}})
	}
	storeResult(ctx, j, nil, size, mtime, result)
	h := header(j, "ok", pyx.Obj{{K: "size", V: pyx.JsonInt(size)}, {K: "mtime_ns", V: pyx.JsonInt(mtime)}})
	return append(append(h, '\t'), result...)
}

// projectionLines yields each projection line as a decoded object. The value
// is only valid until the next line (the parser reuses its memory): copy
// anything kept (pyx.RawOrNullV). A line that is not a valid JSON object is a
// verbatim copy of something uncertain: Python must handle the whole file.
func projectionLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func(pyx.Val) bool) {
	return projectionValues(projectionRawLines(f, p, sm))
}

// sessionProjectionLines is projectionLines for the "session" kind:
// sessions._parse_session_jsonl skips a line json.loads rejects, so a line it
// surely rejects (a truncated write, garbage) is skipped here too.
func sessionProjectionLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func(pyx.Val) bool) {
	return projectionValues(scanProjection(f, p, true, sm))
}

func projectionValues(lines func(yield func([]byte, pyx.Val) bool)) func(yield func(pyx.Val) bool) {
	return func(yield func(pyx.Val) bool) {
		for _, v := range lines {
			if !yield(v) {
				return
			}
		}
	}
}

// projectionRawLines is projectionLines that also yields the line bytes.
func projectionRawLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func([]byte, pyx.Val) bool) {
	return scanProjection(f, p, false, sm)
}

// scanProjection yields each line (lone surrogate escapes masked by sm) with
// its decoded value.
func scanProjection(f io.Reader, p *fastjson.Parser, skipNotJSON bool, sm *pyx.SurMasker) func(yield func([]byte, pyx.Val) bool) {
	return func(yield func([]byte, pyx.Val) bool) {
		r := bufio.NewReaderSize(f, 1<<20)
		for {
			b, err := r.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				big := append([]byte(nil), b...)
				for err == bufio.ErrBufferFull {
					b, err = r.ReadSlice('\n')
					big = append(big, b...)
				}
				b = big
			}
			if len(b) > 0 && !(skipNotJSON && surelyNotJSON(b)) {
				b = pyx.CheckLine(sm, b)
				v, perr := p.ParseBytes(b)
				if perr != nil || v.Type() != fastjson.TypeObject {
					pyx.Fb("unparsed projection line")
				}
				if !yield(b, v) {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
}
