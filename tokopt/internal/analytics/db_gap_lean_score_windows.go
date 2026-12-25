//go:build windows

package analytics

// db_gap_lean_score_windows.go: the per-event score of verified_summary,
// lean_resume_carry._memo_score / _score_verified_event / _walk / _resolver, with
// compaction_survival.user_history / history / scan / for_event / Survival and
// lean_resume_threshold.window_limit / window_for / compaction_window (_scan_file, _resolved).

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbGapLeanWindowDays = 60 // compaction_survival.WINDOW_DAYS
	dbGapLeanMinAbove   = 10 // compaction_survival.MIN_ABOVE
	dbGapLeanTurnCap    = 20000
	dbGapLeanDayUS      = int64(86400) * 1_000_000
)

var dbGapLeanReceiverRe = pyx.LazyPy(`(?:^|\s)receiver=([0-9a-fA-F-]{36})(?:\s|$)`, 0)

// dbGapLeanScore is what verified_summary reads of a score.
type dbGapLeanScore struct {
	eligible           bool
	carryTokens        int64
	oneshot, carryCost float64
}

// dbGapLeanComp is one (utc stamp, preTokens) of compaction_survival.history.
type dbGapLeanComp struct {
	stamp string
	size  int64
}

// dbGapLeanScanned is lean_resume_threshold._scan's (largest, model); ok=false is its OSError.
type dbGapLeanScanned struct {
	largest int64
	model   any
	ok      bool
}

// dbGapLeanTurn is one (dt, model, ctx, cache class) of _walk.
type dbGapLeanTurn struct {
	Model any
	Ctx   int64
	class [4]int64 // tokens written, their 1h share, their 5m share, tokens read
}

// dbGapLeanClass is _cache_class(usage).
func dbGapLeanClass(u pyx.Dict) [4]int64 {
	number := func(d pyx.Dict, key string) int64 { return max(0, pyx.PtQSafeInt(collect.ColGet(d, key))) }
	written, hour := number(u, "cache_creation_input_tokens"), int64(0)
	if split, isDict := collect.ColGet(u, "cache_creation").(pyx.Dict); isDict {
		hour = min(written, number(split, "ephemeral_1h_input_tokens"))
	}
	return [4]int64{written, hour, written - hour, number(u, "cache_read_input_tokens")}
}

// DbGapLeanPrompt is _prompt_tokens(m, usage).
func DbGapLeanPrompt(u any) int64 {
	d, ok := u.(pyx.Dict)
	if !ok {
		return 0
	}
	return quality.PtQContextTokenCount(quality.PtQContextUsage(d))
}

// dbGapLeanStamp is dt.strftime("%Y-%m-%dT%H:%M:%S") of a naive microsecond time.
func dbGapLeanStamp(us int64) string {
	t := time.UnixMicro(us).UTC()
	if t.Year() < 1000 {
		pyx.Fail("db_gap_lean_year_before_1000")
	}
	return t.Format("2006-01-02T15:04:05")
}

// receiverOf is the receiver= group of the detail ("" = no match).
func dbGapLeanReceiverOf(detail string) string {
	m := pyx.ReSearch(dbGapLeanReceiverRe(), detail)
	if m == nil {
		return ""
	}
	s, _ := pyx.ModelGroup(m, 1)
	return s
}

// ---- compaction_survival ------------------------------------------------------------

// userHistory is compaction_survival.user_history(m, earliest_event_utc), once per floor.
func (g *DbGapLean) userHistory(ev int64, ok bool) []dbGapLeanComp {
	var floor *float64
	key := "none"
	if ok {
		fu := ev - (dbGapLeanWindowDays+1)*dbGapLeanDayUS
		if time.UnixMicro(fu).UTC().Year() < 1000 {
			pyx.Fail("db_gap_lean_history_floor_year")
		}
		sec := keepwarm.ColFloorDiv(fu, 1_000_000)
		if utc, ok2 := ledger.ColCtdLocalToUTC(sec); ok2 {
			f := float64(float64(utc) + float64(fu-sec*1_000_000)/1e6)
			floor = &f
			key = strconv.FormatFloat(f, 'g', -1, 64)
		}
	}
	if h, seen := g.history[key]; seen {
		return h
	}
	h := dbGapLeanHistory(filepath.Join(g.C.ClaudeDir, "projects"), floor)
	g.history[key] = h
	return h
}

// dbGapLeanHistory is history(projects_dir, floor_mtime): every main-transcript compaction
// under projects_dir/*/*.jsonl, sorted.
func dbGapLeanHistory(projects string, floor *float64) []dbGapLeanComp {
	if st, err := os.Stat(projects); err != nil || !st.IsDir() {
		return nil
	}
	ents, err := os.ReadDir(projects)
	if err != nil {
		return nil
	}
	var items []dbGapLeanComp
	for _, en := range ents {
		dir := filepath.Join(projects, en.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		subs, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range subs {
			if !strings.HasSuffix(strings.ToLower(f.Name()), ".jsonl") {
				continue
			}
			path := filepath.Join(dir, f.Name())
			if dbSvStructBenchmark(path) {
				continue
			}
			st, err := os.Stat(path)
			if err != nil {
				continue
			}
			if floor != nil && keepwarm.ColStatMtime(st) < *floor {
				continue
			}
			found, ok := dbGapLeanScanCompactionsCached(path)
			if !ok {
				continue
			}
			items = append(items, found...)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].stamp != items[j].stamp {
			return items[i].stamp < items[j].stamp
		}
		return items[i].size < items[j].size
	})
	return items
}

// dbGapLeanScanCompactionsCached is dbGapLeanScanCompactions through the build's file
// cache: the scan reads the whole transcript for a few compaction records. A scan that
// raises is not stored, so it raises again next time.
func dbGapLeanScanCompactionsCached(path string) ([]dbGapLeanComp, bool) {
	fc := ledger.DbBuildFileCache
	version := int64(transcript.ScanVerGapLean)
	size, mtime, statOK := ledger.DbFileStat(path)
	if fc == nil || !statOK {
		return dbGapLeanScanCompactions(path)
	}
	key := keepwarm.ColPathKey(path)
	if data, hit := fc.Lookup("gap-lean-compactions", version, key, size, mtime); hit {
		var rows [][2]json.RawMessage
		if json.Unmarshal(data, &rows) == nil {
			out := make([]dbGapLeanComp, 0, len(rows))
			good := true
			for _, r := range rows {
				var c dbGapLeanComp
				if json.Unmarshal(r[0], &c.stamp) != nil || json.Unmarshal(r[1], &c.size) != nil {
					good = false
					break
				}
				out = append(out, c)
			}
			if good {
				return out, true
			}
		}
	}
	out, ok := dbGapLeanScanCompactions(path)
	if !ok {
		return out, ok
	}
	if s2, m2, ok2 := ledger.DbFileStat(path); ok2 && s2 == size && m2 == mtime {
		rows := make([][2]any, len(out))
		exact := true // JSON would rewrite invalid UTF-8
		for i, c := range out {
			rows[i] = [2]any{c.stamp, c.size}
			exact = exact && utf8.ValidString(c.stamp)
		}
		if data, err := json.Marshal(rows); err == nil && exact {
			fc.Store("gap-lean-compactions", version, key, size, mtime, data)
		}
	}
	return out, ok
}

// dbGapLeanScanCompactions is compaction_survival.scan(path) (binary lines); ok=false is
// the OSError.
func dbGapLeanScanCompactions(path string) ([]dbGapLeanComp, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var out []dbGapLeanComp
	for _, lb := range bytes.SplitAfter(raw, []byte("\n")) {
		if !bytes.Contains(lb, []byte("compact_boundary")) {
			continue
		}
		v, ok := keepwarm.McKwtLoadsBytes(lb)
		if !ok {
			continue
		}
		rec, isDict := v.(pyx.Dict)
		if !isDict || store.ColTruthy(collect.ColGet(rec, "isSidechain")) || !ledger.ColCtdJSONEqStr(collect.ColGet(rec, "type"), "system") ||
			!ledger.ColCtdJSONEqStr(collect.ColGet(rec, "subtype"), "compact_boundary") {
			continue
		}
		var value any
		if meta, isDict := collect.ColGet(rec, "compactMetadata").(pyx.Dict); isDict {
			value = collect.ColGet(meta, "preTokens")
		}
		var size int64
		inf := false
		switch x := value.(type) {
		case json.Number:
			if pyx.NumberIsInt(x) {
				n, err := strconv.ParseInt(string(x), 10, 64)
				if err != nil {
					pyx.Fail("db_gap_lean_pretokens_beyond_int64")
				}
				if n <= 0 {
					continue
				}
				size = n
			} else {
				f := pyx.FloatOf(x)
				if !(f > 0) {
					continue
				}
				if math.IsInf(f, 1) {
					inf = true
				} else if f >= 9e18 {
					pyx.Fail("db_gap_lean_pretokens_beyond_int64")
				} else {
					size = int64(f)
				}
			}
		case float64: // NaN / Infinity literals
			if !(x > 0) {
				continue
			}
			inf = true
		default:
			continue
		}
		stampV := collect.ColGet(rec, "timestamp")
		stamp := ""
		if store.ColTruthy(stampV) {
			s, isStr := stampV.(string)
			if !isStr {
				pyx.Fail("db_gap_lean_compaction_stamp_type")
			}
			stamp = collect.TailRunePrefix(s, 19)
		}
		if utf8.RuneCountInString(stamp) != 19 {
			continue
		}
		if inf {
			dbGapLeanThrow("OverflowError: int(inf)")
		}
		out = append(out, dbGapLeanComp{stamp, size})
	}
	return out, true
}

// dbGapLeanSurvival is compaction_survival.Survival.
type dbGapLeanSurvival struct {
	sizes   []int64
	avoided int64
	above   int
}

func (s dbGapLeanSurvival) atLeast(v int64) int {
	return len(s.sizes) - sort.Search(len(s.sizes), func(i int) bool { return s.sizes[i] >= v })
}

func (s dbGapLeanSurvival) usable() bool { return s.avoided > 0 && s.above >= dbGapLeanMinAbove }

func (s dbGapLeanSurvival) weight(ctx int64) float64 {
	return float64(s.atLeast(quality.PtQAddInt(ctx, s.avoided))) / float64(s.above)
}

// dbGapLeanForEvent is for_event(compactions, event_utc, avoided).
func dbGapLeanForEvent(comps []dbGapLeanComp, ev, avoided int64) dbGapLeanSurvival {
	end := dbGapLeanStamp(ev)
	start := dbGapLeanStamp(ev - dbGapLeanWindowDays*dbGapLeanDayUS)
	var sizes []int64
	for _, c := range comps {
		if start <= c.stamp && c.stamp < end {
			sizes = append(sizes, c.size)
		}
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })
	s := dbGapLeanSurvival{sizes: sizes, avoided: avoided}
	s.above = s.atLeast(avoided)
	return s
}

// ---- lean_resume_threshold ----------------------------------------------------------

// scanWindow is _scan(path, prompt_tokens) for what window_limit reads: the largest prompt
// and the last model of the main-thread assistant records.
func (g *DbGapLean) scanWindow(path string) dbGapLeanScanned {
	if s, seen := g.scans[path]; seen {
		return s
	}
	s := dbGapLeanScanned{}
	if raw, err := os.ReadFile(path); err == nil {
		s.ok = true
		for _, lb := range ledger.ColRevLines(raw) {
			// Only an "assistant" record counts; a line without the word (or a \u escape) is not one.
			if !bytes.Contains(lb, []byte("assistant")) && !bytes.Contains(lb, []byte(`\u`)) {
				continue
			}
			v, err := pyx.Loads(pyx.CmDecodeUTF8Replace(lb))
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("db_gap_lean_json_unsure")
			}
			if err != nil {
				continue
			}
			rec, isDict := v.(pyx.Dict)
			if !isDict || store.ColTruthy(collect.ColGet(rec, "isSidechain")) || !ledger.ColCtdJSONEqStr(collect.ColGet(rec, "type"), "assistant") {
				continue
			}
			msg, isDict := collect.ColGet(rec, "message").(pyx.Dict)
			if !isDict {
				continue
			}
			usage, isDict := collect.ColGet(msg, "usage").(pyx.Dict)
			if !isDict {
				continue
			}
			if p := DbGapLeanPrompt(usage); p > s.largest {
				s.largest = p
			}
			if m := collect.ColGet(msg, "model"); store.ColTruthy(m) {
				s.model = m
			}
		}
	}
	g.scans[path] = s
	return s
}

// resolve is _resolved(largest, model, _resolver(m), key).
func (g *DbGapLean) Resolve(model any, largest int64, key string) int64 {
	fallback := int64(167000)
	if largest > 200000 {
		fallback = quality.PtQCompactWindow1MDefault
	}
	if largest > quality.PtQCompactWindow1MDefault {
		fallback = quality.PtQCompactWindow1MFull
	}
	var mp *string
	if store.ColTruthy(model) {
		s, isStr := model.(string)
		if !isStr {
			pyx.Fail("db_gap_lean_model_type") // str() of a non-str model
		}
		mp = &s
	}
	out := quality.ResolveCompactWindow(g.C.Env, mp)
	if largest > 200000 && out.ModelWindow < 1_000_000 && mp != nil && !strings.Contains(*mp, "[1m]") {
		s := *mp + "[1m]"
		out = quality.ResolveCompactWindow(g.C.Env, &s)
	}
	tokens, window := out.Tokens, out.ModelWindow
	if largest > window {
		// The session itself proves a larger window than the model table knows.
		window = 1_000_000
		if !out.UserOverride {
			tokens = quality.PtQCompactWindow1MDefault
		}
	}
	if !out.UserOverride && window >= 1_000_000 && largest > tokens {
		// It grew past the default: a larger /autocompact then, or a Claude Code before 2.1.334.
		tokens = quality.PtQCompactWindow1MFull
	}
	v := tokens
	if key == "model_window" {
		v = window
	}
	if v > 0 {
		return v
	}
	return fallback
}

// ---- lean_resume_carry ----------------------------------------------------------------

// walk is _walk(path, ev_floor, avoided, m, threshold) (noCap: threshold 2**63); ok=false is
// (None, 'unreadable').
func (g *DbGapLean) Walk(path string, floor, avoided, threshold int64, noCap bool) ([]dbGapLeanTurn, string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "unreadable", false
	}
	var turns []dbGapLeanTurn
	seen := map[string]int{}
	first, haveFirst := int64(0), false
	stopped := "eof"
	over := func(ctx int64) bool { return !noCap && quality.PtQAddInt(ctx, avoided) >= threshold }
	for _, lb := range ledger.ColRevLines(raw) {
		if !bytes.Contains(lb, []byte(`"assistant"`)) && !bytes.Contains(lb, []byte("compact_boundary")) {
			continue
		}
		v, err := pyx.Loads(pyx.CmDecodeUTF8Replace(lb))
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("db_gap_lean_json_unsure")
		}
		if err != nil {
			continue
		}
		rec, isDict := v.(pyx.Dict)
		if !isDict {
			continue
		}
		rtype := collect.ColGet(rec, "type")
		dt, dtOK := collect.FVStrptime(collect.ColGet(rec, "timestamp"))
		if ledger.ColCtdJSONEqStr(rtype, "system") && ledger.ColCtdJSONEqStr(collect.ColGet(rec, "subtype"), "compact_boundary") {
			if dtOK && dt >= floor {
				stopped = "compaction"
				break
			}
			continue
		}
		if !ledger.ColCtdJSONEqStr(rtype, "assistant") || store.ColTruthy(collect.ColGet(rec, "isSidechain")) || !dtOK || dt < floor {
			continue
		}
		msg, isDict := dbGapLeanOrDict(collect.ColGet(rec, "message")).(pyx.Dict)
		if !isDict {
			continue
		}
		usage, isDict := collect.ColGet(msg, "usage").(pyx.Dict)
		if !isDict || len(usage) == 0 {
			continue
		}
		ctx := DbGapLeanPrompt(usage)
		if ctx <= 0 {
			continue
		}
		model := collect.ColGet(msg, "model")
		rid, hasRid := "", false
		if x := collect.ColGet(rec, "requestId"); store.ColTruthy(x) {
			rid, hasRid = dbGapLeanJSONStr(x), true
		} else if x := collect.ColGet(msg, "id"); store.ColTruthy(x) {
			rid, hasRid = dbGapLeanJSONStr(x), true
		}
		if hasRid {
			if i, dup := seen[rid]; dup {
				if ctx > turns[i].Ctx {
					if over(ctx) {
						turns = turns[:i]
						stopped = "counterfactual_compaction"
						break
					}
					if !store.ColTruthy(model) {
						model = turns[i].Model
					}
					turns[i] = dbGapLeanTurn{model, ctx, dbGapLeanClass(usage)}
				}
				continue
			}
		}
		if over(ctx) {
			stopped = "counterfactual_compaction"
			break
		}
		if !haveFirst {
			first, haveFirst = ctx, true
		} else if ctx-first > avoided {
			stopped = "growth_cap"
			break
		}
		turns = append(turns, dbGapLeanTurn{model, ctx, dbGapLeanClass(usage)})
		if hasRid {
			seen[rid] = len(turns) - 1
		}
		if len(turns) >= dbGapLeanTurnCap {
			stopped = "turn_cap"
			break
		}
	}
	return turns, stopped, true
}

// dbGapLeanJSONStr is str(v) of a parsed JSON scalar.
func dbGapLeanJSONStr(v any) string {
	if n, ok := v.(json.Number); ok {
		if pyx.NumberIsInt(n) {
			return pyx.IntRepr(n)
		}
		pyx.Fail("db_gap_lean_str_of_float")
	}
	return dbGapLeanStr(v)
}

// memoScore is _memo_score(row, m, tier_data, compactions) without its caches: the same
// raises first (the transcript lookups and the survival key), then the score.
func (g *DbGapLean) memoScore(row DbGapLeanRow, comps []dbGapLeanComp) dbGapLeanScore {
	receiver := dbGapLeanReceiverOf(dbGapLeanDetail(row.Detail))
	for _, sid := range []string{g.SidFor(row), receiver} {
		if sid != "" {
			g.TranscriptFor(sid)
		}
	}
	if ev, ok := g.EventDT(row.Ts); ok {
		dbGapLeanForEvent(comps, ev, 0)
	}
	return g.score(row, comps)
}

// score is _score_verified_event(row, m, tier_data, compactions).
func (g *DbGapLean) score(row DbGapLeanRow, comps []dbGapLeanComp) (none dbGapLeanScore) {
	target := g.SidFor(row)
	detail := dbGapLeanDetail(row.Detail)
	receiver := dbGapLeanReceiverOf(detail)
	ev, evOK := g.EventDT(row.Ts)
	if target == "" || receiver == "" || !evOK || receiver == target {
		return none
	}
	oldPath, newPath := g.TranscriptFor(target), g.TranscriptFor(receiver)
	if oldPath == "" || newPath == "" {
		return none
	}
	oldSt, err1 := os.Stat(oldPath)
	newSt, err2 := os.Stat(newPath)
	if err1 != nil || err2 != nil {
		return none
	}
	oldRaw, err := os.ReadFile(oldPath)
	if err != nil {
		return none
	}
	oldSeen := false
	var latestStamp, latestPrompt int64
	var latestModel any
	haveLatest := false
	for _, lb := range ledger.ColRevLines(oldRaw) {
		if !bytes.Contains(lb, []byte(`"assistant"`)) || !bytes.Contains(lb, []byte(`"usage"`)) {
			continue
		}
		obj := dbGapLeanLoadsLine(lb)
		if obj == nil {
			continue
		}
		stamp, stOK := collect.FVStrptime(collect.ColGet(obj, "timestamp"))
		if !ledger.ColCtdJSONEqStr(collect.ColGet(obj, "type"), "assistant") || store.ColTruthy(collect.ColGet(obj, "isSidechain")) {
			continue
		}
		msg := dbGapLeanMustDict(dbGapLeanOrDict(collect.ColGet(obj, "message")))
		usage := collect.ColGet(msg, "usage")
		if !store.ColTruthy(usage) || !stOK {
			continue
		}
		if stamp > ev {
			return none
		}
		oldSeen = true
		if !haveLatest || stamp > latestStamp {
			latestStamp, latestModel, latestPrompt, haveLatest = stamp, collect.ColGet(msg, "model"), DbGapLeanPrompt(usage), true
		}
	}
	marker := collect.LRMark + collect.TailRunePrefix(target, 8)
	newRaw, err := os.ReadFile(newPath)
	if err != nil {
		return none
	}
	delivered := false
	for _, lb := range ledger.ColRevLines(newRaw) {
		text := pyx.CmDecodeUTF8Replace(lb)
		if !strings.Contains(text, marker) {
			continue
		}
		obj := dbGapLeanLoadsLine(lb)
		if obj == nil {
			continue
		}
		stamp, stOK := collect.FVStrptime(collect.ColGet(obj, "timestamp"))
		att := dbGapLeanOrDict(collect.ColGet(obj, "attachment"))
		if !ledger.ColCtdJSONEqStr(collect.ColGet(obj, "type"), "attachment") {
			continue
		}
		attD := dbGapLeanMustDict(att)
		if !ledger.ColCtdJSONEqStr(collect.ColGet(attD, "type"), "hook_additional_context") || !stOK {
			continue
		}
		if d := stamp - ev; d > 180_000_000 || d < -180_000_000 {
			continue
		}
		if dbGapLeanFollowed(pyx.Dumps(attD, true, false), marker) {
			delivered = true
			break
		}
	}
	if !oldSeen || !delivered {
		return none
	}
	avoided := DbGapLeanInt(row.Tokens)
	if avoided <= 0 {
		return none
	}
	sv := dbGapLeanForEvent(comps, ev, avoided)
	var threshold int64
	if sv.usable() {
		// The counterfactual is the old session continuing: its context window is 1M when
		// either session (or the avoided reload itself) passed 200K.
		var sizes []int64
		missing := false
		for _, p := range []string{newPath, oldPath} {
			s := g.scanWindow(p)
			if !s.ok {
				missing = true
				continue
			}
			sizes = append(sizes, g.Resolve(s.model, s.largest, "model_window"))
		}
		if missing {
			return none
		}
		threshold = g.Resolve(latestModel, avoided, "model_window")
		for _, s := range sizes {
			threshold = max(threshold, s)
		}
	} else {
		threshold = g.Resolve(latestModel, max(avoided, latestPrompt), "tokens")
	}
	floor := keepwarm.ColFloorDiv(ev, 1_000_000) * 1_000_000 // ev.replace(microsecond=0)
	turns, stopped, ok := g.Walk(newPath, floor, avoided, threshold, false)
	if len(turns) == 0 {
		if !ok || stopped != "counterfactual_compaction" {
			return none
		}
		if all, _, ok2 := g.Walk(newPath, floor, 0, 0, true); !ok2 || len(all) == 0 {
			return none
		}
	}
	key := dbSvEstResumeRateKey(detail)
	// _counted_exact_card is None for a model that is not a str.
	var oldCard map[string]float64
	if s, isStr := latestModel.(string); isStr && s != "" {
		p := latestPrompt
		oldCard = dbcore.PricingExactCard(g.C, s, "", &p)
	}
	rate, hasRate := oldCard[key]
	if key == "" || len(oldCard) == 0 || !hasRate {
		return none
	}
	rates := make([]float64, 0, len(turns))
	for _, t := range turns {
		s, isStr := t.Model.(string)
		if !isStr || s == "" {
			return none
		}
		p := t.Ctx
		card := dbcore.PricingExactCard(g.C, s, "", &p)
		if _, has := card["cache_read"]; !has {
			return none
		}
		rates = append(rates, ledger.ColCtdCarryRate(card, t.class, t.Ctx, turns[0].Ctx))
	}
	for _, pair := range [][2]any{{oldPath, oldSt}, {newPath, newSt}} {
		was := pair[1].(os.FileInfo)
		now, err := os.Stat(pair[0].(string))
		if err != nil || now.Size() != was.Size() || now.ModTime().UnixNano() != was.ModTime().UnixNano() {
			return none
		}
	}
	// The first request is the avoided reload, which oneshot already holds: the carry starts
	// with the second.
	tokenParts := make([]float64, len(turns))
	costParts := make([]float64, len(turns))
	for i, t := range turns {
		if i == 0 {
			continue
		}
		w := 1.0
		if sv.usable() {
			w = sv.weight(t.Ctx)
		}
		aw := float64(float64(avoided) * w)
		tokenParts[i] = aw
		costParts[i] = float64(aw*rates[i]) / 1e6
	}
	carry := pyx.Sum(tokenParts)
	if math.IsInf(carry, 0) || math.IsNaN(carry) || math.Abs(carry) >= 9e18 {
		pyx.Fail("db_gap_lean_carry_tokens_range")
	}
	return dbGapLeanScore{
		eligible:    true,
		carryTokens: int64(math.RoundToEven(carry)),
		oneshot:     pyx.RoundN(pyx.Fl(float64(float64(avoided)*rate)/1e6), 6).F,
		carryCost:   pyx.RoundN(pyx.Fl(pyx.Sum(costParts)), 6).F,
	}
}

// dbGapLeanFollowed is re.search(re.escape(marker) + r'(?=[, )])', text) is not None.
func dbGapLeanFollowed(text, marker string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], marker)
		if j < 0 {
			return false
		}
		k := i + j + len(marker)
		if k < len(text) && strings.ContainsRune(", )", rune(text[k])) {
			return true
		}
		i = i + j + 1
	}
}
