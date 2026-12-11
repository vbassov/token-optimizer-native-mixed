package collect

// col_tail_verbosity.go: output_reread.verbosity_study and the helpers it
// calls (output_reread.py:39-504: _dt, _is_user_prompt, walk_requests,
// cached_walk, post_window, legacy_line_window, score_rereads,
// boundary_changes, match_controls, cluster_interval, _fields), plus
// random.Random(seed).choice (MT19937, CPython's seeding and _randbelow) for
// the resampled interval. refresh_study (col_tail_study.go) writes the result.
//
// An exception refresh_study swallows (StudyDeadline, a TypeError on odd
// stored data, a sqlite3.Error, an OSError while reading) is colStudyAbort:
// no study is written and collect goes on. What this port cannot reproduce
// hands off (store.ColFail / pyx.PtQFail) as everywhere else.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type colStudyAbort struct{}

func colVSAbort() { panic(colStudyAbort{}) }

const (
	colVSLineBytes      = 16 * 1024 * 1024 // transcript_stream.LINE_BYTES
	colVSMinControls    = 30               // MIN_CONTROL_SAMPLES
	colVSResamples      = 1000
	colVSNearest        = 5
	colVSBoundaryMinPre = 10
)

type colVSOut struct {
	key            string
	seen, produced int64
	dt             int64 // naive, microseconds
	hasDT          bool
}

type colVSTurn struct {
	dt       int64
	model    string
	hasModel bool // False: None
	prompt   int64
	key      string
	hasKey   bool
}

type colVSLine struct {
	key string
	out int64
}

// colVSWalk is the dict walk_requests returns.
type colVSWalk struct {
	outputs  []colVSOut
	turns    []colVSTurn
	compacts []int64
	prompts  [][2]int64
	lines    []colVSLine
}

// ---- walk_requests -----------------------------------------------------------------

// colVSDT is output_reread._dt(raw): ok=false is None.
func colVSDT(raw any) (int64, bool) { return ColFVStrptime(raw) }

// colVSIsUserPrompt is _is_user_prompt(entry).
func colVSIsUserPrompt(entry pyx.JsonObj) bool {
	if store.ColTruthy(ColGet(entry, "isSidechain")) || store.ColTruthy(ColGet(entry, "isMeta")) {
		return false
	}
	msg, _ := ColGet(entry, "message").(pyx.JsonObj)
	var content any
	if msg != nil {
		content = ColGet(msg, "content")
	}
	switch c := content.(type) {
	case string:
		text := pyx.StripSpaceLeft(c)
		return text != "" && !strings.HasPrefix(text, "<command-") && !strings.HasPrefix(text, "<local-command")
	case []any:
		hasText, hasResult := false, false
		for _, b := range c {
			bo, ok := b.(pyx.JsonObj)
			if !ok {
				continue
			}
			switch t := ColGet(bo, "type").(type) {
			case pyx.JsonObj, []any:
				colVSAbort() // an unhashable "type": TypeError
			case string:
				hasText = hasText || t == "text"
				hasResult = hasResult || t == "tool_result"
			}
		}
		return hasText && !hasResult
	}
	return false
}

// colVSRequestKey is sessions._usage_request_key(record, msg) for a dict msg.
func colVSRequestKey(rec, msg pyx.JsonObj) (string, bool) {
	if v := ColGet(rec, "requestId"); store.ColTruthy(v) {
		return pyx.PtQStr(v), true
	}
	if v := ColGet(msg, "id"); store.ColTruthy(v) {
		return pyx.PtQStr(v), true
	}
	return "", false
}

// colVSWalkRequests is walk_requests(path).
func colVSWalkRequests(path string) *colVSWalk {
	w := &colVSWalk{}
	st, err := os.Stat(path)
	if err != nil {
		return w
	}
	var f io.ReadCloser
	if st.Size() > transcript.LargeBytes {
		f, err = quality.ColTSOpenIndexed(path) // open_transcript reads the transcript index
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return w
	}
	defer f.Close()
	byKey := map[string]int{}
	turnAt := map[string]int{}
	var seenLines, lastPrompt int64
	var sm pyx.SurMasker
	br := bufio.NewReaderSize(f, 1<<20)
	for {
		raw, rerr := br.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			colVSAbort() // OSError while reading
		}
		if len(raw) == 0 {
			break
		}
		if len(raw) <= colVSLineBytes {
			colVSWalkLine(w, pyx.CmDecodeUTF8Replace(raw), byKey, turnAt, &seenLines, &lastPrompt, &sm)
		}
		if rerr == io.EOF {
			break
		}
	}
	sort.SliceStable(w.turns, func(i, j int) bool { return w.turns[i].dt < w.turns[j].dt })
	sort.Slice(w.compacts, func(i, j int) bool { return w.compacts[i] < w.compacts[j] })
	return w
}

// colVSWalkLine reads one line; a lone surrogate is a stand-in (sm). The walk
// keeps request keys and models (and caches them as JSON): a stand-in there
// hands off.
func colVSWalkLine(w *colVSWalk, line string, byKey, turnAt map[string]int, seenLines, lastPrompt *int64, sm *pyx.SurMasker) {
	if !strings.Contains(line, `"assistant"`) && !strings.Contains(line, `"user"`) && !strings.Contains(line, "compact_boundary") {
		return
	}
	v, err := sm.Loads(line)
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			store.ColFail("verbosity_walk_json")
		}
		return
	}
	entry, ok := v.(pyx.JsonObj)
	if !ok {
		return
	}
	kind := ColGet(entry, "type")
	if ledger.ColCtdJSONEqStr(kind, "system") && ledger.ColCtdJSONEqStr(ColGet(entry, "subtype"), "compact_boundary") {
		if when, ok := colVSDT(ColGet(entry, "timestamp")); ok {
			w.compacts = append(w.compacts, when)
		}
		return
	}
	if ledger.ColCtdJSONEqStr(kind, "user") {
		if colVSIsUserPrompt(entry) {
			w.prompts = append(w.prompts, [2]int64{int64(len(w.outputs)), *lastPrompt})
		}
		return
	}
	if !ledger.ColCtdJSONEqStr(kind, "assistant") {
		return
	}
	msg, ok := ColGet(entry, "message").(pyx.JsonObj)
	if !ok {
		return
	}
	usage, ok := ColGet(msg, "usage").(pyx.JsonObj)
	if !ok {
		return
	}
	key, hasKey := colVSRequestKey(entry, msg)
	if sm.Leaked(key) || sm.LeakedValue(ColGet(msg, "model")) {
		store.ColFail("verbosity_walk_lone_surrogate")
	}
	produced := pyx.PtQSafeInt(pyx.PtQGet(usage, "output_tokens", int64(0)))
	if produced > 0 {
		okey := key
		if !hasKey {
			okey = "__noreq__" + strconv.Itoa(len(w.outputs))
		}
		if slot, seen := byKey[okey]; !seen {
			byKey[okey] = len(w.outputs)
			dt, has := colVSDT(ColGet(entry, "timestamp"))
			w.outputs = append(w.outputs, colVSOut{okey, *seenLines, produced, dt, has})
		} else if produced > w.outputs[slot].produced {
			w.outputs[slot].produced = produced
		}
		w.lines = append(w.lines, colVSLine{okey, produced})
		*seenLines++
	}
	when, ok := colVSDT(ColGet(entry, "timestamp"))
	if store.ColTruthy(ColGet(entry, "isSidechain")) || !ok {
		return
	}
	prompt := quality.PtQContextTokenCount(usage)
	model, hasModel := ColGet(msg, "model").(string)
	if idx, seen := turnAt[key]; hasKey && seen {
		old := w.turns[idx]
		if !old.hasModel || old.model == "" {
			old.model, old.hasModel = model, hasModel
		}
		if prompt > old.prompt {
			old.prompt = prompt
		}
		w.turns[idx] = old
	} else {
		if hasKey {
			turnAt[key] = len(w.turns)
		}
		w.turns = append(w.turns, colVSTurn{when, model, hasModel, prompt, key, hasKey})
	}
	*lastPrompt = max(prompt, 0)
}

// ---- cached_walk ----------------------------------------------------------------------

// colVSCachedWalk is cached_walk(path, cache_dir).
func colVSCachedWalk(path, cacheDir string) *colVSWalk {
	st, err := os.Stat(path)
	if err != nil {
		return colVSWalkRequests(path) // except OSError
	}
	dev, ino, ok := quality.ColTSStatIdentity(path)
	if !ok {
		return colVSWalkRequests(path)
	}
	real, ok := platform.ResolveExisting(path)
	if !ok {
		if real, ok = colVSResolveAbs(path); !ok {
			return colVSWalkRequests(path) // no cache name: the same walk, uncached
		}
	}
	identity := []string{dev, ino, strconv.FormatInt(st.Size(), 10), strconv.FormatInt(st.ModTime().UnixNano(), 10)}
	sum := sha256.Sum256([]byte(real))
	target := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".json")
	if w, ok := colVSLoadCache(target, identity); ok && !ledger.ColTSNeedsResume(path) {
		return w
	}
	w := colVSWalkRequests(path)
	after, err := os.Stat(path)
	if err != nil {
		return colVSWalkRequests(path)
	}
	dev2, ino2, ok := quality.ColTSStatIdentity(path)
	if !ok {
		return colVSWalkRequests(path)
	}
	if dev2 == dev && ino2 == ino && after.Size() == st.Size() && after.ModTime().UnixNano() == st.ModTime().UnixNano() &&
		!ledger.ColTSNeedsResume(path) {
		colVSSaveCache(cacheDir, target, identity, w)
	}
	return w
}

// colVSResolveAbs is Path(p).resolve() for a relative path (made absolute first).
func colVSResolveAbs(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	return platform.ResolveExisting(abs)
}

func colVSSaveCache(cacheDir, target string, identity []string, w *colVSWalk) {
	if os.MkdirAll(cacheDir, 0o777) != nil {
		return
	}
	outputs := make([]any, len(w.outputs))
	for i, o := range w.outputs {
		var dt any
		if o.hasDT {
			dt = ledger.ColCtdISO(o.dt)
		}
		outputs[i] = []any{o.key, o.seen, o.produced, dt}
	}
	turns := make([]any, len(w.turns))
	for i, t := range w.turns {
		var model, key any
		if t.hasModel {
			model = t.model
		}
		if t.hasKey {
			key = t.key
		}
		turns[i] = []any{ledger.ColCtdISO(t.dt), model, t.prompt, key}
	}
	compacts := make([]any, len(w.compacts))
	for i, c := range w.compacts {
		compacts[i] = ledger.ColCtdISO(c)
	}
	prompts := make([]any, len(w.prompts))
	for i, p := range w.prompts {
		prompts[i] = []any{p[0], p[1]}
	}
	lines := make([]any, len(w.lines))
	for i, l := range w.lines {
		lines[i] = []any{l.key, l.out}
	}
	ident := make([]any, len(identity))
	for i, s := range identity {
		ident[i] = pyx.JsonRaw(s)
	}
	text := pyx.JsonDumps(pyx.JsonObj{{K: "version", V: int64(1)}, {K: "identity", V: ident}, {K: "walk", V: pyx.JsonObj{{K: "outputs", V: outputs},
		{K: "turns", V: turns}, {K: "compacts", V: compacts}, {K: "prompts", V: prompts}, {K: "lines", V: lines}}}}, true, false)
	_ = platform.WriteStringAtomic(target, text, 0o600)
}

// colVSLoadCache reads a cache file in the layout colVSSaveCache writes; any
// other content is a miss (the walk is recomputed, which gives the same walk).
func colVSLoadCache(target string, identity []string) (*colVSWalk, bool) {
	raw, err := os.ReadFile(target)
	if err != nil || !utf8.Valid(raw) {
		return nil, false
	}
	v, err := pyx.JsonLoads(string(raw))
	saved, ok := v.(pyx.JsonObj)
	if err != nil || !ok || !ledger.ColCtdJSONEqInt(ColGet(saved, "version"), 1) {
		return nil, false
	}
	ident, ok := ColGet(saved, "identity").([]any)
	if !ok || len(ident) != len(identity) {
		return nil, false
	}
	for i, x := range ident {
		n, ok := x.(json.Number)
		if !ok || string(n) != identity[i] {
			return nil, false
		}
	}
	wo, ok := ColGet(saved, "walk").(pyx.JsonObj)
	if !ok {
		return nil, false
	}
	list := func(k string) ([]any, bool) { l, ok := ColGet(wo, k).([]any); return l, ok }
	intOf := func(x any) (int64, bool) {
		n, ok := x.(json.Number)
		if !ok || !pyx.NumberIsInt(n) {
			return 0, false
		}
		i, err := strconv.ParseInt(string(n), 10, 64)
		return i, err == nil
	}
	isoOf := func(x any) (int64, bool) {
		s, ok := x.(string)
		if !ok {
			return 0, false
		}
		d, ok := ledger.ColTailISO(s)
		return d.WallUS, ok && !d.Aware
	}
	w := &colVSWalk{}
	outs, ok1 := list("outputs")
	turns, ok2 := list("turns")
	comps, ok3 := list("compacts")
	proms, ok4 := list("prompts")
	lines, ok5 := list("lines")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, false
	}
	for _, x := range outs {
		r, ok := x.([]any)
		if !ok || len(r) != 4 {
			return nil, false
		}
		key, ok1 := r[0].(string)
		seen, ok2 := intOf(r[1])
		prod, ok3 := intOf(r[2])
		o := colVSOut{key: key, seen: seen, produced: prod}
		if r[3] != nil {
			o.dt, o.hasDT = isoOf(r[3])
			if !o.hasDT {
				return nil, false
			}
		}
		if !ok1 || !ok2 || !ok3 {
			return nil, false
		}
		w.outputs = append(w.outputs, o)
	}
	for _, x := range turns {
		r, ok := x.([]any)
		if !ok || len(r) != 4 {
			return nil, false
		}
		dt, ok1 := isoOf(r[0])
		prompt, ok2 := intOf(r[2])
		t := colVSTurn{dt: dt, prompt: prompt}
		if r[1] != nil {
			if t.model, t.hasModel = r[1].(string); !t.hasModel {
				return nil, false
			}
		}
		if r[3] != nil {
			if t.key, t.hasKey = r[3].(string); !t.hasKey {
				return nil, false
			}
		}
		if !ok1 || !ok2 {
			return nil, false
		}
		w.turns = append(w.turns, t)
	}
	for _, x := range comps {
		c, ok := isoOf(x)
		if !ok {
			return nil, false
		}
		w.compacts = append(w.compacts, c)
	}
	for _, x := range proms {
		r, ok := x.([]any)
		if !ok || len(r) != 2 {
			return nil, false
		}
		a, ok1 := intOf(r[0])
		b, ok2 := intOf(r[1])
		if !ok1 || !ok2 {
			return nil, false
		}
		w.prompts = append(w.prompts, [2]int64{a, b})
	}
	for _, x := range lines {
		r, ok := x.([]any)
		if !ok || len(r) != 2 {
			return nil, false
		}
		k, ok1 := r[0].(string)
		o, ok2 := intOf(r[1])
		if !ok1 || !ok2 {
			return nil, false
		}
		w.lines = append(w.lines, colVSLine{k, o})
	}
	return w, true
}

// ---- scoring --------------------------------------------------------------------------

// colVSCard is _counted_exact_card(model, tier_data, prompt) (nil = None / {}).
func colVSCard(tables dbcore.UpsPriceTables, model string, hasModel bool, prompt int64) map[string]float64 {
	if !hasModel || model == "" {
		return nil
	}
	p := prompt
	return dbcore.UpsExactCard(model, tables, &p)
}

// colVSScore is score_rereads(walk, post_rows, reductions, rate_for_turn).
func colVSScore(w *colVSWalk, rows []colVSOut, reductions []pyx.Num, tables dbcore.UpsPriceTables) (tokens pyx.Num, usd float64, unpriced pyx.Num, unmapped int64) {
	n := len(w.turns)
	indexOf := map[string]int{}
	for i, t := range w.turns {
		if t.hasKey {
			indexOf[t.key] = i
		}
	}
	diff := make([]pyx.Num, n+1)
	for i := range diff {
		diff[i] = pyx.I(0)
	}
	for i := 0; i < len(rows) && i < len(reductions); i++ {
		at, ok := indexOf[rows[i].key]
		if !ok {
			unmapped++
			continue
		}
		nxt := sort.Search(len(w.compacts), func(j int) bool { return w.compacts[j] > w.turns[at].dt })
		end := n
		if nxt < len(w.compacts) {
			boundary := w.compacts[nxt]
			end = sort.Search(n, func(j int) bool { return w.turns[j].dt >= boundary })
		}
		if end > at+1 {
			diff[at+1] = pyx.AddN(diff[at+1], reductions[i])
			diff[end] = pyx.SubN(diff[end], reductions[i])
		}
	}
	carried, tokens, unpriced := pyx.I(0), pyx.I(0), pyx.I(0)
	for i, t := range w.turns {
		carried = pyx.AddN(carried, diff[i])
		if !carried.Truthy() {
			continue
		}
		tokens = pyx.AddN(tokens, carried)
		rate, has := colVSCard(tables, t.model, t.hasModel, t.prompt)["cache_read"]
		if has && !math.IsInf(rate, 0) && !math.IsNaN(rate) && rate >= 0 {
			usd += float64(carried.Float()*rate) / 1e6
		} else {
			unpriced = pyx.AddN(unpriced, pyx.AbsN(carried))
		}
	}
	return tokens, usd, unpriced, unmapped
}

// colVSBoundary is one (pre_count, post_count, pre_mean, change_per_request, context_tokens).
type colVSBoundary struct {
	pre, post, preMean int64
	change             float64
	context            int64
}

// colVSBoundaryChanges is boundary_changes(walk, min_pre=10).
func colVSBoundaryChanges(w *colVSWalk) []colVSBoundary {
	prefix := make([]int64, 1, len(w.outputs)+1)
	for _, o := range w.outputs {
		prefix = append(prefix, prefix[len(prefix)-1]+o.produced)
	}
	var out []colVSBoundary
	for i, p := range w.prompts {
		pre, context := p[0], p[1]
		nxt := int64(len(w.outputs))
		if i+1 < len(w.prompts) {
			nxt = w.prompts[i+1][0]
		}
		post := nxt - pre
		if pre < colVSBoundaryMinPre || post <= 0 {
			continue
		}
		preMean := pyx.Round0(pyx.DivN(pyx.I(prefix[pre]), pyx.I(pre)))
		postMean := pyx.DivN(pyx.I(prefix[nxt]-prefix[pre]), pyx.I(post))
		out = append(out, colVSBoundary{pre, post, preMean, pyx.SubN(pyx.I(preMean), postMean).Float(), context})
	}
	return out
}

// colVSMatch is match_controls(treated, controls, k=5): nil entries are None.
func colVSMatch(treated []colVSBoundary, controls []colVSBoundary) []*float64 {
	point := func(r colVSBoundary) [4]float64 {
		var p [4]float64
		for i, v := range []int64{r.pre, r.post, r.preMean, r.context} {
			p[i] = math.Log1p(max(0.0, float64(v)))
		}
		return p
	}
	pts := make([][4]float64, len(controls))
	for i, c := range controls {
		pts[i] = point(c)
	}
	out := make([]*float64, len(treated))
	for t, row := range treated {
		if len(pts) == 0 {
			continue
		}
		here := point(row)
		type cand struct {
			d float64
			i int
		}
		dist := make([]cand, len(pts))
		for i, p := range pts {
			items := make([]pyx.Num, 4)
			for j := range 4 {
				d := float64(here[j] - p[j])
				items[j] = pyx.Fl(float64(d * d))
			}
			dist[i] = cand{pyx.SumN(items...).Float(), i}
		}
		sort.Slice(dist, func(a, b int) bool {
			if dist[a].d != dist[b].d {
				return dist[a].d < dist[b].d
			}
			return dist[a].i < dist[b].i
		})
		k := min(colVSNearest, len(dist))
		items := make([]pyx.Num, k)
		for j := 0; j < k; j++ {
			items[j] = pyx.Fl(controls[dist[j].i].change)
		}
		m := pyx.DivN(pyx.SumN(items...), pyx.I(int64(k))).Float()
		out[t] = &m
	}
	return out
}

// ---- random.Random(seed).choice --------------------------------------------------------

type colMT struct {
	mt  [624]uint32
	idx int
}

// colNewMT is random.Random(seed) for a small non-negative int seed.
func colNewMT(seed uint32) *colMT {
	r := &colMT{}
	r.mt[0] = 19650218
	for i := 1; i < 624; i++ {
		r.mt[i] = 1812433253*(r.mt[i-1]^(r.mt[i-1]>>30)) + uint32(i)
	}
	key := []uint32{seed}
	i, j := 1, 0
	for k := max(624, len(key)); k > 0; k-- {
		r.mt[i] = (r.mt[i] ^ ((r.mt[i-1] ^ (r.mt[i-1] >> 30)) * 1664525)) + key[j] + uint32(j)
		i++
		j++
		if i >= 624 {
			r.mt[0] = r.mt[623]
			i = 1
		}
		if j >= len(key) {
			j = 0
		}
	}
	for k := 623; k > 0; k-- {
		r.mt[i] = (r.mt[i] ^ ((r.mt[i-1] ^ (r.mt[i-1] >> 30)) * 1566083941)) - uint32(i)
		i++
		if i >= 624 {
			r.mt[0] = r.mt[623]
			i = 1
		}
	}
	r.mt[0] = 0x80000000
	r.idx = 624
	return r
}

func (r *colMT) uint32() uint32 {
	const n, m = 624, 397
	if r.idx >= n {
		mag := [2]uint32{0, 0x9908b0df}
		kk := 0
		for ; kk < n-m; kk++ {
			y := (r.mt[kk] & 0x80000000) | (r.mt[kk+1] & 0x7fffffff)
			r.mt[kk] = r.mt[kk+m] ^ (y >> 1) ^ mag[y&1]
		}
		for ; kk < n-1; kk++ {
			y := (r.mt[kk] & 0x80000000) | (r.mt[kk+1] & 0x7fffffff)
			r.mt[kk] = r.mt[kk+(m-n)] ^ (y >> 1) ^ mag[y&1]
		}
		y := (r.mt[n-1] & 0x80000000) | (r.mt[0] & 0x7fffffff)
		r.mt[n-1] = r.mt[m-1] ^ (y >> 1) ^ mag[y&1]
		r.idx = 0
	}
	y := r.mt[r.idx]
	r.idx++
	y ^= y >> 11
	y ^= (y << 7) & 0x9d2c5680
	y ^= (y << 15) & 0xefc60000
	y ^= y >> 18
	return y
}

// below is _randbelow_with_getrandbits(n) for 0 < n < 2**32.
func (r *colMT) below(n int) int {
	k := 0
	for x := n; x > 0; x >>= 1 {
		k++
	}
	if k > 32 {
		store.ColFail("verbosity_randbelow_wide")
	}
	for {
		v := int(r.uint32() >> (32 - k))
		if v < n {
			return v
		}
	}
}

// colVSInterval is cluster_interval(groups, values) with resamples=1000, seed=7
// (values: nil entries are None).
func colVSInterval(groups []string, values []*pyx.Num) pyx.JsonObj {
	var order []string
	by := map[string][]pyx.Num{}
	for i := 0; i < len(groups) && i < len(values); i++ {
		if values[i] == nil {
			continue
		}
		if _, seen := by[groups[i]]; !seen {
			order = append(order, groups[i])
		}
		by[groups[i]] = append(by[groups[i]], *values[i])
	}
	var flat []pyx.Num
	for _, g := range order {
		flat = append(flat, by[g]...)
	}
	if len(flat) == 0 {
		return pyx.JsonObj{{K: "events", V: int64(0)}, {K: "sessions", V: int64(0)}, {K: "mean", V: nil}, {K: "ci95", V: nil}}
	}
	keys := append([]string(nil), order...)
	sort.Strings(keys)
	rnd := colNewMT(7)
	means := make([]float64, 0, colVSResamples)
	for range colVSResamples {
		var draw []pyx.Num
		for range keys {
			draw = append(draw, by[keys[rnd.below(len(keys))]]...)
		}
		means = append(means, pyx.DivN(pyx.SumN(draw...), pyx.I(int64(len(draw)))).Float())
	}
	sort.Float64s(means)
	lo, hi := 0.025, 0.975
	return pyx.JsonObj{{K: "events", V: int64(len(flat))}, {K: "sessions", V: int64(len(keys))},
		{K: "mean", V: pyx.DivN(pyx.SumN(flat...), pyx.I(int64(len(flat)))).Float()},
		{K: "ci95", V: []any{means[int(lo*float64(colVSResamples))], means[int(hi*float64(colVSResamples))-1]}}}
}

// ---- verbosity_study ------------------------------------------------------------------

// colVSWordRe is r"(\w+)=(\S+)" for ASCII text (Python's \s also holds \v and \x1c-\x1f).
var colVSWordRe = pyx.LazyRe(`([0-9A-Za-z_]+)=([^ \t\n\r\f\v\x1c-\x1f]+)`)

// colVSFields is _fields(detail): ok=false is the TypeError of a non-str detail.
func colVSFields(detail any) (map[string]string, bool) {
	s := ""
	if store.ColTruthy(detail) {
		var isStr bool
		if s, isStr = detail.(string); !isStr {
			return nil, false
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			store.ColFail("verbosity_fields_unicode") // \w and \S are Unicode-aware
		}
	}
	out := map[string]string{}
	for _, m := range colVSWordRe().FindAllStringSubmatch(s, -1) {
		out[m[1]] = m[2]
	}
	return out, true
}

// colVSIntStr is int(s) of a field: ok=false is the ValueError.
func colVSIntStr(s string) (int64, bool) {
	n, valid, sure := pyx.IntStr(s)
	if !sure {
		store.ColFail("verbosity_int_field")
	}
	return n, valid
}

// colVSBooked is int(booked or 0); a ValueError / OverflowError ends the study.
func colVSBooked(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			colVSAbort()
		}
		return pyx.TruncInt(x)
	case string:
		if x == "" {
			return 0
		}
		n, ok := colVSIntStr(x)
		if !ok {
			colVSAbort()
		}
		return n
	}
	store.ColFail("verbosity_booked_type")
	return 0
}

// colVSSlice is lst[a:b] bounds for a >= 0 (Python clamps).
func colVSSlice(length int, a, b int64) (int, int) {
	lo, hi := min(max(a, 0), int64(length)), min(max(b, 0), int64(length))
	if hi < lo {
		hi = lo
	}
	return int(lo), int(hi)
}

// colVSBookedMatches is max(0, int((pre_avg - sum(outs) / len(outs)) * len(outs))) == booked.
func colVSBookedMatches(preAvg int64, outs []int64, booked int64) bool {
	var sum int64
	for _, o := range outs {
		sum += o
	}
	n := pyx.I(int64(len(outs)))
	v := pyx.TruncInt(pyx.MulN(pyx.SubN(pyx.I(preAvg), pyx.DivN(pyx.I(sum), n)), n).Float())
	return max(0, v) == booked
}

// colVSLegacy is legacy_line_window(walk, pre, post, pre_avg, booked): ok=false is None.
func colVSLegacy(w *colVSWalk, pre, post, preAvg, booked int64) ([]colVSOut, int64, bool) {
	a, b := colVSSlice(len(w.lines), pre, pre+post)
	if pre < 0 {
		return nil, 0, false // pre_turns <= 0 (the slice itself never raises)
	}
	window := w.lines[a:b]
	if pre <= 0 || int64(len(window)) != post || post <= 0 {
		return nil, 0, false
	}
	outs := make([]int64, len(window))
	for i, l := range window {
		outs[i] = l.out
	}
	_, hb := colVSSlice(len(w.lines), 0, pre)
	var head int64
	for _, l := range w.lines[:hb] {
		head += l.out
	}
	if pyx.Round0(pyx.DivN(pyx.I(head), pyx.I(pre))) != preAvg {
		return nil, 0, false
	}
	if !colVSBookedMatches(preAvg, outs, booked) {
		return nil, 0, false
	}
	var keys []string
	seen := map[string]bool{}
	for _, l := range window {
		if !seen[l.key] {
			seen[l.key] = true
			keys = append(keys, l.key)
		}
	}
	position := map[string]int{}
	for i, o := range w.outputs {
		position[o.key] = i
	}
	for _, k := range keys {
		if _, ok := position[k]; !ok {
			return nil, 0, false
		}
	}
	first := position[keys[0]]
	rows := make([]colVSOut, len(keys))
	for i, k := range keys {
		rows[i] = w.outputs[position[k]]
	}
	if first <= 0 {
		return nil, 0, false
	}
	var sum int64
	for _, o := range w.outputs[:first] {
		sum += o.produced
	}
	return rows, pyx.Round0(pyx.DivN(pyx.I(sum), pyx.I(int64(first)))), true
}

type colVSMeta struct {
	uuid    string
	rows    []colVSOut
	base    int64
	booked  int64
	outRate float64
	priced  bool
}

// colVSStudy is verbosity_study(conn, start, end, tier_data, path_for, deadline,
// cache_dir=cache_dir) (deadline < 0: None).
func colVSStudy(e *store.ColEnv, db *platform.SqlDB, startUS, endUS int64, tables dbcore.UpsPriceTables, deadline float64, cacheDir string) pyx.JsonObj {
	check := func() {
		if deadline >= 0 && ledger.Monotonic(e) > deadline {
			colVSAbort() // StudyDeadline
		}
	}
	query := func(q string, args ...any) [][]any {
		rows, err := db.Query(q, args...)
		if err != nil {
			colVSAbort() // sqlite3.Error
		}
		return rows
	}
	uuidStr := func(v any) string {
		s, ok := v.(string)
		if !ok {
			store.ColFail("verbosity_uuid_type")
		}
		return s
	}
	walks := map[string]*colVSWalk{}
	walkFor := func(uuid string) *colVSWalk {
		if w, ok := walks[uuid]; ok {
			return w
		}
		check()
		var w *colVSWalk
		if p, ok := ledger.ColCtdSessionPath(e, db, uuid); ok {
			w = colVSCachedWalk(p, cacheDir)
		}
		walks[uuid] = w
		return w
	}
	loose := ledger.ColCtdISO(startUS - 2*86400*1_000_000)
	events := query("SELECT id, timestamp, session_uuid, tokens_saved, detail FROM savings_events "+
		"WHERE event_type='verbosity_steer_measured' AND timestamp >= ? ORDER BY timestamp", loose)
	var nEvents, verified, verifiedLine, noSource, noTranscript, notRepro int64
	var treated []colVSBoundary
	var meta []colVSMeta
	for _, ev := range events {
		when, ok := ledger.ColCtdEventUTC(ev[1])
		if !ok || !(startUS <= when && when < endUS) {
			continue
		}
		nEvents++
		fields, ok := colVSFields(ev[4])
		if !ok {
			colVSAbort() // TypeError outside the try
		}
		var calib any
		if s, has := fields["calibrates_ts"]; has {
			calib = s
		}
		source, err := db.QueryRow("SELECT timestamp, detail FROM savings_events WHERE event_type='verbosity_steer' "+
			"AND session_uuid=? AND timestamp=?", ledger.ColBind(ev[2]), calib)
		if err != nil {
			colVSAbort()
		}
		var pre, post, preAvg int64
		srcDetail := ""
		valid := source != nil
		if valid {
			var src map[string]string
			if src, valid = colVSFields(source[1]); valid {
				if store.ColTruthy(source[1]) {
					srcDetail = source[1].(string)
				}
				ps, has1 := src["pre_turns"]
				qs, has2 := fields["post_turns"]
				as, has3 := fields["pre_avg_out"]
				valid = has1
				if valid {
					pre, valid = colVSIntStr(ps)
				}
				valid = valid && has2
				if valid {
					post, valid = colVSIntStr(qs)
				}
				valid = valid && has3
				if valid {
					preAvg, valid = colVSIntStr(as)
				}
			}
		}
		if !valid {
			noSource++
			continue
		}
		uuid := uuidStr(ev[2])
		walk := walkFor(uuid)
		if walk == nil || len(walk.outputs) == 0 {
			noTranscript++
			continue
		}
		var rows []colVSOut
		var base int64
		if strings.Contains(srcDetail, "unit=req") {
			if pre < 0 {
				store.ColFail("verbosity_negative_pre_turns") // a slice from the end
			}
			a, b := colVSSlice(len(walk.outputs), pre, pre+post)
			chosen := walk.outputs[a:b]
			if int64(len(chosen)) == post && post > 0 {
				rows = chosen
			}
			outs := make([]int64, len(rows))
			for i, r := range rows {
				outs[i] = r.produced
			}
			if len(rows) == 0 || !colVSBookedMatches(preAvg, outs, colVSBooked(ev[3])) {
				notRepro++
				continue
			}
			base = preAvg
			verified++
		} else {
			var ok bool
			rows, base, ok = colVSLegacy(walk, pre, post, preAvg, colVSBooked(ev[3]))
			if !ok {
				notRepro++
				continue
			}
			verifiedLine++
		}
		first, hasFirst := -1, false
		for i, t := range walk.turns {
			if t.hasKey && t.key == rows[0].key {
				first, hasFirst = i, true
			}
		}
		context := int64(0)
		if hasFirst && first != 0 {
			context = walk.turns[first-1].prompt
		}
		var sum int64
		for _, r := range rows {
			sum += r.produced
		}
		position := 0
		for i, r := range walk.outputs {
			if r.key == rows[0].key {
				position = i
				break
			}
		}
		change := pyx.SubN(pyx.I(base), pyx.DivN(pyx.I(sum), pyx.I(int64(len(rows))))).Float()
		treated = append(treated, colVSBoundary{int64(position), int64(len(rows)), base, change, context})
		var card map[string]float64
		if hasFirst {
			t := walk.turns[first]
			card = colVSCard(tables, t.model, t.hasModel, t.prompt)
		}
		rate, has := card["output"]
		meta = append(meta, colVSMeta{uuid, rows, base, colVSBooked(ev[3]), rate, has && rate >= 0})
	}
	nudged := map[string]bool{}
	for _, r := range query("SELECT DISTINCT session_uuid FROM savings_events WHERE event_type LIKE 'verbosity_steer%'") {
		if s, ok := r[0].(string); ok {
			nudged[s] = true // other types never equal a str uuid
		}
	}
	var logged []string
	seenLogged := map[string]bool{}
	for _, r := range query("SELECT DISTINCT session_uuid FROM savings_events WHERE timestamp >= ? "+
		"UNION SELECT DISTINCT session_uuid FROM compression_events WHERE timestamp >= ?", loose, loose) {
		if !store.ColTruthy(r[0]) {
			continue
		}
		s := uuidStr(r[0])
		if !nudged[s] && !seenLogged[s] {
			seenLogged[s] = true
			logged = append(logged, s)
		}
	}
	sort.Strings(logged)
	var controls []colVSBoundary
	var controlSessions int64
	for _, uuid := range logged {
		check()
		p, ok := ledger.ColCtdSessionPath(e, db, uuid)
		if !ok {
			continue
		}
		if rows := colVSBoundaryChanges(colVSWalkRequests(p)); len(rows) > 0 {
			controlSessions++
			controls = append(controls, rows...)
		}
	}
	control := make([]*float64, len(treated))
	if len(controls) >= colVSMinControls {
		control = colVSMatch(treated, controls)
	}
	groups := make([]string, len(meta))
	for i, m := range meta {
		groups[i] = m.uuid
	}
	var tokBooked, tokSigned int64
	tokNet := 0.0
	var usdBooked, usdSigned, usdNet float64
	rrSigned := [3]pyx.Num{pyx.I(0), pyx.Fl(0), pyx.I(0)}
	rrNet := [3]pyx.Num{pyx.I(0), pyx.Fl(0), pyx.I(0)}
	var unmapped int64
	netEvents := make([]*pyx.Num, len(treated))
	for i, row := range treated {
		m := meta[i]
		var sumRows int64
		reductions := make([]pyx.Num, len(m.rows))
		for j, r := range m.rows {
			sumRows += r.produced
			reductions[j] = pyx.I(m.base - r.produced)
		}
		signed := m.base*int64(len(m.rows)) - sumRows
		tokBooked += m.booked
		tokSigned += signed
		if m.priced {
			usdBooked += float64(float64(m.booked)*m.outRate) / 1e6
			usdSigned += float64(float64(signed)*m.outRate) / 1e6
		}
		type plan struct {
			net  bool
			reds []pyx.Num
		}
		plans := []plan{{false, reductions}}
		if ctrl := control[i]; ctrl != nil {
			net := float64(float64(row.post) * float64(row.change-*ctrl))
			nv := pyx.Fl(net)
			netEvents[i] = &nv
			tokNet += net
			if m.priced {
				usdNet += float64(net*m.outRate) / 1e6
			}
			nr := make([]pyx.Num, len(m.rows))
			for j, r := range m.rows {
				nr[j] = pyx.Fl(float64(float64(m.base-r.produced) - *ctrl))
			}
			plans = append(plans, plan{true, nr})
		}
		for _, p := range plans {
			tokens, usd, unpriced, um := colVSScore(walks[m.uuid], m.rows, p.reds, tables)
			acc := &rrSigned
			if p.net {
				acc = &rrNet
			} else {
				unmapped += um
			}
			acc[0] = pyx.AddN(acc[0], tokens)
			acc[1] = pyx.AddN(acc[1], pyx.Fl(usd))
			acc[2] = pyx.AddN(acc[2], unpriced)
		}
	}
	var matched int64
	for _, c := range control {
		if c != nil {
			matched++
		}
	}
	bookedVals := make([]*pyx.Num, len(meta))
	signedVals := make([]*pyx.Num, len(treated))
	controlVals := make([]*pyx.Num, len(treated))
	for i, m := range meta {
		v := pyx.I(m.booked)
		bookedVals[i] = &v
	}
	for i, row := range treated {
		s := pyx.Fl(float64(float64(row.post) * row.change))
		signedVals[i] = &s
		if c := control[i]; c != nil {
			cv := pyx.Fl(float64(float64(row.post) * *c))
			controlVals[i] = &cv
		}
	}
	r6 := func(x float64) float64 { return pyx.RoundN(pyx.Fl(x), 6).Float() }
	return pyx.JsonObj{
		{K: "window_utc", V: []any{ledger.ColCtdISO(startUS), ledger.ColCtdISO(endUS)}},
		{K: "status", V: pyx.JsonObj{{K: "events", V: nEvents}, {K: "verified", V: verified}, {K: "verified_line_unit", V: verifiedLine},
			{K: "no_source", V: noSource}, {K: "no_transcript", V: noTranscript}, {K: "not_reproducible", V: notRepro}}},
		{K: "treated", V: int64(len(treated))},
		{K: "control_sessions", V: controlSessions},
		{K: "control_boundaries", V: int64(len(controls))},
		{K: "matched", V: matched},
		{K: "output_tokens", V: pyx.JsonObj{{K: "booked", V: tokBooked}, {K: "signed", V: tokSigned}, {K: "net", V: pyx.Round0(pyx.Fl(tokNet))}}},
		{K: "output_usd", V: pyx.JsonObj{{K: "booked", V: r6(usdBooked)}, {K: "signed", V: r6(usdSigned)}, {K: "net", V: r6(usdNet)}}},
		{K: "reread_tokens", V: pyx.JsonObj{{K: "signed", V: pyx.Round0(rrSigned[0])}, {K: "net", V: pyx.Round0(rrNet[0])}}},
		{K: "reread_usd", V: pyx.JsonObj{{K: "signed", V: r6(rrSigned[1].Float())}, {K: "net", V: r6(rrNet[1].Float())}}},
		{K: "reread_unpriced_tokens", V: pyx.JsonObj{{K: "signed", V: pyx.Round0(rrSigned[2])}, {K: "net", V: pyx.Round0(rrNet[2])}}},
		{K: "replies_without_parent_call", V: unmapped},
		{K: "per_event", V: pyx.JsonObj{
			{K: "booked", V: colVSInterval(groups, bookedVals)},
			{K: "signed", V: colVSInterval(groups, signedVals)},
			{K: "control", V: colVSInterval(groups, controlVals)},
			{K: "net", V: colVSInterval(groups, netEvents)},
		}},
	}
}

// colVSDumpsIndent1 is json.dumps(v, indent=1).
func colVSDumpsIndent1(v any) string {
	var b strings.Builder
	colVSIndentTo(&b, v, 0)
	return b.String()
}

func colVSIndentTo(b *strings.Builder, v any, level int) {
	pad := func(n int) { b.WriteByte('\n'); b.WriteString(strings.Repeat(" ", n)) }
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			colVSIndentTo(b, el, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyx.JsonObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyx.JsonDumpStr(b, kv.K, true)
			b.WriteString(": ")
			colVSIndentTo(b, kv.V, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyx.JsonDumpTo(b, v, true, false)
	}
}
