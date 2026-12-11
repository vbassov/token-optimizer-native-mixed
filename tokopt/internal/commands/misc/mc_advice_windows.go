//go:build windows

package cmdmisc

// mc_advice_windows.go: "compact-advice [--json] [--days N]": replay the
// session history against candidate compact windows (quality_archive.py
// compact_advice). Read only.

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	mcAdviceSummaryTokens = 4_000
	mcAdvicePostCompact   = 30_000
	mcAdviceReread        = 20_000
	mcAdviceMinMeasured   = 5
	mcAdviceRereadTurns   = 10
	mcAdviceMinSessions   = 3
	mcAdviceAssumedTag    = "assumed, too few real compactions to measure"
	mcAdviceSummarySource = "assumed; the summary length is not recoverable from a transcript"
	mcAdviceCostPricedAs  = "summary_output_tokens x output + post_compact_context_tokens x " +
		"cache_write + reread_tokens_per_compaction x (input + cache_write), " +
		"all on the session's model card (the reread charge is deliberately conservative)"
	mcAdviceNote = "A recorded compaction always happens in the replay; a candidate " +
		"window can only add compactions before it. Your own resolved " +
		"window is the reference row: 0 extra, 0 net by construction. " +
		"Dollars are API-equivalent list-price estimates."
)

var (
	mcAdviceCandidates = []int64{300_000, 400_000, 500_000, 650_000, 800_000}
	mcAdviceDriveRe    = pyx.LazyRe(`^[A-Za-z]:/`)
)

// mcAdviceSession is what _advice_session_data keeps of one transcript.
type mcAdviceSession struct {
	turns, cacheReads []int64
	boundaries        map[int]bool
	model             string
	postCtx, rereads  []int64
	unreadable        bool
}

type mcAdviceBound struct {
	start  int
	seen   map[string]bool
	reread int64
}

// mcAdviceNormPath is _advice_norm_path ("" for None).
func mcAdviceNormPath(v any) string {
	p, ok := v.(string)
	if !ok || pyx.StripSpace(p) == "" {
		return ""
	}
	s := strings.ReplaceAll(pyx.StripSpace(p), `\`, "/")
	double := strings.HasPrefix(s, "//") && !strings.HasPrefix(s, "///")
	s = path.Clean(s)
	if double { // posixpath.normpath keeps exactly two leading slashes
		s = "/" + s
	}
	if s == "." || s == "/" {
		return ""
	}
	if mcAdviceDriveRe().MatchString(s) {
		s = strings.ToLower(s)
	}
	return s
}

func mcAdviceDelimiter(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) || strings.ContainsRune(`"'<>|;&()=,`, r)
}

// mcAdviceTargets is _advice_tool_targets(name, input).
func mcAdviceTargets(name, input any) []string {
	inp, isObj := input.(pyx.JsonObj)
	if !isObj {
		return nil
	}
	var cands []any
	switch name {
	case "Read":
		cands = []any{pyx.PtQGet(inp, "file_path", nil), pyx.PtQGet(inp, "path", nil)}
	case "Grep", "Glob":
		cands = []any{pyx.PtQGet(inp, "path", nil)}
	case "Bash":
		if cmd, isStr := pyx.PtQGet(inp, "command", nil).(string); isStr {
			for _, tok := range strings.FieldsFunc(pyx.RuneHead(cmd, 4000), mcAdviceDelimiter) {
				if strings.ContainsAny(tok, `/\`) {
					cands = append(cands, tok)
				}
			}
		}
	default:
		return nil
	}
	var out []string
	for _, c := range cands {
		if n := mcAdviceNormPath(c); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// mcAdviceResultText is _advice_result_text(content).
func mcAdviceResultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if o, isObj := b.(pyx.JsonObj); isObj {
				if s, isStr := pyx.PtQGet(o, "text", nil).(string); isStr {
					parts = append(parts, s)
				}
			} else if s, isStr := b.(string); isStr {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// mcAdviceKey is a request or tool_use id used as a comparison key.
func mcAdviceKey(v any) string {
	s, isStr := v.(string)
	if !isStr && v != nil {
		pyx.PtQFail("transcript id that is not a string")
	}
	return s
}

type mcAdviceReader struct {
	d       mcAdviceSession
	seen    map[string]bool
	bounds  []*mcAdviceBound
	pending map[string]*mcAdviceBound
	prevReq string
}

func (r *mcAdviceReader) line(line string) {
	if !strings.Contains(line, `"assistant"`) && !strings.Contains(line, "compact_boundary") &&
		!strings.Contains(line, `"tool_result"`) {
		return
	}
	// open(errors="replace"), then json.loads with ValueError skipped.
	line = pyx.CmDecodeUTF8Replace([]byte(line))
	v, err := quality.ColTSLoads(line)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("transcript JSON nested deeper than this port reads")
	}
	rec, isObj := v.(pyx.JsonObj)
	if err != nil || !isObj {
		return
	}
	rtype := pyx.PtQGet(rec, "type", nil)
	if rtype == "system" && pyx.PtQGet(rec, "subtype", nil) == "compact_boundary" {
		idx := len(r.d.turns)
		if !r.d.boundaries[idx] {
			r.d.boundaries[idx] = true
			seen := make(map[string]bool, len(r.seen))
			for k := range r.seen {
				seen[k] = true
			}
			r.bounds = append(r.bounds, &mcAdviceBound{start: idx, seen: seen})
		}
		return
	}
	if pyx.PtQGet(rec, "isSidechain", nil) == true || pyx.PtQTruthy(pyx.PtQGet(rec, "agentId", nil)) {
		return
	}
	msg, isObj := pyx.PtQGet(rec, "message", nil).(pyx.JsonObj)
	if !isObj {
		return
	}
	content, isList := pyx.PtQGet(msg, "content", nil).([]any)
	if rtype == "user" {
		for _, b := range content {
			blk, isObj := b.(pyx.JsonObj)
			if !isObj || pyx.PtQGet(blk, "type", nil) != "tool_result" {
				continue
			}
			id := mcAdviceKey(pyx.PtQGet(blk, "tool_use_id", nil))
			if ent := r.pending[id]; ent != nil {
				delete(r.pending, id)
				ent.reread += pyx.PtEstimateTokens(mcAdviceResultText(pyx.PtQGet(blk, "content", nil)))
			}
		}
		return
	}
	if rtype != "assistant" || pyx.PtQGet(msg, "model", nil) == "<synthetic>" {
		return
	}
	u, isObj := pyx.PtQGet(msg, "usage", nil).(pyx.JsonObj)
	if !isObj {
		return
	}
	cr := pyx.PtQSafeInt(pyx.PtQGet(u, "cache_read_input_tokens", nil))
	ctx := quality.PtQContextTokenCount(quality.PtQContextUsage(u))
	if ctx <= 0 {
		return
	}
	if m, isStr := pyx.PtQGet(msg, "model", nil).(string); isStr && m != "" {
		r.d.model = m
	}
	reqV := pyx.PtQGet(rec, "requestId", nil)
	if !pyx.PtQTruthy(reqV) {
		reqV = pyx.PtQGet(msg, "id", nil)
	}
	req := mcAdviceKey(reqV)
	if n := len(r.d.turns); reqV != nil && req == r.prevReq && n > 0 {
		r.d.turns[n-1] = max(r.d.turns[n-1], ctx)
		r.d.cacheReads[n-1] = max(r.d.cacheReads[n-1], cr)
	} else {
		if reqV == nil {
			req = "\x00" // None: matches no later request id
		}
		r.prevReq = req
		r.d.turns = append(r.d.turns, ctx)
		r.d.cacheReads = append(r.d.cacheReads, cr)
	}
	if !isList {
		return
	}
	turn := len(r.d.turns) - 1
	var owner *mcAdviceBound
	for _, b := range r.bounds {
		if b.start <= turn && turn < b.start+mcAdviceRereadTurns {
			owner = b
		}
	}
	for _, b := range content {
		blk, isObj := b.(pyx.JsonObj)
		if !isObj || pyx.PtQGet(blk, "type", nil) != "tool_use" {
			continue
		}
		targets := mcAdviceTargets(pyx.PtQGet(blk, "name", nil), pyx.PtQGet(blk, "input", nil))
		if len(targets) == 0 {
			continue
		}
		if id := pyx.PtQGet(blk, "id", nil); owner != nil && pyx.PtQTruthy(id) {
			if slices.ContainsFunc(targets, func(t string) bool { return owner.seen[t] }) {
				r.pending[mcAdviceKey(id)] = owner
			}
		}
		for _, t := range targets {
			r.seen[t] = true
		}
	}
}

// mcAdviceSessionData is _advice_session_data(path).
func mcAdviceSessionData(file string) mcAdviceSession {
	unreadable := mcAdviceSession{unreadable: true}
	f, err := os.Open(file)
	if err != nil {
		return unreadable
	}
	defer f.Close()
	r := &mcAdviceReader{d: mcAdviceSession{boundaries: map[int]bool{}},
		seen: map[string]bool{}, pending: map[string]*mcAdviceBound{}}
	br := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			r.line(strings.TrimRight(line, "\r\n"))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return unreadable
		}
	}
	for _, b := range r.bounds {
		if b.start < len(r.d.turns) {
			r.d.postCtx = append(r.d.postCtx, r.d.turns[b.start])
			r.d.rereads = append(r.d.rereads, b.reread)
		}
	}
	return r.d
}

// mcAdvicePick is the median of the measured values, or the default below the
// minimum count; the second result is the printed record.
func mcAdvicePick(values []int64, def int64) (int64, pyx.JsonObj) {
	n, value, source := len(values), def, mcAdviceAssumedTag
	if n >= mcAdviceMinMeasured {
		v := slices.Clone(values)
		slices.Sort(v)
		if n%2 == 1 {
			value = v[n/2]
		} else {
			value = int64(math.RoundToEven(float64(v[n/2-1]+v[n/2]) / 2))
		}
		source = "measured"
	}
	return value, pyx.JsonObj{{K: "value", V: value}, {K: "n", V: int64(n)}, {K: "source", V: source}}
}

// mcAdviceReplay is _advice_replay: (extra compactions, avoided tokens).
func mcAdviceReplay(s *mcAdviceSession, window, postCompact int64) (extra, avoided int64) {
	turns := s.turns
	if len(turns) == 0 {
		return 0, 0
	}
	start := 0
	for end := 1; end <= len(turns); end++ {
		if end < len(turns) && !s.boundaries[end] && turns[end] >= turns[end-1] {
			continue
		}
		seg := turns[start:end]
		start = end
		if window >= slices.Max(seg) {
			continue
		}
		v, prev := seg[0], seg[0]
		for _, ctx := range seg[1:] {
			v += ctx - prev
			if v >= window {
				extra++
				v = postCompact + (ctx - prev)
			}
			avoided += max(0, ctx-v)
			prev = ctx
		}
	}
	return extra, avoided
}

// mcAdviceBands is _advice_quality_by_fill_band ({} where Python raises).
func mcAdviceBands(e *store.ColEnv) pyx.JsonObj {
	dirs := []string{e.CacheDir, filepath.Join(e.ClaudeDir, "token-optimizer")}
	if pd, ok := e.Getenv("CLAUDE_PLUGIN_DATA"); ok && pyx.StripSpace(pd) != "" {
		dirs = append(dirs, filepath.Join(pyx.StripSpace(pd), "token-optimizer"))
	}
	data := filepath.Join(e.ClaudeDir, "plugins", "data")
	if entries, err := os.ReadDir(data); err == nil {
		for _, d := range entries {
			if strings.Contains(d.Name(), "token-optimizer") {
				dirs = append(dirs, filepath.Join(data, d.Name(), "token-optimizer"))
			}
		}
	}
	names := []string{"<50%", "50-70%", "70-80%", "80%+"}
	var sums [4]float64
	var counts [4]int64
	seen := map[string]bool{}
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, en := range entries {
			low := strings.ToLower(en.Name())
			if !strings.HasPrefix(low, "quality-cache-") || !strings.HasSuffix(low, ".json") {
				continue
			}
			file := filepath.Join(d, en.Name())
			if seen[file] {
				continue
			}
			seen[file] = true
			f := platform.PtQReadJSON(file, false)
			q, isObj := f.V.(pyx.JsonObj)
			if f.State != platform.JsonFileOK || !isObj {
				continue
			}
			cfd := pyx.JsonObj{}
			if bd := pyx.PtQGet(q, "breakdown", nil); pyx.PtQTruthy(bd) {
				o, isObj := bd.(pyx.JsonObj)
				if !isObj {
					return pyx.JsonObj{}
				}
				if c := pyx.PtQGet(o, "context_fill_degradation", nil); pyx.PtQTruthy(c) {
					if cfd, isObj = c.(pyx.JsonObj); !isObj {
						return pyx.JsonObj{}
					}
				}
			}
			fill := pyx.PtQGet(cfd, "model_fill_pct", nil)
			if fill == nil {
				fill = pyx.PtQGet(cfd, "fill_pct", nil)
			}
			score := pyx.PtQGet(q, "score", nil)
			_, scoreBool := score.(bool)
			_, fillBool := fill.(bool)
			sn, sok := pyx.PtQNumOf(score)
			fn, fok := pyx.PtQNumOf(fill)
			if !sok || !fok || scoreBool || fillBool {
				continue
			}
			band := 3
			switch v := fn.Float(); {
			case v < 50:
				band = 0
			case v < 70:
				band = 1
			case v < 80:
				band = 2
			}
			sums[band] += sn.Float()
			counts[band]++
		}
	}
	out := pyx.JsonObj{}
	for i, name := range names {
		var avg any
		if counts[i] > 0 {
			avg = pyx.RoundN(pyx.Fl(sums[i]/float64(counts[i])), 1).F
		}
		out = append(out, pyx.JsonKV{K: name, V: pyx.JsonObj{{K: "sessions", V: counts[i]}, {K: "avg_score", V: avg}}})
	}
	return out
}

type mcAdviceRow struct {
	window                              int64
	label                               string
	extra, affected, avoided, cost, net int64
	share, netUSD                       float64
}

type mcAdviceReport struct {
	Obj                         pyx.JsonObj
	rows                        []mcAdviceRow
	bands                       pyx.JsonObj
	billing                     string
	defaultTokens               int64
	defaultSource               string
	scanned, replayed, compacts int64
	totalCacheRead, smallest    int64
	postCtx, reread             pyx.JsonObj
	tooThin                     bool
}

// mcCompactAdvice is compact_advice(days).
func mcCompactAdvice(e *store.ColEnv, days int) mcAdviceReport {
	return mcCompactAdviceDL(e, days, time.Time{})
}

// mcCompactAdviceDL is compact_advice(days, max_sessions=None,
// deadline_seconds=...): a non-zero deadline stops the replay before the
// next transcript once passed (truncated: true), as Python's monotonic check.
func mcCompactAdviceDL(e *store.ColEnv, days int, deadline time.Time) mcAdviceReport {
	return McCompactAdviceCapped(e, days, -1, deadline)
}

// McCompactAdviceCapped also takes max_sessions (the newest ones; -1 is None).
func McCompactAdviceCapped(e *store.ColEnv, days, maxSessions int, deadline time.Time) mcAdviceReport {
	var rep mcAdviceReport
	rep.billing = (&keepwarm.DkModCtx{E: e, Snap: e.SnapDir}).KwBillingMode()
	files := collect.ColFindAllJSONLDays(e, days)
	rep.scanned = int64(len(files))
	truncated := false
	if maxSessions >= 0 && len(files) > maxSessions {
		files, truncated = files[:maxSessions], true
	}
	var sessions []mcAdviceSession
	var models []string
	modelCounts := map[string]int{}
	var rereads, postCtx []int64
	for _, jf := range files {
		if !deadline.IsZero() && time.Now().After(deadline) {
			truncated = true
			break
		}
		d := mcAdviceSessionData(jf.Path)
		truncated = truncated || d.unreadable
		rereads = append(rereads, d.rereads...)
		postCtx = append(postCtx, d.postCtx...)
		if len(d.turns) < 2 {
			continue
		}
		sessions = append(sessions, d)
		if d.model != "" {
			if modelCounts[d.model] == 0 {
				models = append(models, d.model)
			}
			modelCounts[d.model]++
		}
	}
	rep.replayed, rep.compacts = int64(len(sessions)), int64(len(postCtx))
	for _, d := range sessions {
		for _, c := range d.cacheReads {
			rep.totalCacheRead += c
		}
	}
	reread, rereadObj := mcAdvicePick(rereads, mcAdviceReread)
	post, postObj := mcAdvicePick(postCtx, mcAdvicePostCompact)
	rep.reread, rep.postCtx = rereadObj, postObj

	var modal *string
	var modalAny any
	for i := range models {
		if modal == nil || modelCounts[models[i]] > modelCounts[*modal] {
			modal = &models[i]
		}
	}
	if modal != nil {
		modalAny = *modal
	}
	resolved := quality.ResolveCompactWindow(e.Env, modal)
	rep.defaultTokens, rep.defaultSource = resolved.Tokens, resolved.Source

	candidates := slices.Clone(mcAdviceCandidates)
	if !slices.Contains(candidates, rep.defaultTokens) {
		candidates = append(candidates, rep.defaultTokens)
	}
	slices.Sort(candidates)

	tier := prices.ColLoadPrices(e).Tier(quality.PricingTier(e.Env))
	windows := []any{}
	var unrounded []float64 // net USD of the rows below the user's window, ascending
	var below []int64
	allZeroExtra := true
	for _, w := range candidates {
		reference := w >= rep.defaultTokens
		row := mcAdviceRow{window: w, label: pyx.Itoa64(w/1000) + "K"}
		var avoidedUSD, costUSD float64
		if !reference {
			for i := range sessions {
				extra, avoided := mcAdviceReplay(&sessions[i], w, post)
				if extra <= 0 && avoided <= 0 {
					continue
				}
				row.extra += extra
				row.avoided += avoided
				if extra > 0 {
					row.affected++
				}
				var in, read, write, out float64
				if m := sessions[i].model; m != "" {
					if key, ok := prices.ColClaudePriceKey(m, tier.Models); ok && key != "" {
						card := tier.Models[key]
						in, out = card["input"], card["output"]
						read, write = in, in
						if v, has := card["cache_read"]; has {
							read = v
						}
						if v, has := card["cache_write"]; has {
							write = v
						}
					}
				}
				avoidedUSD += float64(avoided) * read / 1e6
				costUSD += float64(extra) * (mcAdviceSummaryTokens*out + float64(post)*write +
					float64(reread)*(in+write)) / 1e6
			}
		}
		row.cost = row.extra * (mcAdviceSummaryTokens + post + reread)
		row.net = row.avoided - row.cost
		isDefault := w == rep.defaultTokens
		if isDefault {
			row.label += " default"
		}
		var affectedShare any = int64(0)
		if len(sessions) > 0 {
			affectedShare = pyx.RoundN(pyx.Fl(float64(row.affected)/float64(len(sessions))), 3).F
		}
		if rep.totalCacheRead != 0 {
			row.share = pyx.RoundN(pyx.Fl(float64(row.avoided)/float64(rep.totalCacheRead)*100), 1).F
		}
		net := avoidedUSD - costUSD
		row.netUSD = pyx.RoundN(pyx.Fl(net), 2).F
		if !reference {
			below, unrounded = append(below, w), append(unrounded, net)
		}
		allZeroExtra = allZeroExtra && row.extra == 0
		rep.rows = append(rep.rows, row)
		windows = append(windows, pyx.JsonObj{{K: "window", V: w}, {K: "label", V: row.label}, {K: "is_default", V: isDefault},
			{K: "reference", V: reference}, {K: "extra_compactions", V: row.extra}, {K: "affected_sessions", V: row.affected},
			{K: "affected_share", V: affectedShare}, {K: "cache_read_tokens_avoided", V: row.avoided},
			{K: "avoided_share_pct", V: row.share}, {K: "compaction_cost_tokens", V: row.cost}, {K: "net_tokens", V: row.net},
			{K: "net_usd", V: row.netUSD}, {K: "net_usd_unrounded", V: net}, {K: "estimate", V: true}})
	}

	var smallest any
	for i := range below {
		if !slices.ContainsFunc(unrounded[i:], func(v float64) bool { return !(v > 0) }) {
			rep.smallest, smallest = below[i], below[i]
			break
		}
	}
	rep.tooThin = len(sessions) < mcAdviceMinSessions || (rep.compacts == 0 && allZeroExtra)
	rep.bands = mcAdviceBands(e)
	rep.Obj = pyx.JsonObj{{K: "schema", V: int64(2)}, {K: "days", V: int64(days)}, {K: "estimate", V: true}, {K: "billing", V: rep.billing},
		{K: "sessions_scanned", V: rep.scanned}, {K: "sessions_replayed", V: rep.replayed},
		{K: "recorded_compactions", V: rep.compacts}, {K: "total_cache_read_tokens", V: rep.totalCacheRead},
		{K: "truncated", V: truncated}, {K: "too_thin", V: rep.tooThin},
		{K: "default_window", V: pyx.JsonObj{{K: "tokens", V: rep.defaultTokens}, {K: "source", V: rep.defaultSource}, {K: "model", V: modalAny}}},
		{K: "smallest_positive_window", V: smallest},
		{K: "assumptions", V: pyx.JsonObj{{K: "post_compact_context_tokens", V: post}, {K: "reread_tokens_per_compaction", V: reread},
			{K: "summary_output_tokens", V: int64(mcAdviceSummaryTokens)},
			{K: "summary_output_tokens_source", V: mcAdviceSummarySource},
			{K: "avoided_tokens_priced_as", V: "cache_read of the session's model card"},
			{K: "compaction_cost_priced_as", V: mcAdviceCostPricedAs}, {K: "note", V: mcAdviceNote}}},
		{K: "measurements", V: pyx.JsonObj{{K: "reread_tokens_per_compaction", V: rereadObj}, {K: "post_compact_context_tokens", V: postObj}}},
		{K: "windows", V: windows}, {K: "quality_by_fill_band", V: rep.bands}}
	return rep
}

// mcAdviceUSD is _advice_usd(v): "-$1,234.50".
func mcAdviceUSD(v float64) string {
	whole, cents, _ := strings.Cut(strconv.FormatFloat(math.Abs(v), 'f', 2, 64), ".")
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		pyx.PtQFail("dollar amount beyond int64")
	}
	sign := ""
	if v < 0 {
		sign = "-"
	}
	return sign + "$" + ledger.DbDetectComma(n) + "." + cents
}

// mcAdviceWrap is textwrap.wrap for the one static, hyphen-free sentence.
func mcAdviceWrap(text string, width int, first, rest string) []string {
	var out []string
	line, empty := first, true
	for _, w := range strings.Fields(text) {
		switch {
		case empty:
			line, empty = line+w, false
		case len(line)+1+len(w) <= width:
			line += " " + w
		default:
			out = append(out, line)
			line = rest + w
		}
	}
	return append(out, line)
}

func mcAdviceText(rep mcAdviceReport, days int, line func(string)) {
	line("\nTOKEN OPTIMIZER: COMPACT-WINDOW ADVICE (estimates only)")
	line(strings.Repeat("=", 58))
	line(fmt.Sprintf("  Sessions scanned: %d (%d replayed, last %d days, %d recorded compactions)",
		rep.scanned, rep.replayed, days, rep.compacts))
	if rep.defaultTokens != 0 {
		line("  Your resolved window: " + ledger.DbDetectComma(rep.defaultTokens) + " (" + rep.defaultSource + ")")
	}
	if rep.tooThin {
		line("\n  History is too thin to estimate: not enough sessions ever")
		line("  reached a compaction context in this window. Re-run after more")
		line("  real sessions (or widen --days).")
	} else {
		line("\n  Replays of YOUR sessions against candidate compact windows.")
		line("  Recorded compactions always happen; a smaller window can only add")
		line("  compactions before them. Your own window is the reference row")
		line("  (0 extra, 0 net by construction).")
		line("  Total cache-read tokens in this window: " + ledger.DbDetectComma(rep.totalCacheRead) + "\n")
		line(fmt.Sprintf("  %-16s %6s %19s %7s %13s %12s %21s %9s", "window", "extra", "cache-read avoided",
			"share", "compact cost", "net tokens", "net $ API-equivalent", "sessions"))
		for _, r := range rep.rows {
			line(fmt.Sprintf("  %-16s %6d %19s %6.1f%% %13s %12s %21s %9d", r.label, r.extra,
				ledger.DbDetectComma(r.avoided), r.share, ledger.DbDetectComma(r.cost), ledger.DbDetectComma(r.net),
				mcAdviceUSD(r.netUSD), r.affected))
		}
		line("\n  Token counts are not equal in price: a cache read costs far less than the")
		line("  output and cache-write tokens a compaction spends, so the dollar column")
		line("  is the priced net.")
		if rep.billing == "api" {
			line("  Dollars are API-equivalent: tokens priced at the list rate.")
		} else {
			line("  Dollars are API-equivalent: tokens priced at the list rate. On a")
			line("  subscription this is not a bill, it is a size-of-the-effect gauge.")
		}
		header := false
		for _, kv := range rep.bands {
			v := kv.V.(pyx.JsonObj)
			n := pyx.PtQGet(v, "sessions", int64(0)).(int64)
			if n == 0 {
				continue
			}
			if !header {
				header = true
				line("\n  Average quality score by model-fill band (recorded caches):")
			}
			line(fmt.Sprintf("    %-7s avg %5s  (%d sessions)", kv.K,
				pyx.JsonDumps(pyx.PtQGet(v, "avg_score", nil), true, false), n))
		}
		line("  Compaction can drop early instructions; the quality score does not measure that.")
		line("  Half of the score is context fill itself, so read this as the scoring")
		line("  curve at work, not as separate evidence that fuller sessions go worse.")
	}
	line("\n  Assumptions (measured from your own recorded compactions where possible):")
	for _, m := range []struct {
		name string
		obj  pyx.JsonObj
	}{{"reread_tokens_per_compaction", rep.reread}, {"post_compact_context_tokens", rep.postCtx}} {
		line(fmt.Sprintf("    %s: %s (%s, n=%d)", m.name, ledger.DbDetectComma(pyx.PtQGet(m.obj, "value", int64(0)).(int64)),
			pyx.PtQGet(m.obj, "source", ""), pyx.PtQGet(m.obj, "n", int64(0))))
	}
	line("    summary_output_tokens: " + ledger.DbDetectComma(mcAdviceSummaryTokens) + " (" + mcAdviceSummarySource + ")")
	for _, ln := range mcAdviceWrap("compaction_cost_priced_as: "+mcAdviceCostPricedAs, 88, "    ", "      ") {
		line(ln)
	}
	if rep.smallest != 0 && !rep.tooThin {
		line("\n  Smallest window whose net stays positive after the measured costs: " + pyx.Itoa64(rep.smallest/1000) + "K.")
		line("  To try one: /autocompact <n>")
	} else if !rep.tooThin {
		line("\n  No candidate window had a net that stays positive after the measured costs.")
	}
	line("")
}

// RunCompactAdvice hands off on any failure: nothing is written before the end.
func RunCompactAdvice(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if b, isBroken := r.(keepwarm.McBroken); isBroken {
				fmt.Fprintln(os.Stderr, "[Token Optimizer] error: "+b.Why)
				code = 1
				return
			}
			code = keepwarm.AvNoPort(keepwarm.McPanicWhy(r))
		}
	}()
	days := 30
	for i := 0; i < len(args); i++ {
		if args[i] != "--days" || i+1 >= len(args) {
			continue
		}
		i++
		n, valid, sure := pyx.IntStr(args[i]) // int(): whitespace and "_" separators
		if !sure {
			return keepwarm.AvNoPort("a --days value this port cannot parse like Python int()")
		}
		if valid {
			days = int(max(1, n))
		}
	}
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		return keepwarm.AvNoPort(keepwarm.McEnvWhy())
	}
	rep := mcCompactAdvice(e, days)
	var out strings.Builder
	if settings.ContainsStr(args, "--json") {
		out.WriteString(quality.JsonDumpsIndent(rep.Obj, true) + "\n")
	} else {
		mcAdviceText(rep, days, func(s string) { out.WriteString(s + "\n") })
	}
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), out.String())
	return 0
}
