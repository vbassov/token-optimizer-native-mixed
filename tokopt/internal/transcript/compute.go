package transcript

// Native ports of sessions.parse_session_turns and
// sessions._parse_session_jsonl, run over the turns/session projections.
//
// A job (ComputeJob) yields one line: a JSON header, a tab, then the result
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

const LargeBytes = 96 * 1024 * 1024 // transcript_stream.LARGE_BYTES

type PriceCard struct {
	Kind        string             `json:"kind"` // claude | flat | none | error
	Priced      bool               `json:"priced"`
	Rates       map[string]float64 `json:"rates"`
	LC          map[string]float64 `json:"lc"`
	LCThreshold float64            `json:"lc_threshold"`
}

type ComputeCtx struct {
	V      int                   `json:"v"`
	Models map[string]*PriceCard `json:"models"`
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

// WithModels is a copy of c with cards added for the models it lacks (card
// gives each one), prepared; c itself is left as it is, so a job still
// running on c reads a context nobody changes. c when nothing is missing.
func (c *ComputeCtx) WithModels(models []string, card func(model string) *PriceCard) *ComputeCtx {
	var nc *ComputeCtx
	for _, m := range models {
		if nc == nil {
			if _, ok := c.Models[m]; ok {
				continue
			}
			cp := *c // the skills and the time-zone table are never changed once built
			cp.Models = make(map[string]*PriceCard, len(c.Models)+len(models))
			for k, v := range c.Models {
				cp.Models[k] = v
			}
			nc = &cp
		}
		if _, ok := nc.Models[m]; !ok {
			nc.Models[m] = card(m)
		}
	}
	if nc == nil {
		return c
	}
	nc.Prepare()
	return nc
}

func (c *ComputeCtx) offsetAt(sec int64) (int64, bool) {
	if len(c.TZ) == 0 || sec < c.TZ[0][0] || sec >= c.TZMax {
		return 0, false
	}
	i := sort.Search(len(c.TZ), func(i int) bool { return c.TZ[i][0] > sec }) - 1
	return c.TZ[i][1], true
}

// resolveSkill is sessions._resolve_installed_skill.
func (c *ComputeCtx) ResolveSkill(name string) (string, bool) {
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
type JobState struct {
	Ctx     *ComputeCtx
	Missing map[string]bool
	deps    computeDeps   // what the result read from the context (result cache)
	Sm      pyx.SurMasker // lone surrogate escapes of the projection (json_surrogate.go)
}

var NoneCard = &PriceCard{Kind: "none"}

func (j *JobState) card(model string) *PriceCard {
	if m, ok := j.Ctx.Models[model]; ok {
		j.deps.noteCard(model)
		return m
	}
	j.Missing[model] = true
	return NoneCard // result is discarded when anything is missing
}

// localDay is ComputeCtx.localDay, recording the second for the result cache.
func (j *JobState) localDay(t pyx.DT) string {
	j.deps.noteSecond(pyx.DivideNearest(t.Us, 1_000_000))
	return j.Ctx.localDay(t)
}

// ---- pricing (pricing._get_model_cost, runtime._price_usage_parts) ----------

type Buckets struct{ Inp, Out, Cr, Cc, Cc1h, Cc5m int64 }

func (b Buckets) zero() bool {
	return b.Inp == 0 && b.Out == 0 && b.Cr == 0 && b.Cc == 0 && b.Cc1h == 0 && b.Cc5m == 0
}

func maxBuckets(a, b Buckets) Buckets {
	return Buckets{max(a.Inp, b.Inp), max(a.Out, b.Out), max(a.Cr, b.Cr),
		max(a.Cc, b.Cc), max(a.Cc1h, b.Cc1h), max(a.Cc5m, b.Cc5m)}
}

type part struct {
	model string
	b     Buckets
}

func Rate(rates map[string]float64, k string) float64 {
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

// ModelCost is _get_model_cost; split passes cache_create_1h/_5m (TTL tiers).
func ModelCost(m *PriceCard, b Buckets, perRequest, split bool) float64 {
	full := b.Inp + b.Cr + b.Cc
	switch m.Kind {
	case "none":
		return 0.0
	case "flat": // OpenAI / Gemini cards
		rates := m.Rates
		if m.LC != nil && float64(full) > m.LCThreshold {
			rates = m.LC
		}
		cw := rates["cache_write"] // rates.get("cache_write", 0)
		a := term(b.Inp, Rate(rates, "input"))
		a = float64(a + term(b.Out, Rate(rates, "output")))
		a = float64(a + term(b.Cr, Rate(rates, "cache_read")))
		return float64(a + term(b.Cc, cw))
	case "claude":
		rates := m.Rates
		if perRequest && m.LC != nil && float64(full) > m.LCThreshold {
			rates = m.LC
		}
		var ccw float64
		if split {
			// split_1h * rates.get("cache_write_1h", rates["cache_write"]) / 1e6
			//   + (split_5m + unsplit) * rates["cache_write"] / 1e6
			unsplit := max(0, b.Cc-b.Cc1h-b.Cc5m)
			cw := Rate(rates, "cache_write")
			cw1h, ok := rates["cache_write_1h"]
			if !ok {
				cw1h = cw
			}
			ccw = float64(term(b.Cc1h, cw1h) + term(b.Cc5m+unsplit, cw))
		} else {
			ccw = term(b.Cc, Rate(rates, "cache_write"))
		}
		a := term(b.Inp, Rate(rates, "input"))
		a = float64(a + term(b.Out, Rate(rates, "output")))
		a = float64(a + term(b.Cr, Rate(rates, "cache_read")))
		return float64(a + ccw)
	}
	pyx.Fb("price card " + m.Kind)
	return 0
}

// priceParts is _price_usage_parts as measure.py binds it: ttl_split defaults
// to True, so a part with a 1h/5m split prices its cache writes by tier.
func (j *JobState) priceParts(parts []part, perRequest bool) float64 {
	total := 0.0
	for _, p := range parts {
		split := p.b.Cc1h != 0 || p.b.Cc5m != 0
		total = float64(total + ModelCost(j.card(p.model), p.b, perRequest, split))
	}
	return total
}

// ---- usage helpers (runtime.py) ---------------------------------------------
//
// All take the decoded usage (or iteration) object; nil or a non-dict value
// behaves like Python's non-dict branches.

func usageBuckets(u pyx.Val) Buckets {
	if !pyx.IsObj(u) {
		return Buckets{}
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
	return Buckets{max(0, pyx.SafeInt(pyx.Get(u, "input_tokens"))), max(0, pyx.SafeInt(pyx.Get(u, "output_tokens"))),
		max(0, pyx.SafeInt(pyx.Get(u, "cache_read_input_tokens"))), max(0, cc), max(0, cc1h), max(0, cc5m)}
}

func (j *JobState) billedUsageParts(usage pyx.Val, model string) []part {
	agg := usageBuckets(usage)
	iters := pyx.Get(usage, "iterations")
	if !pyx.IsArr(iters) {
		return []part{{model, agg}}
	}
	var exSum, advSum Buckets
	var advisors []part
	add := func(s *Buckets, b Buckets) {
		s.Inp += b.Inp
		s.Out += b.Out
		s.Cr += b.Cr
		s.Cc += b.Cc
		s.Cc1h += b.Cc1h
		s.Cc5m += b.Cc5m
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
	if agg.Inp >= exSum.Inp+advSum.Inp && agg.Out >= exSum.Out+advSum.Out && agg.Cr >= exSum.Cr+advSum.Cr &&
		agg.Cc >= exSum.Cc+advSum.Cc && agg.Cc1h >= exSum.Cc1h+advSum.Cc1h && agg.Cc5m >= exSum.Cc5m+advSum.Cc5m {
		ex = Buckets{agg.Inp - advSum.Inp, agg.Out - advSum.Out, agg.Cr - advSum.Cr,
			agg.Cc - advSum.Cc, agg.Cc1h - advSum.Cc1h, agg.Cc5m - advSum.Cc5m}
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

type ComputeJob struct {
	idx            int
	Kind, Src      string
	Reason, Ws, We string
}

func Header(j ComputeJob, status string, extra pyx.Obj) []byte {
	o := pyx.Obj{{K: "i", V: pyx.JSONInt(int64(j.idx))}, {K: "status", V: pyx.JSONStr(status)}}
	return append(o, extra...).Encode()
}

func ComputeOne(ctx *ComputeCtx, j ComputeJob, p *fastjson.Parser) (line []byte) {
	profName := map[string]string{"turns": "turns", "session": "session", "product": "product"}[j.Kind]
	if profName == "" && j.Kind != "counted" {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("unknown kind")}})
	}
	st, err := os.Stat(j.Src)
	if err != nil {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("stat")}})
	}
	// transcript_product.scan reads every transcript itself, whatever its size.
	if j.Kind != "product" && st.Size() > LargeBytes {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("large transcript")}})
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	if b, ok := cachedResult(ctx, j, size, mtime); ok {
		h := Header(j, "ok", pyx.Obj{{K: "size", V: pyx.JSONInt(size)}, {K: "mtime_ns", V: pyx.JSONInt(mtime)}})
		return append(append(h, '\t'), b...)
	}
	if j.Kind == "counted" {
		return computeCountedJob(ctx, j, size, mtime, p)
	}
	data, changed, err := ProjectionOf(Profiles[profName], j.Src, size, mtime)
	if err != nil || changed {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("projection")}})
	}
	f := MemProjection(data)

	js := &JobState{Ctx: ctx, Missing: map[string]bool{}}
	var result []byte
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr(reason)}})
		}
	}()
	switch j.Kind {
	case "turns":
		result = ComputeTurns(js, ProjectionLines(f, p, &js.Sm))
	case "product":
		result = computeProduct(projectionRawLines(f, p, &js.Sm))
	default:
		result = ComputeSession(js, SessionProjectionLines(f, p, &js.Sm), j) // checks its own result
	}
	if j.Kind != "session" && js.Sm.LeakedBytes(result) {
		pyx.Fb("surrogate escape") // a lone surrogate in a name or id Python carries on
	}
	if len(js.Missing) > 0 {
		names := make([]string, 0, len(js.Missing))
		for m := range js.Missing {
			names = append(names, m)
		}
		sort.Strings(names)
		items := make([][]byte, len(names))
		for i, n := range names {
			items[i] = pyx.JSONStr(n)
		}
		return Header(j, "need_models", pyx.Obj{{K: "models", V: pyx.EncodeArr(items)}})
	}
	storeResult(ctx, j, &js.deps, size, mtime, result)
	h := Header(j, "ok", pyx.Obj{{K: "size", V: pyx.JSONInt(size)}, {K: "mtime_ns", V: pyx.JSONInt(mtime)}})
	return append(append(h, '\t'), result...)
}

// computeCountedJob runs the "counted" kind (counted.go) over the raw file:
// exactly the bytes the stat described, and only while it still has that
// size and mtime.
func computeCountedJob(ctx *ComputeCtx, j ComputeJob, size, mtime int64, p *fastjson.Parser) (line []byte) {
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr(reason)}})
		}
	}()
	f, err := os.Open(j.Src)
	if err != nil {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("open")}})
	}
	defer f.Close()
	result := ComputeCounted(io.LimitReader(f, size), j.Reason == "1", p)
	if st, err := os.Stat(j.Src); err != nil || st.Size() != size || st.ModTime().UnixNano() != mtime {
		return Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("changed")}})
	}
	storeResult(ctx, j, nil, size, mtime, result)
	h := Header(j, "ok", pyx.Obj{{K: "size", V: pyx.JSONInt(size)}, {K: "mtime_ns", V: pyx.JSONInt(mtime)}})
	return append(append(h, '\t'), result...)
}

// ProjectionLines yields each projection line as a decoded object. The value
// is only valid until the next line (the parser reuses its memory): copy
// anything kept (pyx.RawOrNullV). A line that is not a valid JSON object is a
// verbatim copy of something uncertain: Python must handle the whole file.
func ProjectionLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func(pyx.Val) bool) {
	return projectionValues(projectionRawLines(f, p, sm))
}

// SessionProjectionLines is ProjectionLines for the "session" kind:
// sessions._parse_session_jsonl skips a line json.loads rejects, so a line it
// surely rejects (a truncated write, garbage) is skipped here too.
func SessionProjectionLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func(pyx.Val) bool) {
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

// projectionRawLines is ProjectionLines that also yields the line bytes.
func projectionRawLines(f io.Reader, p *fastjson.Parser, sm *pyx.SurMasker) func(yield func([]byte, pyx.Val) bool) {
	return scanProjection(f, p, false, sm)
}

// scanProjection yields each line (lone surrogate escapes masked by sm) with
// its decoded value.
func scanProjection(f io.Reader, p *fastjson.Parser, skipNotJSON bool, sm *pyx.SurMasker) func(yield func([]byte, pyx.Val) bool) {
	return func(yield func([]byte, pyx.Val) bool) {
		// one yields b with its value; false stops the scan.
		one := func(b []byte) bool {
			if len(b) == 0 || (skipNotJSON && SurelyNotJSON(b)) {
				return true
			}
			b = pyx.CheckLine(sm, b)
			v, perr := p.ParseBytes(b)
			if perr != nil || v.Type() != fastjson.TypeObject {
				pyx.Fb("unparsed projection line")
			}
			return yield(b, v)
		}
		if m, ok := f.(*memProjection); ok {
			// Already in memory: the lines are sliced out of it, not copied
			// through a 1 MiB reader.
			for data := m.data; len(data) > 0; {
				b := data
				if i := bytes.IndexByte(data, '\n'); i >= 0 {
					b, data = data[:i+1], data[i+1:]
				} else {
					data = nil
				}
				if !one(b) {
					return
				}
			}
			return
		}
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
			if !one(b) {
				return
			}
			if err != nil {
				return
			}
		}
	}
}

// memProjection is a projection held in memory, read by scanProjection
// without a reader of its own. Its lines are yielded as slices of data:
// nothing may write to them.
type memProjection struct {
	*bytes.Reader
	data []byte
}

// MemProjection reads data as a projection.
func MemProjection(data []byte) io.Reader { return &memProjection{bytes.NewReader(data), data} }
