package ledger

// col_counted_score.go (P5a): pricing of one counted removal. Ports of
// savings.py: _counted_event_utc (69-75, with timestamp_cache.parse),
// _claude_image_tokens (83-96), _counted_media_results (99-154),
// _counted_media_net_tokens (157-186), _counted_oneshot_rate (290-317),
// _counted_score_detail (320-365); counted_pricing_v5.reread_turn_rate
// (67-83); counted_position.is_rebuild (4-20); mod_compaction_booking
// event_features (266-276) and adjust_score (231-263).
//
// Times are naive UTC datetimes held as Unix microseconds.

import (
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

// ColCtdTurn is one walk turn: (datetime, raw model, prompt tokens,
// (write, 1h, 5m, read)); prompt and cache class are both None or both set.
type ColCtdTurn struct {
	Us        int64
	model     string
	modelOK   bool // a str model (exact_card resolves nothing for other types)
	prompt    int64
	HasPrompt bool
	Cc        [4]int64
}

// ColCtdCoverage is measure._COUNTED_COVERAGE_KEYS, in order.
var ColCtdCoverage = [9]string{"oneshot_unpriced_credit_tokens", "oneshot_unpriced_debit_tokens",
	"reread_unpriced_credit_tokens", "reread_unpriced_debit_tokens", "priced_oneshot_events",
	"priced_reread_turns", "oneshot_class_events", "oneshot_floor_events", "oneshot_floor_tokens"}

const (
	CtdOneshotCredit = iota
	CtdOneshotDebit
	CtdRereadCredit
	CtdRereadDebit
	CtdPricedOneshot
	CtdPricedReread
	ctdClassEvents
	CtdFloorEvents
	CtdFloorTokens
)

// colCtdScore is the dict _counted_score_detail returns (the derived
// _counted_coverage_totals fields are never stored, so they are left out),
// plus the scope / resolved_agent keys the session pass adds.
type colCtdScore struct {
	Cov          [9]int64
	oneshotUSD   float64
	classPremium float64
	rereadTokens int64
	RereadUSD    float64
	turnsCounted int64
	Observed     bool
	missTurns    int64
	missPremium  float64
	scope        string // "" = key absent (score.get("scope", "parent"))
	agent        string
	hasAgent     bool
}

// ---- timestamps -------------------------------------------------------------------

// ColCtdEventUTC is _counted_event_utc(ts): fromisoformat(str(ts) with "Z"
// replaced) converted to naive UTC; ok=false is None.
func ColCtdEventUTC(ts any) (int64, bool) {
	switch x := ts.(type) {
	case nil:
		return 0, false // str(None) = "None"
	case string:
		return ColCtdParseISO(x)
	}
	store.ColFail("counted_event_timestamp_type") // str() of a number may parse as a basic ISO date
	return 0, false
}

// colCtdStrTS is str(ts) for sorting events.
func colCtdStrTS(ts any) string {
	switch x := ts.(type) {
	case nil:
		return "None"
	case string:
		return x
	}
	store.ColFail("counted_event_timestamp_type")
	return ""
}

func ColCtdDigits(s string, i, n int) (int, bool) {
	if i+n > len(s) {
		return 0, false
	}
	v := 0
	for k := i; k < i+n; k++ {
		if s[k] < '0' || s[k] > '9' {
			return 0, false
		}
		v = v*10 + int(s[k]-'0')
	}
	return v, true
}

// ColCtdParseISO is timestamp_cache.parse for a str: CPython 3.11+
// fromisoformat for "YYYY-MM-DD[(T| )HH:MM[:SS[.f+]]][+HH:MM[:SS]|-HH:MM[:SS]]"
// (Z already means +00:00). A string Python surely rejects is None; any other
// shape hands off.
func ColCtdParseISO(raw string) (int64, bool) {
	d, ok := colISOParse(strings.ReplaceAll(raw, "Z", "+00:00"), "counted_event_timestamp")
	if !ok {
		return 0, false // ValueError
	}
	if d.Aware {
		return d.UtcUS(), true
	}
	sec := keepwarm.ColFloorDiv(d.WallUS, 1_000_000)
	utc, ok := ColCtdLocalToUTC(sec)
	if !ok {
		store.ColFail("counted_event_timestamp_localtime_range")
	}
	return utc*1_000_000 + (d.WallUS - sec*1_000_000), true
}

// ColCtdLocal is CPython's local(u) (_datetimemodule.c): the local wall time
// of Unix second u, read back as if it were UTC. ok=false where Windows
// localtime fails. A TZ the C runtime reads itself is followed (platform.ColTZWall).
func ColCtdLocal(u int64) (int64, bool) {
	if u < 0 || u > 32536850399 {
		return 0, false
	}
	if wall := platform.ColTZWall(os.LookupEnv("TZ")); wall != nil {
		return wall(u), true
	}
	t := time.Unix(u, 0).In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC).Unix(), true
}

// ColCtdLocalToSeconds is CPython's local_to_seconds(..., fold) with the
// naive wall time t given as seconds since 1970 read as UTC.
func ColCtdLocalToSeconds(t int64, fold bool) (int64, bool) {
	lt, ok := ColCtdLocal(t)
	if !ok {
		return 0, false
	}
	a := lt - t
	u1 := t - a
	t1, ok := ColCtdLocal(u1)
	if !ok {
		return 0, false
	}
	var b int64
	if t1 == t {
		u2 := u1 - 86400
		if fold {
			u2 = u1 + 86400
		}
		lt2, ok := ColCtdLocal(u2)
		if !ok {
			return 0, false
		}
		b = lt2 - u2
		if a == b {
			return u1, true
		}
	} else {
		b = t1 - u1
	}
	u2 := t - b
	t2, ok := ColCtdLocal(u2)
	if !ok {
		return 0, false
	}
	if t2 == t {
		return u2, true
	}
	if t1 == t {
		return u1, true
	}
	if fold {
		return min(u1, u2), true
	}
	return max(u1, u2), true
}

// ColCtdLocalToUTC is naive.astimezone(timezone.utc) for a naive local wall
// time t (fold=0): CPython's local_timezone_from_local, then the UTC offset
// at that instant. Result: UTC seconds.
func ColCtdLocalToUTC(t int64) (int64, bool) {
	seconds, ok := ColCtdLocalToSeconds(t, false)
	if !ok {
		return 0, false
	}
	seconds2, ok := ColCtdLocalToSeconds(t, true)
	if !ok {
		return 0, false
	}
	if seconds2 != seconds && seconds2 < seconds { // (seconds2 > seconds) == fold(0)
		seconds = seconds2
	}
	local, ok := ColCtdLocal(seconds)
	if !ok {
		return 0, false
	}
	return t - (local - seconds), true
}

// ColCtdISO is datetime.isoformat() of a naive time.
func ColCtdISO(us int64) string {
	t := time.UnixMicro(us).UTC()
	s := t.Format("2006-01-02T15:04:05")
	if f := us - keepwarm.ColFloorDiv(us, 1_000_000)*1_000_000; f != 0 {
		s += "." + pyx.LeftPad6(int(f))
	}
	return s
}

// ---- rates ------------------------------------------------------------------------

func colCtdFinite(v float64) bool { return !math.IsInf(v, 0) && !math.IsNaN(v) }

// colCtdCardRate is card.get(key) as a usable number (finite; >= 0 is the
// caller's test).
func colCtdCardRate(card map[string]float64, key string) (float64, bool) {
	if card == nil {
		return 0, false
	}
	v, ok := card[key]
	return v, ok && colCtdFinite(v)
}

// colCtdOneshotRate is _counted_oneshot_rate(card, cache_class): basis "" is None.
func colCtdOneshotRate(card map[string]float64, t ColCtdTurn) (float64, string) {
	rate, ok := colCtdCardRate(card, "input")
	if !ok || rate < 0 {
		return 0, ""
	}
	write, ok := colCtdCardRate(card, "cache_write")
	if !ok || write <= rate {
		return rate, "exact"
	}
	if t.HasPrompt { // cache_class is a non-empty tuple
		written, oneHour, read := t.Cc[0], t.Cc[1], t.Cc[3]
		if written > 0 {
			write1h, has := card["cache_write_1h"]
			if !has {
				write1h = write
			}
			share := math.Min(1.0, math.Max(0.0, float64(oneHour)/float64(written)))
			return share*write1h + (1.0-share)*write, "class"
		}
		if written == 0 && read == 0 {
			return rate, "exact"
		}
	}
	return rate, "floor"
}

// colCtdIsRebuild is counted_position.is_rebuild(cache_class, tokens, context, removal_context).
func colCtdIsRebuild(t ColCtdTurn, tokens int64, first ColCtdTurn) bool {
	if !t.HasPrompt {
		return false
	}
	written, read := t.Cc[0], t.Cc[3]
	size := tokens
	if size < 0 {
		size = -size
	}
	if written <= 0 || size <= 0 || written < size {
		return false
	}
	if !first.HasPrompt { // context (t.prompt) is set with the class
		return read == 0
	}
	removal := first.prompt
	return removal > 0 && t.prompt >= removal && float64(read) < float64(removal)*0.97
}

// colCtdRereadRate is counted_pricing_v5.reread_turn_rate: ok=false is a
// None (or unusable) rate.
func colCtdRereadRate(card map[string]float64, t ColCtdTurn, tokens int64, first ColCtdTurn) (rate float64, ok, miss bool) {
	base, has := colCtdCardRate(card, "cache_read")
	if !has || base < 0 {
		if card != nil {
			if v, in := card["cache_read"]; in {
				return v, false, false // a non-finite or negative base: unpriced
			}
		}
		return 0, false, false
	}
	if !colCtdIsRebuild(t, tokens, first) {
		return base, true, false
	}
	r, basis := colCtdOneshotRate(card, t)
	if (basis != "class" && basis != "exact") || !colCtdFinite(r) || r < base {
		return base, true, false
	}
	return r, true, true
}

// ColCtdCarryRate is lean_resume_carry._carry_rate: the $/MTok that context avoided since
// a request of firstCtx tokens would have cost in a later request with this cache class
// (written, 1h share, 5m share, read) and ctx tokens. A cache read, or a write where that
// request wrote the conversation again (a pause over the cache lifetime, a model switch).
// card has a cache_read rate.
func ColCtdCarryRate(card map[string]float64, class [4]int64, ctx, firstCtx int64) float64 {
	rate, _, _ := colCtdRereadRate(card, ColCtdTurn{prompt: ctx, HasPrompt: true, Cc: class},
		max(1, firstCtx-class[3]), ColCtdTurn{prompt: firstCtx, HasPrompt: true})
	return rate
}

func colCtdCard(t ColCtdTurn, tables dbcore.UpsPriceTables) map[string]float64 {
	if !t.modelOK {
		return nil
	}
	var prompt *int64
	if t.HasPrompt {
		p := t.prompt
		prompt = &p
	}
	return dbcore.UpsExactCard(t.model, tables, prompt)
}

// colCtdBisectRight is bisect.bisect_right(times, x).
func colCtdBisectRight(turns []ColCtdTurn, x int64) int {
	return sort.Search(len(turns), func(i int) bool { return turns[i].Us > x })
}

// ColCtdScoreDetail is _counted_score_detail(turns, compacts, ev_dt, tokens,
// tier_data, oneshot_floor_only).
func ColCtdScoreDetail(turns []ColCtdTurn, compacts []int64, ev int64, tokens int64, tables dbcore.UpsPriceTables, floorOnly bool) colCtdScore {
	var out colCtdScore
	first := colCtdBisectRight(turns, ev)
	end := len(turns)
	for _, c := range compacts {
		if c > ev {
			// bisect_left(times, boundary); `if boundary` is always true for a datetime
			end = sort.Search(len(turns), func(i int) bool { return turns[i].Us >= c })
			break
		}
	}
	absTok := tokens
	if absTok < 0 {
		absTok = -absTok
	}
	for i := first; i < end; i++ {
		out.Observed = true
		card := colCtdCard(turns[i], tables)
		oneshot := i == first
		var rate float64
		var priced bool
		basis := ""
		if oneshot {
			rate, basis = colCtdOneshotRate(card, turns[i])
			if floorOnly && basis == "class" {
				rate, basis = card["input"], "floor"
			}
			priced = basis != "" && colCtdFinite(rate) && rate >= 0
		} else {
			var ok, miss bool
			rate, ok, miss = colCtdRereadRate(card, turns[i], tokens, turns[first])
			out.rereadTokens += tokens
			out.turnsCounted++
			if miss {
				out.missTurns++
				out.missPremium += float64(tokens) * (rate - card["cache_read"]) / 1e6
			}
			priced = ok && colCtdFinite(rate) && rate >= 0
		}
		if priced {
			if oneshot {
				out.oneshotUSD += float64(tokens) * rate / 1e6
				out.Cov[CtdPricedOneshot]++
			} else {
				out.RereadUSD += float64(tokens) * rate / 1e6
				out.Cov[CtdPricedReread]++
			}
			switch basis {
			case "class":
				out.Cov[ctdClassEvents]++
				out.classPremium += float64(tokens) * (rate - card["input"]) / 1e6
			case "floor":
				out.Cov[CtdFloorEvents]++
				out.Cov[CtdFloorTokens] += absTok
			}
			continue
		}
		k := CtdRereadCredit
		if oneshot {
			k = CtdOneshotCredit
		}
		if tokens < 0 {
			k++
		}
		out.Cov[k] += absTok
	}
	return out
}

// ---- mod compaction booking -----------------------------------------------------

type colCtdModFeature struct {
	action string // "clean" / "clean-first"
	ttl    any    // receipt ttl_kind (str or None)
}

// colCtdModFeatures is mod_compaction_booking.event_features(conn): {} on any error.
func colCtdModFeatures(db *platform.SQLDB) map[string]colCtdModFeature {
	has, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='mod_action_receipts'")
	if err != nil {
		return map[string]colCtdModFeature{}
	}
	join, ttl := "", "NULL"
	if has != nil {
		join, ttl = "LEFT JOIN mod_action_receipts r ON r.compression_event_id=c.id", "r.ttl_kind"
	}
	rows, err := db.Query("SELECT c.id,c.feature," + ttl + " FROM compression_events c " + join +
		" WHERE c.feature IN ('mod_clean','mod_clean_first')")
	if err != nil {
		return map[string]colCtdModFeature{}
	}
	out := map[string]colCtdModFeature{}
	for _, r := range rows {
		id, ok := r[0].(int64)
		if !ok {
			store.ColFail("counted_mod_feature_id_type")
		}
		action := "clean"
		if r[1] == "mod_clean_first" {
			action = "clean-first"
		}
		out["ce:"+strconv.FormatInt(id, 10)] = colCtdModFeature{action, r[2]}
	}
	return out
}

// colCtdAdjustScore is mod_compaction_booking.adjust_score.
func colCtdAdjustScore(f colCtdModFeature, turns []ColCtdTurn, ev int64, tokens int64, tables dbcore.UpsPriceTables, score colCtdScore) colCtdScore {
	if !score.Observed {
		return score
	}
	first := colCtdBisectRight(turns, ev)
	if first >= len(turns) {
		return score
	}
	turn := turns[first]
	card := colCtdCard(turn, tables)
	for _, k := range []int{CtdOneshotCredit, CtdOneshotDebit, CtdPricedOneshot, ctdClassEvents, CtdFloorEvents, CtdFloorTokens} {
		score.Cov[k] = 0
	}
	score.oneshotUSD = 0
	score.classPremium = 0
	score.rereadTokens += tokens
	score.turnsCounted++
	if rate, ok := colCtdCardRate(card, "cache_read"); ok && rate >= 0 && len(card) > 0 {
		score.RereadUSD += float64(tokens) * rate / 1e6
		score.Cov[CtdPricedReread]++
	} else {
		score.Cov[CtdRereadCredit] += tokens
	}
	ttl, _ := f.ttl.(string)
	observedWrite := turn.HasPrompt && ((ttl == "1h" && turn.Cc[1] > 0) || (ttl == "5m" && turn.Cc[2] > 0))
	if f.action == "clean-first" && observedWrite {
		key := "cache_write"
		if ttl == "1h" {
			key = "cache_write_1h"
		}
		if rate, ok := colCtdCardRate(card, key); ok && rate >= 0 && len(card) > 0 {
			score.RereadUSD += float64(tokens) * rate / 1e6
		} else {
			score.Cov[CtdRereadCredit] += tokens
		}
	}
	return score
}

// ---- media archives -------------------------------------------------------------

type colCtdMedia struct {
	us        int64
	tool      string
	hasMedia  bool
	textChars int
	w, h      int64
	hasDims   bool
	archived  bool
}

var (
	colCtdMediaDimsRx = pyx.LazyPy(`\b(\d{2,5})x(\d{2,5})\b`, 0)
	colCtdMediaToolRx = pyx.LazyPy(`^replaced (\S+) \(`, 0)
	colCtdMediaGlobs  = []string{"*claude-in-chrome__computer*", "*computer_use__*", "*[Ss]creenshot*"}
)

// colCtdImageTokens is _claude_image_tokens(width, height).
func colCtdImageTokens(w, h int64) int64 {
	fw, fh := float64(w), float64(h)
	if fw <= 0 || fh <= 0 {
		return 0
	}
	scale := math.Min(1.0, math.Min(1568.0/math.Max(fw, fh), math.Sqrt(1_150_000.0/(fw*fh))))
	return int64((fw * scale) * (fh * scale) / 750)
}

// colCtdMediaResults is _counted_media_results(path).
func colCtdMediaResults(path string) []colCtdMedia {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	var f io.ReadCloser
	if st.Size() > transcript.LargeBytes {
		if f, err = quality.ColTSOpenIndexed(path); err != nil { // open_transcript reads the transcript index
			return nil
		}
	} else {
		of, err := os.Open(path)
		if err != nil || st.IsDir() {
			if of != nil {
				of.Close()
			}
			return nil
		}
		f = of
	}
	defer f.Close()
	names := map[string]string{} // "s:"+id / "n" (None) -> tool name
	idKey := func(v pyx.Val) (string, bool) {
		if pyx.IsNone(v) {
			return "n", true
		}
		if !pyx.IsStr(v) {
			store.ColFail("counted_media_tool_id_type")
		}
		return "s:" + pyx.StrVal(v), true
	}
	var out []colCtdMedia
	var p fastjson.Parser
	var sm pyx.SurMasker // a stand-in only meets tool names here, compared with stored text
	rerr := transcript.RawTranscriptLines(f, func(line []byte) {
		if !strings.Contains(string(line), `"tool_use"`) && !strings.Contains(string(line), `"tool_result"`) {
			return
		}
		d, ok := transcript.CountedParse(&p, line, &sm)
		if !ok {
			return
		}
		var content pyx.Val
		if pyx.IsObj(d) {
			if msg := pyx.Get(d, "message"); pyx.IsObj(msg) {
				content = pyx.Get(msg, "content")
			}
		}
		if !pyx.IsArr(content) {
			return
		}
		tsDone, tsOK := false, false
		var tsUS int64
		for _, block := range pyx.Items(content) {
			if !pyx.IsObj(block) {
				continue
			}
			bt := pyx.Get(block, "type")
			if pyx.StrEq(bt, "tool_use") {
				name := ""
				if nv := pyx.Get(block, "name"); pyx.Truthy(nv) {
					if !pyx.IsStr(nv) {
						store.ColFail("counted_media_tool_name_type")
					}
					name = pyx.StrVal(nv)
				}
				matched := false
				for _, g := range colCtdMediaGlobs {
					if ColFnmatchCase(name, g) {
						matched = true
						break
					}
				}
				if matched {
					k, _ := idKey(pyx.Get(block, "id"))
					names[k] = name
				}
				continue
			}
			if !pyx.StrEq(bt, "tool_result") {
				continue
			}
			k, _ := idKey(pyx.Get(block, "tool_use_id"))
			tool, in := names[k]
			if !in {
				continue
			}
			if !tsDone {
				tsDone = true
				if ts := pyx.Get(d, "timestamp"); pyx.IsStr(ts) {
					var sec int64
					sec, _, tsOK = transcript.CountedTS(ts)
					tsUS = sec * 1_000_000
				}
			}
			if !tsOK {
				continue
			}
			body := pyx.Get(block, "content")
			parts := []*fastjson.Value{body}
			if pyx.IsArr(body) {
				parts = pyx.Items(body)
			}
			has := false
			var text strings.Builder
			for _, part := range parts {
				if pyx.IsStr(part) {
					text.WriteString(pyx.StrVal(part))
				} else if pyx.IsObj(part) {
					pt := pyx.Get(part, "type")
					if pyx.IsStr(pt) && (pyx.StrVal(pt) == "image" || pyx.StrVal(pt) == "document" || pyx.StrVal(pt) == "audio" || pyx.StrVal(pt) == "video") {
						has = true
					} else if tv := pyx.Get(part, "text"); pyx.IsStr(tv) {
						text.WriteString(pyx.StrVal(tv))
					}
				}
			}
			joined := text.String()
			r := colCtdMedia{us: tsUS, tool: tool, hasMedia: has, textChars: utf8.RuneCountInString(joined),
				archived: strings.Contains(joined, "Full result archived")}
			if m := pyx.ReSearch(colCtdMediaDimsRx(), joined); m != nil {
				g1, _, _, _ := pyx.PyreGroup(m, 1)
				g2, _, _, _ := pyx.PyreGroup(m, 2)
				w, ok1 := colCtdAtoiASCII(g1)
				h, ok2 := colCtdAtoiASCII(g2)
				if !ok1 || !ok2 {
					store.ColFail("counted_media_dims_digits") // \d matched a non-ASCII digit
				}
				r.w, r.h, r.hasDims = w, h, true
			}
			out = append(out, r)
		}
	})
	if rerr != nil {
		return nil // OSError while reading
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].us < out[b].us })
	return out
}

func colCtdAtoiASCII(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int64(s[i]-'0')
	}
	return n, true
}

// colCtdMediaNetTokens is _counted_media_net_tokens(results, used, ev_dt, detail).
func colCtdMediaNetTokens(results []colCtdMedia, used map[int]bool, ev int64, detail any) (int64, string) {
	text := ""
	switch x := detail.(type) {
	case nil:
	case string:
		text = x
	default:
		store.ColFail("counted_media_detail_type")
	}
	tool := ""
	if m := pyx.ReMatch(colCtdMediaToolRx(), text); m != nil {
		tool, _, _, _ = pyx.PyreGroup(m, 1)
	}
	best, bestGap := -1, int64(0)
	for i, r := range results {
		if used[i] || (tool != "" && r.tool != tool) {
			continue
		}
		gap := r.us - ev
		if gap < 0 {
			gap = -gap
		}
		if gap <= 10_000_000 && (best < 0 || gap < bestGap) {
			best, bestGap = i, gap
		}
	}
	if best < 0 {
		return 0, "media_unmatched"
	}
	used[best] = true
	r := results[best]
	if r.hasMedia || !r.archived {
		return 0, "media_kept_in_context"
	}
	if !r.hasDims {
		return 0, "media_size_unknown"
	}
	net := colCtdImageTokens(r.w, r.h) - int64((r.textChars+1)/2)
	if net > 0 {
		return net, "media_image_net"
	}
	return 0, "media_image_net"
}
