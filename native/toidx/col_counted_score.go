package main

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

	"github.com/valyala/fastjson"
)

// colCtdTurn is one walk turn: (datetime, raw model, prompt tokens,
// (write, 1h, 5m, read)); prompt and cache class are both None or both set.
type colCtdTurn struct {
	us        int64
	model     string
	modelOK   bool // a str model (exact_card resolves nothing for other types)
	prompt    int64
	hasPrompt bool
	cc        [4]int64
}

// colCtdCoverage is measure._COUNTED_COVERAGE_KEYS, in order.
var colCtdCoverage = [9]string{"oneshot_unpriced_credit_tokens", "oneshot_unpriced_debit_tokens",
	"reread_unpriced_credit_tokens", "reread_unpriced_debit_tokens", "priced_oneshot_events",
	"priced_reread_turns", "oneshot_class_events", "oneshot_floor_events", "oneshot_floor_tokens"}

const (
	ctdOneshotCredit = iota
	ctdOneshotDebit
	ctdRereadCredit
	ctdRereadDebit
	ctdPricedOneshot
	ctdPricedReread
	ctdClassEvents
	ctdFloorEvents
	ctdFloorTokens
)

// colCtdScore is the dict _counted_score_detail returns (the derived
// _counted_coverage_totals fields are never stored, so they are left out),
// plus the scope / resolved_agent keys the session pass adds.
type colCtdScore struct {
	cov          [9]int64
	oneshotUSD   float64
	classPremium float64
	rereadTokens int64
	rereadUSD    float64
	turnsCounted int64
	observed     bool
	missTurns    int64
	missPremium  float64
	scope        string // "" = key absent (score.get("scope", "parent"))
	agent        string
	hasAgent     bool
}

// ---- timestamps -------------------------------------------------------------------

// colCtdEventUTC is _counted_event_utc(ts): fromisoformat(str(ts) with "Z"
// replaced) converted to naive UTC; ok=false is None.
func colCtdEventUTC(ts any) (int64, bool) {
	switch x := ts.(type) {
	case nil:
		return 0, false // str(None) = "None"
	case string:
		return colCtdParseISO(x)
	}
	colFail("counted_event_timestamp_type") // str() of a number may parse as a basic ISO date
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
	colFail("counted_event_timestamp_type")
	return ""
}

func colCtdDigits(s string, i, n int) (int, bool) {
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

// colCtdParseISO is timestamp_cache.parse for a str: CPython 3.11+
// fromisoformat for "YYYY-MM-DD[(T| )HH:MM[:SS[.f+]]][+HH:MM[:SS]|-HH:MM[:SS]]"
// (Z already means +00:00). A string Python surely rejects is None; any other
// shape hands off.
func colCtdParseISO(raw string) (int64, bool) {
	s := strings.ReplaceAll(raw, "Z", "+00:00")
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false // fromisoformat needs a leading year digit
	}
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		colFail("counted_event_timestamp_format")
	}
	y, ok1 := colCtdDigits(s, 0, 4)
	mo, ok2 := colCtdDigits(s, 5, 2)
	d, ok3 := colCtdDigits(s, 8, 2)
	if !ok1 || !ok2 || !ok3 {
		colFail("counted_event_timestamp_format")
	}
	h, mi, sec, us := 0, 0, 0, 0
	rest := ""
	if len(s) > 10 {
		if s[10] != 'T' && s[10] != ' ' {
			colFail("counted_event_timestamp_format")
		}
		t := s[11:]
		var okH, okM bool
		h, okH = colCtdDigits(t, 0, 2)
		if !okH || len(t) < 5 || t[2] != ':' {
			colFail("counted_event_timestamp_format")
		}
		mi, okM = colCtdDigits(t, 3, 2)
		if !okM {
			colFail("counted_event_timestamp_format")
		}
		i := 5
		if i < len(t) && t[i] == ':' {
			v, ok := colCtdDigits(t, 6, 2)
			if !ok {
				colFail("counted_event_timestamp_format")
			}
			sec = v
			i = 8
			if i < len(t) && t[i] == '.' {
				n := 0
				for i+1+n < len(t) && t[i+1+n] >= '0' && t[i+1+n] <= '9' {
					n++
				}
				if n == 0 {
					colFail("counted_event_timestamp_format")
				}
				take := min(n, 6)
				us, _ = colCtdDigits(t, i+1, take)
				for k := take; k < 6; k++ {
					us *= 10
				}
				i += 1 + n
			}
		}
		rest = t[i:]
	}
	off := 0
	aware := rest != ""
	if aware {
		if len(rest) != 6 && len(rest) != 9 || (rest[0] != '+' && rest[0] != '-') || rest[3] != ':' {
			colFail("counted_event_timestamp_format")
		}
		hh, ok1 := colCtdDigits(rest, 1, 2)
		mm, ok2 := colCtdDigits(rest, 4, 2)
		ss := 0
		ok3 := true
		if len(rest) == 9 {
			if rest[6] != ':' {
				colFail("counted_event_timestamp_format")
			}
			ss, ok3 = colCtdDigits(rest, 7, 2)
		}
		if !ok1 || !ok2 || !ok3 || hh > 23 || mm > 59 || ss > 59 {
			colFail("counted_event_timestamp_format")
		}
		off = hh*3600 + mm*60 + ss
		if rest[0] == '-' {
			off = -off
		}
	}
	if h == 24 {
		colFail("counted_event_timestamp_hour_24")
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || h > 23 || mi > 59 || sec > 59 {
		return 0, false // ValueError
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if wall.Day() != d {
		return 0, false // day is out of range for month
	}
	t := wall.Unix()
	if aware {
		return (t-int64(off))*1_000_000 + int64(us), true
	}
	utc, ok := colCtdLocalToUTC(t)
	if !ok {
		colFail("counted_event_timestamp_localtime_range")
	}
	return utc*1_000_000 + int64(us), true
}

// colCtdLocal is CPython's local(u) (_datetimemodule.c): the local wall time
// of Unix second u, read back as if it were UTC. ok=false where Windows
// localtime fails. A TZ the C runtime reads itself is followed (colTZWall).
func colCtdLocal(u int64) (int64, bool) {
	if u < 0 || u > 32536850399 {
		return 0, false
	}
	if wall := colTZWall(os.LookupEnv("TZ")); wall != nil {
		return wall(u), true
	}
	t := time.Unix(u, 0).In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC).Unix(), true
}

// colCtdLocalToSeconds is CPython's local_to_seconds(..., fold) with the
// naive wall time t given as seconds since 1970 read as UTC.
func colCtdLocalToSeconds(t int64, fold bool) (int64, bool) {
	lt, ok := colCtdLocal(t)
	if !ok {
		return 0, false
	}
	a := lt - t
	u1 := t - a
	t1, ok := colCtdLocal(u1)
	if !ok {
		return 0, false
	}
	var b int64
	if t1 == t {
		u2 := u1 - 86400
		if fold {
			u2 = u1 + 86400
		}
		lt2, ok := colCtdLocal(u2)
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
	t2, ok := colCtdLocal(u2)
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

// colCtdLocalToUTC is naive.astimezone(timezone.utc) for a naive local wall
// time t (fold=0): CPython's local_timezone_from_local, then the UTC offset
// at that instant. Result: UTC seconds.
func colCtdLocalToUTC(t int64) (int64, bool) {
	seconds, ok := colCtdLocalToSeconds(t, false)
	if !ok {
		return 0, false
	}
	seconds2, ok := colCtdLocalToSeconds(t, true)
	if !ok {
		return 0, false
	}
	if seconds2 != seconds && seconds2 < seconds { // (seconds2 > seconds) == fold(0)
		seconds = seconds2
	}
	local, ok := colCtdLocal(seconds)
	if !ok {
		return 0, false
	}
	return t - (local - seconds), true
}

// colCtdISO is datetime.isoformat() of a naive time.
func colCtdISO(us int64) string {
	t := time.UnixMicro(us).UTC()
	s := t.Format("2006-01-02T15:04:05")
	if f := us - colFloorDiv(us, 1_000_000)*1_000_000; f != 0 {
		s += "." + leftPad6(int(f))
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
func colCtdOneshotRate(card map[string]float64, t colCtdTurn) (float64, string) {
	rate, ok := colCtdCardRate(card, "input")
	if !ok || rate < 0 {
		return 0, ""
	}
	write, ok := colCtdCardRate(card, "cache_write")
	if !ok || write <= rate {
		return rate, "exact"
	}
	if t.hasPrompt { // cache_class is a non-empty tuple
		written, oneHour, read := t.cc[0], t.cc[1], t.cc[3]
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
func colCtdIsRebuild(t colCtdTurn, tokens int64, first colCtdTurn) bool {
	if !t.hasPrompt {
		return false
	}
	written, read := t.cc[0], t.cc[3]
	size := tokens
	if size < 0 {
		size = -size
	}
	if written <= 0 || size <= 0 || written < size {
		return false
	}
	if !first.hasPrompt { // context (t.prompt) is set with the class
		return read == 0
	}
	removal := first.prompt
	return removal > 0 && t.prompt >= removal && float64(read) < float64(removal)*0.97
}

// colCtdRereadRate is counted_pricing_v5.reread_turn_rate: ok=false is a
// None (or unusable) rate.
func colCtdRereadRate(card map[string]float64, t colCtdTurn, tokens int64, first colCtdTurn) (rate float64, ok, miss bool) {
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

func colCtdCard(t colCtdTurn, tables upsPriceTables) map[string]float64 {
	if !t.modelOK {
		return nil
	}
	var prompt *int64
	if t.hasPrompt {
		p := t.prompt
		prompt = &p
	}
	return upsExactCard(t.model, tables, prompt)
}

// colCtdBisectRight is bisect.bisect_right(times, x).
func colCtdBisectRight(turns []colCtdTurn, x int64) int {
	return sort.Search(len(turns), func(i int) bool { return turns[i].us > x })
}

// colCtdScoreDetail is _counted_score_detail(turns, compacts, ev_dt, tokens,
// tier_data, oneshot_floor_only).
func colCtdScoreDetail(turns []colCtdTurn, compacts []int64, ev int64, tokens int64, tables upsPriceTables, floorOnly bool) colCtdScore {
	var out colCtdScore
	first := colCtdBisectRight(turns, ev)
	end := len(turns)
	for _, c := range compacts {
		if c > ev {
			// bisect_left(times, boundary); `if boundary` is always true for a datetime
			end = sort.Search(len(turns), func(i int) bool { return turns[i].us >= c })
			break
		}
	}
	absTok := tokens
	if absTok < 0 {
		absTok = -absTok
	}
	for i := first; i < end; i++ {
		out.observed = true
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
				out.cov[ctdPricedOneshot]++
			} else {
				out.rereadUSD += float64(tokens) * rate / 1e6
				out.cov[ctdPricedReread]++
			}
			switch basis {
			case "class":
				out.cov[ctdClassEvents]++
				out.classPremium += float64(tokens) * (rate - card["input"]) / 1e6
			case "floor":
				out.cov[ctdFloorEvents]++
				out.cov[ctdFloorTokens] += absTok
			}
			continue
		}
		k := ctdRereadCredit
		if oneshot {
			k = ctdOneshotCredit
		}
		if tokens < 0 {
			k++
		}
		out.cov[k] += absTok
	}
	return out
}

// ---- mod compaction booking -----------------------------------------------------

type colCtdModFeature struct {
	action string // "clean" / "clean-first"
	ttl    any    // receipt ttl_kind (str or None)
}

// colCtdModFeatures is mod_compaction_booking.event_features(conn): {} on any error.
func colCtdModFeatures(db *sqlDB) map[string]colCtdModFeature {
	has, err := db.queryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='mod_action_receipts'")
	if err != nil {
		return map[string]colCtdModFeature{}
	}
	join, ttl := "", "NULL"
	if has != nil {
		join, ttl = "LEFT JOIN mod_action_receipts r ON r.compression_event_id=c.id", "r.ttl_kind"
	}
	rows, err := db.query("SELECT c.id,c.feature," + ttl + " FROM compression_events c " + join +
		" WHERE c.feature IN ('mod_clean','mod_clean_first')")
	if err != nil {
		return map[string]colCtdModFeature{}
	}
	out := map[string]colCtdModFeature{}
	for _, r := range rows {
		id, ok := r[0].(int64)
		if !ok {
			colFail("counted_mod_feature_id_type")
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
func colCtdAdjustScore(f colCtdModFeature, turns []colCtdTurn, ev int64, tokens int64, tables upsPriceTables, score colCtdScore) colCtdScore {
	if !score.observed {
		return score
	}
	first := colCtdBisectRight(turns, ev)
	if first >= len(turns) {
		return score
	}
	turn := turns[first]
	card := colCtdCard(turn, tables)
	for _, k := range []int{ctdOneshotCredit, ctdOneshotDebit, ctdPricedOneshot, ctdClassEvents, ctdFloorEvents, ctdFloorTokens} {
		score.cov[k] = 0
	}
	score.oneshotUSD = 0
	score.classPremium = 0
	score.rereadTokens += tokens
	score.turnsCounted++
	if rate, ok := colCtdCardRate(card, "cache_read"); ok && rate >= 0 && len(card) > 0 {
		score.rereadUSD += float64(tokens) * rate / 1e6
		score.cov[ctdPricedReread]++
	} else {
		score.cov[ctdRereadCredit] += tokens
	}
	ttl, _ := f.ttl.(string)
	observedWrite := turn.hasPrompt && ((ttl == "1h" && turn.cc[1] > 0) || (ttl == "5m" && turn.cc[2] > 0))
	if f.action == "clean-first" && observedWrite {
		key := "cache_write"
		if ttl == "1h" {
			key = "cache_write_1h"
		}
		if rate, ok := colCtdCardRate(card, key); ok && rate >= 0 && len(card) > 0 {
			score.rereadUSD += float64(tokens) * rate / 1e6
		} else {
			score.cov[ctdRereadCredit] += tokens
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
	colCtdMediaDimsRx = lazyPy(`\b(\d{2,5})x(\d{2,5})\b`, 0)
	colCtdMediaToolRx = lazyPy(`^replaced (\S+) \(`, 0)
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
	if st.Size() > largeBytes {
		if f, err = colTSOpenIndexed(path); err != nil { // open_transcript reads the transcript index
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
	idKey := func(v val) (string, bool) {
		if isNone(v) {
			return "n", true
		}
		if !isStr(v) {
			colFail("counted_media_tool_id_type")
		}
		return "s:" + strVal(v), true
	}
	var out []colCtdMedia
	var p fastjson.Parser
	var sm surMasker // a stand-in only meets tool names here, compared with stored text
	rerr := rawTranscriptLines(f, func(line []byte) {
		if !strings.Contains(string(line), `"tool_use"`) && !strings.Contains(string(line), `"tool_result"`) {
			return
		}
		d, ok := countedParse(&p, line, &sm)
		if !ok {
			return
		}
		var content val
		if isObj(d) {
			if msg := get(d, "message"); isObj(msg) {
				content = get(msg, "content")
			}
		}
		if !isArr(content) {
			return
		}
		tsDone, tsOK := false, false
		var tsUS int64
		for _, block := range items(content) {
			if !isObj(block) {
				continue
			}
			bt := get(block, "type")
			if strEq(bt, "tool_use") {
				name := ""
				if nv := get(block, "name"); truthy(nv) {
					if !isStr(nv) {
						colFail("counted_media_tool_name_type")
					}
					name = strVal(nv)
				}
				matched := false
				for _, g := range colCtdMediaGlobs {
					if colFnmatchCase(name, g) {
						matched = true
						break
					}
				}
				if matched {
					k, _ := idKey(get(block, "id"))
					names[k] = name
				}
				continue
			}
			if !strEq(bt, "tool_result") {
				continue
			}
			k, _ := idKey(get(block, "tool_use_id"))
			tool, in := names[k]
			if !in {
				continue
			}
			if !tsDone {
				tsDone = true
				if ts := get(d, "timestamp"); isStr(ts) {
					var sec int64
					sec, _, tsOK = countedTS(ts)
					tsUS = sec * 1_000_000
				}
			}
			if !tsOK {
				continue
			}
			body := get(block, "content")
			parts := []*fastjson.Value{body}
			if isArr(body) {
				parts = items(body)
			}
			has := false
			var text strings.Builder
			for _, part := range parts {
				if isStr(part) {
					text.WriteString(strVal(part))
				} else if isObj(part) {
					pt := get(part, "type")
					if isStr(pt) && (strVal(pt) == "image" || strVal(pt) == "document" || strVal(pt) == "audio" || strVal(pt) == "video") {
						has = true
					} else if tv := get(part, "text"); isStr(tv) {
						text.WriteString(strVal(tv))
					}
				}
			}
			joined := text.String()
			r := colCtdMedia{us: tsUS, tool: tool, hasMedia: has, textChars: utf8.RuneCountInString(joined),
				archived: strings.Contains(joined, "Full result archived")}
			if m := reSearch(colCtdMediaDimsRx(), joined); m != nil {
				g1, _, _, _ := pyreGroup(m, 1)
				g2, _, _, _ := pyreGroup(m, 2)
				w, ok1 := colCtdAtoiASCII(g1)
				h, ok2 := colCtdAtoiASCII(g2)
				if !ok1 || !ok2 {
					colFail("counted_media_dims_digits") // \d matched a non-ASCII digit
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
		colFail("counted_media_detail_type")
	}
	tool := ""
	if m := reMatch(colCtdMediaToolRx(), text); m != nil {
		tool, _, _, _ = pyreGroup(m, 1)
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
