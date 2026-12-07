//go:build windows

package main

// rp_session_cost_windows.go: `session-cost` (savings.py session_cost_main,
// session_cost_query, _session_cost_parse_args, _session_cost_open_db,
// _session_cost_entry, _session_cost_components, _print_session_cost_entry;
// sessions._price_session_row for the rows it reads). Strictly read-only.
//
// Hand-offs: text NFKC / casefold cannot reproduce exactly (combining marks,
// compatibility characters, Cherokee, full case foldings, newer Unicode),
// non-ASCII digits in a date word, a year before 1000, an --id or session id
// with non-ASCII letters, a trends.db that no read-only mode opens or a query
// error (Python prints SQLite's message), a collected_at that is not a plain
// isoformat() timestamp, blob columns, and a text answer for a session with
// no dated activity (Python raises IndexError there).

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
)

var rpSCStopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a an and are at be by cost costs costed did do does for from how i in is it
its me much my of on or price priced pricing session sessions spend spent
that the this to was were what which with`) {
		m[w] = true
	}
	return m
}()

var rpSCIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}[0-9a-fA-F-]*$`)

const rpSCCols = "id, jsonl_path, date, project, duration_minutes, input_tokens, output_tokens, " +
	"message_count, api_calls, cache_hit_rate, cache_create_1h_tokens, " +
	"cache_create_5m_tokens, model_usage_json, model_usage_breakdown_json, " +
	"daily_usage_json, slug, topic, session_uuid, is_sidechain, subagents_json, " +
	"collected_at, origin, platform"

const rpSCBasis = "API-equivalent list price ({tier}). On a subscription plan this is what the " +
	"work would have cost at API rates, not a bill."

// ---- text ----------------------------------------------------------------------------------

// rpPySpace is str.isspace() for one character.
func rpPySpace(r rune) bool {
	switch {
	case r >= 0x09 && r <= 0x0D, r >= 0x1C && r <= 0x20, r == 0x85, r == 0xA0, r == 0x1680,
		r >= 0x2000 && r <= 0x200A, r == 0x2028, r == 0x2029, r == 0x202F, r == 0x205F, r == 0x3000:
		return true
	}
	return false
}

func rpPyStrip(s string) string { return strings.TrimFunc(s, rpPySpace) }

// rpNFKCUnsafe reports a character NFKC may change or combine with its
// neighbours (combining marks, characters with a canonical singleton or a
// compatibility decomposition, conjoining jamo): those texts hand off.
func rpNFKCUnsafe(r rune) bool {
	if unicode.In(r, unicode.M) {
		return true
	}
	type rg struct{ lo, hi rune }
	for _, x := range []rg{
		{0xA0, 0xA0}, {0xA8, 0xA8}, {0xAA, 0xAA}, {0xAF, 0xAF}, {0xB2, 0xB5}, {0xB8, 0xBA}, {0xBC, 0xBE},
		{0x132, 0x133}, {0x13F, 0x140}, {0x149, 0x149}, {0x17F, 0x17F}, {0x1C4, 0x1CC}, {0x1F1, 0x1F3},
		{0x2B0, 0x2FF}, {0x340, 0x344}, {0x374, 0x37A}, {0x37E, 0x37E}, {0x384, 0x385}, {0x387, 0x387},
		{0x3D0, 0x3D6}, {0x3F0, 0x3F2}, {0x3F4, 0x3F5}, {0x3F9, 0x3F9}, {0x587, 0x587}, {0x675, 0x678},
		{0x958, 0x95F}, {0x9DC, 0x9DD}, {0x9DF, 0x9DF}, {0xA33, 0xA33}, {0xA36, 0xA36}, {0xA59, 0xA5B},
		{0xA5E, 0xA5E}, {0xB5C, 0xB5D}, {0xE33, 0xE33}, {0xEB3, 0xEB3}, {0xEDC, 0xEDD}, {0xF0C, 0xF0C},
		{0xF43, 0xF43}, {0xF4D, 0xF4D}, {0xF52, 0xF52}, {0xF57, 0xF57}, {0xF5C, 0xF5C}, {0xF69, 0xF69},
		{0xF73, 0xF79}, {0xF81, 0xF81}, {0xF93, 0xF93}, {0xF9D, 0xF9D}, {0xFA2, 0xFA2}, {0xFA7, 0xFA7},
		{0xFAC, 0xFAC}, {0xFB9, 0xFB9}, {0x10FC, 0x10FC}, {0x1100, 0x11FF}, {0x1D2C, 0x1D6A},
		{0x1D78, 0x1D78}, {0x1D9B, 0x1DBF}, {0x1E9A, 0x1E9B}, {0x1F00, 0x1FFF}, {0x2000, 0x200A},
		{0x2011, 0x2011}, {0x2017, 0x2017}, {0x2024, 0x2026}, {0x202F, 0x202F}, {0x2033, 0x2034},
		{0x2036, 0x2037}, {0x203C, 0x203C}, {0x203E, 0x203E}, {0x2047, 0x2049}, {0x2057, 0x2057},
		{0x205F, 0x205F}, {0x2070, 0x209F}, {0x20A8, 0x20A8}, {0x2100, 0x218F}, {0x2329, 0x232A},
		{0x2460, 0x24FF}, {0x2A0C, 0x2A0C}, {0x2A74, 0x2A76}, {0x2ADC, 0x2ADC}, {0x2C7C, 0x2C7D},
		{0x2D6F, 0x2D6F}, {0x2E9F, 0x2E9F}, {0x2EF3, 0x2EF3}, {0x2F00, 0x2FDF}, {0x3000, 0x3000},
		{0x3036, 0x3036}, {0x3038, 0x303A}, {0x309B, 0x309C}, {0x309F, 0x309F}, {0x30FF, 0x30FF},
		{0x3131, 0x318F}, {0x3192, 0x319F}, {0x3200, 0x33FF}, {0xA69C, 0xA69D}, {0xA770, 0xA770},
		{0xA7F2, 0xA7F4}, {0xA7F8, 0xA7F9}, {0xA960, 0xA97F}, {0xAB5C, 0xAB5F}, {0xAB69, 0xAB69},
		{0xD7B0, 0xD7FF}, {0xF900, 0xFAFF}, {0xFB00, 0xFDFF}, {0xFE10, 0xFE19}, {0xFE20, 0xFE6F},
		{0xFE70, 0xFEFF}, {0xFF00, 0xFFEF}, {0x10781, 0x107BA}, {0x1109A, 0x1109C}, {0x110AB, 0x110AB},
		{0x1112E, 0x1112F}, {0x1134B, 0x1134C}, {0x114BB, 0x114BE}, {0x115BA, 0x115BB}, {0x11938, 0x11938},
		{0x1D15E, 0x1D164}, {0x1D1BB, 0x1D1C0}, {0x1D400, 0x1D7FF}, {0x1E030, 0x1E06D}, {0x1EE00, 0x1EEFF},
		{0x1F100, 0x1F10A}, {0x1F110, 0x1F14F}, {0x1F16A, 0x1F16C}, {0x1F190, 0x1F190}, {0x1F200, 0x1F251},
		{0x1FBF0, 0x1FBF9}, {0x2F800, 0x2FA1F},
		{0x13A0, 0x13FD}, {0xAB70, 0xABBF}, // Cherokee folds to upper case
	} {
		if r >= x.lo && r <= x.hi {
			return true
		}
	}
	return false
}

// rpSCNorm is _session_cost_norm(text): NFKC, then casefold.
func rpSCNorm(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(s)
	}
	if !utf8.ValidString(s) || pyUnicodeRisky(s) {
		ptQFail("session-cost text this port cannot normalize")
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x80:
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
		case rpNFKCUnsafe(r) || upsFullFoldRune(r):
			ptQFail("session-cost text with a character NFKC / casefold changes")
		case unicode.SimpleFold(r) != r:
			r = unicode.ToLower(unicode.ToUpper(r))
		}
		b.WriteRune(r)
	}
	return b.String()
}

// rpPyLowerASCII is str.lower() for ASCII text; anything else hands off.
func rpPyLowerASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ptQFail("str.lower() of non-ASCII text")
		}
	}
	return strings.ToLower(s)
}

// rpSCResolveDate is _session_cost_resolve_date(word): "" is None.
func rpSCResolveDate(word string, today time.Time) string {
	w := rpPyStrip(rpSCNorm(word))
	switch w {
	case "today":
		return today.Format("2006-01-02")
	case "yesterday":
		return today.AddDate(0, 0, -1).Format("2006-01-02")
	}
	rs := []rune(w)
	if len(rs) != 10 || rs[4] != '-' || rs[7] != '-' {
		return ""
	}
	for i, r := range rs {
		if i == 4 || i == 7 {
			continue
		}
		if !unicode.IsDigit(r) {
			return ""
		}
		if r > '9' {
			ptQFail("date word with non-ASCII digits")
		}
	}
	y, m, d := rpAtoi(w[:4]), rpAtoi(w[5:7]), rpAtoi(w[8:10])
	if y < 1 || m < 1 || m > 12 || d < 1 {
		return ""
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return ""
	}
	if y < 1000 {
		ptQFail("strftime of a year before 1000")
	}
	return w
}

func rpAtoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// rpPySplitWords is re.split(r"[\s,?!.;:]+", raw).
func rpPySplitWords(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return rpPySpace(r) || strings.ContainsRune(",?!.;:", r) })
}

// rpPyWordTokens is set(re.findall(r"\w+", s)).
func rpPyWordTokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range strings.FieldsFunc(s, func(r rune) bool { return !(unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_') }) {
		out[t] = true
	}
	return out
}

// ---- options ----------------------------------------------------------------------------------

type rpSCOpts struct {
	words       []string
	id, date    string // "" = None
	days, limit int64  // days 0 = None
	asJSON      bool
}

// rpSCParse is _session_cost_parse_args(argv): err "" is None.
func rpSCParse(argv []string, today time.Time) (o rpSCOpts, err string) {
	o.limit = 5
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--json":
			o.asJSON = true
		case a == "--id" || a == "--date" || a == "--days" || a == "--limit":
			if i+1 >= len(argv) {
				return o, a + " needs a value"
			}
			val := argv[i+1]
			i++
			switch a {
			case "--id":
				o.id = rpPyLowerASCII(rpPyStrip(val))
				if o.id == "" {
					ptQFail("--id of blank text") // opts["id"] = "" (falsy, not None)
				}
			case "--date":
				d := rpSCResolveDate(val, today)
				if d == "" {
					return o, "--date takes YYYY-MM-DD, today or yesterday (got " + ssDmn2PyRepr(val) + ")"
				}
				o.date = d
			default:
				n, ok := exPyInt(val)
				if !ok {
					return o, a + " takes a whole number (got " + ssDmn2PyRepr(val) + ")"
				}
				if n.Sign() < 1 {
					return o, a + " must be at least 1"
				}
				if !n.IsInt64() || a == "--days" && n.Int64() > 700_000 {
					ptQFail("session-cost window beyond the date range")
				}
				if a == "--days" {
					o.days = n.Int64()
				} else {
					o.limit = n.Int64()
				}
			}
		case strings.HasPrefix(a, "--"):
			return o, "unknown option " + a
		default:
			o.words = append(o.words, a)
		}
	}
	var words []string
	for _, raw := range o.words {
		for _, w := range rpPySplitWords(raw) {
			w = strings.Trim(w, "\"'()[]{}<>")
			if w == "" {
				continue
			}
			if d := rpSCResolveDate(w, today); d != "" {
				if o.date == "" {
					o.date = d
				}
				continue
			}
			if rpSCIDRe.MatchString(w) && o.id == "" {
				o.id = strings.ToLower(w)
				continue
			}
			if n := rpSCNorm(w); !rpSCStopwords[n] {
				words = append(words, n)
			}
		}
	}
	o.words = words
	return o, ""
}

func rpStrList(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func rpNoneStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- trends.db -----------------------------------------------------------------------------

// rpSCOpen is _session_cost_open_db(db_path); a failure hands off (its message is SQLite's).
func rpSCOpen(dbPath string) (*pyDB, string) {
	p := cmResolve(dbPath)
	live, shmOK := false, false
	if st, err := os.Stat(p + "-wal"); err == nil {
		live = st.Size() > 0
	}
	if _, err := os.Stat(p + "-shm"); err == nil {
		shmOK = true
	}
	type attempt struct{ mode, query string }
	var attempts []attempt
	switch {
	case !live:
		attempts = []attempt{{"quiescent", "?mode=ro&immutable=1"}}
	case shmOK:
		attempts = []attempt{{"shared-read", "?mode=ro"}, {"snapshot", "?mode=ro&immutable=1"}}
	default:
		attempts = []attempt{{"snapshot", "?mode=ro&immutable=1"}}
	}
	for _, a := range attempts {
		c, err := sqlite3.OpenFlags(cmFileURI(p, a.query), sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
		if err != nil {
			continue
		}
		if c.BusyTimeout(1500*time.Millisecond) != nil {
			c.Close()
			continue
		}
		db := &pyDB{c: c}
		if _, err := db.exec("PRAGMA query_only=1"); err != nil {
			db.close()
			continue
		}
		if _, err := db.query("SELECT 1 FROM session_log LIMIT 1"); err != nil {
			db.close()
			continue
		}
		return db, a.mode
	}
	ptQFail("trends.db unreadable read-only (Python prints SQLite's message)")
	return nil, ""
}

// rpSCRow is one session_log row, by column name.
type rpSCRow map[string]any

func (r rpSCRow) str(k string) (string, bool) {
	switch v := r[k].(type) {
	case nil:
		return "", false
	case string:
		return v, true
	}
	ptQFail("session_log." + k + " that is not text")
	return "", false
}

// text is str(v) of a truthy scalar column ("" for a falsy one).
func (r rpSCRow) text(k string) string {
	v := r[k]
	if !ptQTruthy(v) {
		return ""
	}
	return rpStr(v)
}

// rpSCRowID is _session_cost_row_id(row).
func rpSCRowID(r rpSCRow) string {
	if ptQTruthy(r["session_uuid"]) {
		return rpStr(r["session_uuid"])
	}
	if ptQTruthy(r["jsonl_path"]) {
		jp, _ := r.str("jsonl_path")
		return mtStem(mtPathName(jp))
	}
	return "row-" + rpStr(r["id"])
}

// rpSCHaystack is _session_cost_haystack(row).
func rpSCHaystack(r rpSCRow) string {
	project := ""
	if ptQTruthy(r["project"]) {
		project, _ = r.str("project")
	}
	var parts []string
	for _, p := range []string{r.text("topic"), r.text("slug"), project, colCleanProjectName(project)} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if ptQTruthy(r["jsonl_path"]) {
		jp, _ := r.str("jsonl_path")
		if n := mtPathName(mtPathParent(jp)); n != "" {
			parts = append(parts, n)
		}
	}
	return rpSCNorm(strings.Join(parts, " "))
}

// rpSCWordHits is _session_cost_word_hits(words, row).
func rpSCWordHits(words []string, r rpSCRow) int {
	hay := rpSCHaystack(r)
	tokens := rpPyWordTokens(hay)
	hits := 0
	for _, w := range words {
		if pyStrLen(w) <= 3 && tokens[w] || pyStrLen(w) > 3 && strings.Contains(hay, w) {
			hits++
		}
	}
	return hits
}

// ---- pricing -------------------------------------------------------------------------------

type rpSCPriced struct {
	main, total      float64
	slices           []dbTrendsSlice
	hasDaily         bool
	activityComplete bool
	unpriced         int64
	dom              string
	mb, du           pyObj
}

// rpSCPrice is sessions._price_session_row(sr, pricing_tier) for a session-cost row.
func rpSCPrice(c *dbCtx, r rpSCRow, tier string) rpSCPriced {
	inp := dbTrendsN(dbTrendsOr0(r["input_tokens"]))
	out := dbTrendsN(dbTrendsOr0(r["output_tokens"]))
	chr := dbTrendsN(dbTrendsOr0(r["cache_hit_rate"]))
	cacheReadEst := pyI(ptQSafeInt(pyMulN(inp, chr).value()))
	cc1h := dbTrendsN(dbTrendsOr0(r["cache_create_1h_tokens"]))
	cc5m := dbTrendsN(dbTrendsOr0(r["cache_create_5m_tokens"]))
	ccTotal := pyAddN(cc1h, cc5m)
	uncached := pyMaxN(pyI(0), pySubN(pySubN(inp, cacheReadEst), ccTotal))

	mu := dbPricingSafeJSONDict(r["model_usage_json"])
	dom := "unknown"
	if len(mu) > 0 {
		var best pyNum
		dom = mu[0].k
		for i, kv := range mu {
			if len(mu) == 1 {
				break
			}
			n, ok := ptQNumOf(kv.v)
			if !ok {
				ptQFail("model_usage value that is not a number")
			}
			if i == 0 || pyGT(n, best) {
				dom, best = kv.k, n
			}
		}
	}
	mb := dbPricingSafeJSONDict(r["model_usage_breakdown_json"])
	du := dbPricingSafeJSONDict(r["daily_usage_json"])
	if len(mb) > 0 {
		dbTrendsPriceBuckets(c, mb, tier)
	} else {
		dbPricingIsPriced(c, dom, tier)
	}
	split := cc1h.truthy() || cc5m.truthy()
	var a1, a5 any
	if split {
		a1, a5 = cc1h.value(), cc5m.value()
	}
	sessionCost := dbPricingCostFromBreakdown(c, mb, tier, a1, a5)
	if sessionCost == 0.0 {
		if split {
			sessionCost = dbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, &cc1h, &cc5m, false)
		} else {
			sessionCost = dbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, nil, nil, false)
		}
	}
	res := rpSCPriced{main: sessionCost, dom: dom, mb: mb, du: du, hasDaily: len(du) > 0}
	valid := map[string]bool{}
	for _, d := range colActivityDays(du) {
		valid[d] = true
	}
	res.activityComplete = len(du) > 0 && len(valid) == len(du)
	if len(du) == 0 {
		res.total = sessionCost
		return res
	}
	var days []string
	byDay := map[string]pyObj{}
	for _, kv := range du {
		dayMB, ok := kv.v.(pyObj)
		if !ok || !valid[kv.k] {
			continue
		}
		merged := colMergeDailyUsage(pyObj{}, pyObj{{"_", dayMB}})
		if _, seen := byDay[kv.k]; !seen {
			days = append(days, kv.k)
		}
		m, _ := pyObjGet(merged, "_")
		mo, _ := m.(pyObj)
		byDay[kv.k] = mo
	}
	sort.Strings(days)
	for _, day := range days {
		dayMB := byDay[day]
		sl := dbTrendsSlice{date: day, cost: dbPricingCostFromBreakdown(c, dayMB, tier, nil, nil)}
		sl.priced, sl.unpriced = dbTrendsPriceBuckets(c, dayMB, tier)
		res.slices = append(res.slices, sl)
		res.unpriced = pyAddN(pyI(res.unpriced), pyI(sl.unpriced)).i
	}
	var costs []pyNum
	for _, kv := range du {
		if models, ok := kv.v.(pyObj); ok {
			costs = append(costs, pyFl(dbPricingCostFromBreakdown(c, models, tier, nil, nil)))
		}
	}
	res.total = pySumN(costs...).float()
	return res
}

// rpSCComponents is _session_cost_components(priced, row, tier).
func rpSCComponents(c *dbCtx, p rpSCPriced, r rpSCRow, tier string) (models []any, tokens pyObj, parts [4]float64) {
	var buckets pyObj
	switch {
	case p.hasDaily:
		acc := pyObj{}
		for _, kv := range p.du {
			if d, ok := kv.v.(pyObj); ok {
				acc = colMergeDailyUsage(acc, pyObj{{"_", d}})
			}
		}
		b, _ := pyObjGet(acc, "_")
		buckets, _ = b.(pyObj)
	case len(p.mb) > 0:
		for _, kv := range p.mb {
			if _, ok := kv.v.(pyObj); ok {
				buckets = pyObjSet(buckets, kv.k, kv.v)
			}
		}
	default:
		inp := colPyInt(rpSCNumCol(r, "input_tokens"))
		cr := ptQSafeInt(pyMulN(pyI(inp), dbTrendsN(dbTrendsOr0(r["cache_hit_rate"]))).value())
		cc1 := colPyInt(rpSCNumCol(r, "cache_create_1h_tokens"))
		cc5 := colPyInt(rpSCNumCol(r, "cache_create_5m_tokens"))
		fresh := pyMaxN(pyI(0), pySubN(pySubN(pySubN(pyI(inp), pyI(cr)), pyI(cc1)), pyI(cc5))).i
		buckets = pyObj{{p.dom, pyObj{
			{"fresh_input", fresh}, {"cache_read", cr}, {"cache_create", pyAddN(pyI(cc1), pyI(cc5)).i},
			{"cache_create_1h", cc1}, {"cache_create_5m", cc5},
			{"output", colPyInt(rpSCNumCol(r, "output_tokens"))}}}}
	}
	var tk [4]int64 // input, output, cache_read, cache_write
	type mrow struct {
		obj    pyObj
		cost   float64
		tokens int64
	}
	var rows []mrow
	for _, kv := range buckets {
		pp := kv.v.(pyObj)
		get := func(k string) int64 {
			v, _ := pyObjGet(pp, k)
			return colPyInt(v)
		}
		fi, out, cr, cc := get("fresh_input"), get("output"), get("cache_read"), get("cache_create")
		_, h1 := pyObjGet(pp, "cache_create_1h")
		_, h5 := pyObjGet(pp, "cache_create_5m")
		var c1, c5 *int64
		if h1 || h5 {
			a, b := get("cache_create_1h"), get("cache_create_5m")
			c1, c5 = &a, &b
		}
		cIn := dbPricingModelCost(c, kv.k, fi, 0, 0, 0, tier, nil, nil, false)
		cOut := dbPricingModelCost(c, kv.k, 0, out, 0, 0, tier, nil, nil, false)
		cCR := dbPricingModelCost(c, kv.k, 0, 0, cr, 0, tier, nil, nil, false)
		cCW := dbPricingModelCost(c, kv.k, 0, 0, 0, cc, tier, c1, c5, false)
		for i, v := range []int64{fi, out, cr, cc} {
			tk[i] = pyAddN(pyI(tk[i]), pyI(v)).i
		}
		for i, v := range []float64{cIn, cOut, cCR, cCW} {
			parts[i] += v
		}
		n := pyAddN(pyAddN(pyAddN(pyI(fi), pyI(out)), pyI(cr)), pyI(cc)).i
		cost := pyRoundN(pyFl(cIn+cOut+cCR+cCW), 4).f
		rows = append(rows, mrow{pyObj{{"model", kv.k}, {"priced", dbPricingIsPriced(c, kv.k, tier)},
			{"tokens", n}, {"cost_usd", cost}}, cost, n})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].cost != rows[j].cost {
			return -rows[i].cost < -rows[j].cost
		}
		return -rows[i].tokens < -rows[j].tokens
	})
	models = []any{}
	for _, m := range rows {
		models = append(models, m.obj)
	}
	tokens = pyObj{{"input", tk[0]}, {"output", tk[1]}, {"cache_read", tk[2]}, {"cache_write", tk[3]}}
	return models, tokens, parts
}

// rpSCNumCol is `row[k] or 0` for int(): text would be parsed by int(), so it hands off.
func rpSCNumCol(r rpSCRow, k string) any {
	v := dbTrendsOr0(r[k])
	if _, isStr := v.(string); isStr {
		ptQFail("int() of a text column")
	}
	return v
}

// rpSCCollected is datetime.fromisoformat(str(collected)) for the partial check:
// ok=false is the ValueError / TypeError (aware vs naive) the check swallows.
var rpSCISORe = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{3}|\d{6}))?)?)?(Z|[+-]\d{2}:\d{2})?$`)

func rpSCCollected(s string) (time.Time, bool) {
	m := rpSCISORe.FindStringSubmatch(s)
	if m == nil {
		ptQFail("collected_at that is not a plain isoformat() timestamp")
	}
	if m[8] != "" {
		return time.Time{}, false // aware: comparing it with a naive datetime raises TypeError
	}
	y, mo, d := rpAtoi(m[1]), rpAtoi(m[2]), rpAtoi(m[3])
	hh, mm, ss, us := 0, 0, 0, 0
	if m[4] != "" {
		hh, mm = rpAtoi(m[4]), rpAtoi(m[5])
	}
	if m[6] != "" {
		ss = rpAtoi(m[6])
	}
	if m[7] != "" {
		us = rpAtoi(m[7])
		if len(m[7]) == 3 {
			us *= 1000
		}
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || hh > 23 || mm > 59 || ss > 59 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, hh, mm, ss, us*1000, time.UTC)
	if t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

// rpSCPartialGrown is the transcript-grew check of _session_cost_entry.
func rpSCPartialGrown(c *dbCtx, r rpSCRow) bool {
	if !ptQTruthy(r["jsonl_path"]) || !ptQTruthy(r["collected_at"]) {
		return false
	}
	jp, _ := r.str("jsonl_path")
	st, err := os.Stat(jp)
	if err != nil {
		return false
	}
	collected, ok := rpSCCollected(rpStr(r["collected_at"]))
	if !ok {
		return false
	}
	us := int64(math.Round(float64(st.ModTime().UnixNano()) / 1000))
	lt := time.UnixMicro(us).In(c.Loc)
	wall := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), time.UTC)
	return wall.After(collected.Add(60 * time.Second))
}

// rpSCEntry is _session_cost_entry(row, tier, date_filter, current_id); priced
// is returned for the in-window sum.
func rpSCEntry(c *dbCtx, r rpSCRow, tier, dateFilter, currentID string) (pyObj, rpSCPriced) {
	p := rpSCPrice(c, r, tier)
	total := p.total
	models, tokens, parts := rpSCComponents(c, p, r, tier)
	subagents := dbPricingSafeJSONDict(r["subagents_json"])
	subCount := pyI(0)
	for _, kv := range subagents {
		switch kv.v.(type) {
		case bool, int64, float64:
			subCount = pyAddN(subCount, pyI(colPyInt(kv.v)))
		default:
			if n, ok := ptQNumOf(kv.v); ok {
				subCount = pyAddN(subCount, pyI(colPyInt(n.value())))
			}
		}
	}
	main := total
	sub := 0.0
	if p.hasDaily {
		main = p.main
		if total < main {
			main = total
		}
		if d := total - main; d > 0.0 {
			sub = d
		}
	}
	adjustment := total - pySumN(pyFl(parts[0]), pyFl(parts[1]), pyFl(parts[2]), pyFl(parts[3])).float()
	seen := map[string]bool{}
	var days []string
	for _, sl := range p.slices {
		if sl.date != "" && !seen[sl.date] {
			seen[sl.date] = true
			days = append(days, sl.date)
		}
	}
	sort.Strings(days)
	sid := rpSCRowID(r)
	partial := false
	var reason any
	if currentID != "" && strings.HasPrefix(sid, currentID) {
		partial, reason = true, "this is the current session; it is collected again when it ends"
	} else if rpSCPartialGrown(c, r) {
		partial, reason = true, "the transcript grew after it was collected"
	}
	var topic, slug any
	if ptQTruthy(r["topic"]) {
		s, _ := r.str("topic")
		topic = rpNoneStr(colStripANSI(s))
	}
	if ptQTruthy(r["slug"]) {
		s, _ := r.str("slug")
		slug = rpNoneStr(colStripANSI(s))
	}
	project := ""
	if ptQTruthy(r["project"]) {
		project, _ = r.str("project")
	}
	kind := "session"
	if ptQTruthy(r["is_sidechain"]) {
		kind = "delegated"
	}
	dur := dbTrendsN(rpSCNumCol(r, "duration_minutes"))
	round4 := func(f float64) float64 { return pyRoundN(pyFl(f), 4).f }
	cost := pyObj{
		{"input", round4(parts[0])}, {"output", round4(parts[1])},
		{"cache_read", round4(parts[2])}, {"cache_write", round4(parts[3])},
		{"total", round4(total)}, {"main_thread", round4(main)}, {"subagents", round4(sub)},
	}
	if math.Abs(adjustment) >= 0.0001 {
		cost = append(cost, pyKV{"long_context_adjustment", round4(adjustment)})
	}
	if dateFilter != "" {
		var on []pyNum
		for _, sl := range p.slices {
			if sl.date == dateFilter {
				on = append(on, pyFl(sl.cost))
			}
		}
		cost = append(cost, pyKV{"on_date", pyRoundN(pySumN(on...), 4).value()})
	}
	entry := pyObj{
		{"session_id", sid},
		{"date", r["date"]},
		{"days", rpStrList(days)},
		{"topic", topic},
		{"slug", slug},
		{"project", colStripANSI(colCleanProjectName(project))},
		{"kind", kind},
		{"origin", r["origin"]},
		{"duration_minutes", pyRoundN(pyFl(dur.float()), 1).f},
		{"api_calls", colPyInt(rpSCNumCol(r, "api_calls"))},
		{"models", models},
		{"tokens", tokens},
		{"cost_usd", cost},
		{"subagents", pyObj{{"count", subCount.i}, {"types", subagents},
			{"included", p.hasDaily || subCount.i == 0}}},
		{"unpriced_tokens", p.unpriced},
		{"collected_at", r["collected_at"]},
		{"partial", partial},
		{"partial_reason", reason},
		{"activity_complete", p.activityComplete},
	}
	return entry, p
}

// ---- query ------------------------------------------------------------------------------------

// rpSCQuery is session_cost_query(argv).
func rpSCQuery(c *dbCtx, argv []string) pyObj {
	today := c.Now().In(c.Loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	opts, perr := rpSCParse(argv, today)
	tier := dbSmallPricingTier(c)
	var days any
	if opts.days != 0 {
		days = opts.days
	}
	query := pyObj{{"words", rpStrList(opts.words)}, {"id", rpNoneStr(opts.id)}, {"date", rpNoneStr(opts.date)}, {"days", days}}
	out := pyObj{
		{"db", c.TrendsDB},
		{"basis", strings.Replace(rpSCBasis, "{tier}", dbSmallPricingTierLabel(tier), 1)},
		{"query", query},
		{"sessions", []any{}},
		{"match_count", int64(0)},
		{"total_cost_usd", 0.0},
		{"closest", []any{}},
		{"note", nil},
	}
	if perr != "" {
		return append(out, pyKV{"error", perr})
	}
	if _, err := os.Stat(c.TrendsDB); err != nil {
		return append(out, pyKV{"error", "No Token Optimizer history yet (no trends database at this " +
			"path). Sessions are collected when they end."})
	}
	db, mode := rpSCOpen(c.TrendsDB)
	defer db.close()
	out = append(out, pyKV{"read_mode", mode})
	currentID := rpPyStrip(c.Getenv("CLAUDE_CODE_SESSION_ID"))
	currentID = rpPyLowerASCII(currentID)

	info, err := db.query("PRAGMA table_info(session_log)")
	if err != nil {
		ptQFail("PRAGMA table_info failed (Python prints SQLite's message)")
	}
	cols := map[string]bool{}
	for _, r := range info {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	names := strings.Split(rpSCCols, ",")
	sel := make([]string, len(names))
	for i, n := range names {
		names[i] = strings.TrimSpace(n)
		if cols[names[i]] {
			sel[i] = names[i]
		} else {
			sel[i] = "NULL AS " + names[i]
		}
	}
	var params []any
	var where []string
	cutoff := ""
	if opts.date != "" {
		if cols["daily_usage_json"] {
			where = append(where, "EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(daily_usage_json) THEN daily_usage_json ELSE '{}' END) WHERE key = ?)")
			params = append(params, opts.date)
		} else {
			where = append(where, "0")
		}
	} else if opts.id == "" {
		d := opts.days
		if d == 0 {
			d = 30
		}
		cutoff = today.AddDate(0, 0, -int(d-1)).Format("2006-01-02")
		query = pyObjSet(query, "days", d)
		out = pyObjSet(out, "query", query)
		if cols["daily_usage_json"] {
			where = append(where, "(daily_usage_json IS NULL OR daily_usage_json IN ('{}','null') OR EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(daily_usage_json) THEN daily_usage_json ELSE '{}' END) WHERE length(key)=10 AND date(key)=key AND key >= ?))")
			params = append(params, cutoff)
		}
	}
	sql := "SELECT " + strings.Join(sel, ", ") + " FROM session_log"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	raw, err := db.query(sql+" ORDER BY date DESC, id DESC", params...)
	if err != nil {
		ptQFail("session_log query failed (Python prints SQLite's message)")
	}

	type best struct {
		rank colRank
		row  rpSCRow
	}
	var order []string
	bestBy := map[string]*best{}
	for _, vals := range raw {
		r := rpSCRow{}
		for i, n := range names {
			if _, isBlob := vals[i].([]byte); isBlob {
				ptQFail("blob in session_log")
			}
			r[n] = vals[i]
		}
		key := rpSCRowID(r)
		rank := colSessionRank(rpSCNumCol(r, "message_count"), rpSCNumCol(r, "input_tokens"), rpSCNumCol(r, "output_tokens"))
		if b, ok := bestBy[key]; !ok {
			order = append(order, key)
			bestBy[key] = &best{rank, r}
		} else if rank.cmp(b.rank) > 0 {
			b.rank, b.row = rank, r
		}
	}
	rows := make([]rpSCRow, len(order))
	for i, k := range order {
		rows[i] = bestBy[k].row
	}
	sortKey := func(r rpSCRow) (string, int64) {
		d := ""
		if ptQTruthy(r["date"]) {
			d = rpStr(r["date"])
		}
		return d, colPyInt(rpSCNumCol(r, "id"))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		di, ii := sortKey(rows[i])
		dj, ij := sortKey(rows[j])
		if di != dj {
			return di > dj
		}
		return ii > ij
	})

	idOK := func(r rpSCRow) bool {
		if opts.id == "" {
			return true
		}
		sid := rpPyLowerASCII(rpSCRowID(r))
		jp := ""
		if ptQTruthy(r["jsonl_path"]) {
			jp, _ = r.str("jsonl_path")
		}
		stem := rpPyLowerASCII(mtStem(mtPathName(jp)))
		return strings.HasPrefix(sid, opts.id) || strings.HasPrefix(stem, opts.id)
	}
	dateOK := func(r rpSCRow) bool {
		if opts.date == "" {
			return true
		}
		for _, d := range colActivityDays(dbPricingSafeJSONDict(r["daily_usage_json"])) {
			if d == opts.date {
				return true
			}
		}
		return false
	}
	var scoped, matched []rpSCRow
	for _, r := range rows {
		if idOK(r) && dateOK(r) {
			scoped = append(scoped, r)
		}
	}
	for _, r := range scoped {
		if len(opts.words) == 0 || rpSCWordHits(opts.words, r) == len(opts.words) {
			matched = append(matched, r)
		}
	}
	var entries []pyObj
	var priced []rpSCPriced
	for _, r := range matched {
		e, p := rpSCEntry(c, r, tier, opts.date, currentID)
		entries = append(entries, e)
		priced = append(priced, p)
	}
	switch {
	case opts.id == "" && opts.date == "":
		for i, e := range entries {
			var in []pyNum
			for _, sl := range priced[i].slices {
				if sl.date >= cutoff {
					in = append(in, pyFl(sl.cost))
				}
			}
			cost := rpIdx(e, "cost_usd").(pyObj)
			entries[i] = pyObjSet(e, "cost_usd", append(cost, pyKV{"in_window", pyRoundN(pySumN(in...), 4).value()}))
		}
		out = append(out, pyKV{"total_scope", "dated activity in the requested window; entries retain lifetime totals"})
	case opts.date != "":
		out = append(out, pyKV{"total_scope", "activity on the requested date; entries retain lifetime totals"})
	default:
		out = append(out, pyKV{"total_scope", "session lifetime"})
	}
	all := true
	var sums []pyNum
	for _, e := range entries {
		if !ptQTruthy(rpIdx(e, "activity_complete")) {
			all = false
		}
		cost := rpIdx(e, "cost_usd")
		v := rpGet(cost, "on_date", rpGet(cost, "in_window", rpIdx(cost, "total")))
		sums = append(sums, rpNum(v))
	}
	out = append(out, pyKV{"activity_complete", all})
	out = pyObjSet(out, "match_count", int64(len(entries)))
	out = pyObjSet(out, "total_cost_usd", pyRoundN(pySumN(sums...), 4).value())
	shown := entries
	if int64(len(shown)) > opts.limit {
		shown = shown[:opts.limit]
	}
	list := make([]any, len(shown))
	for i, e := range shown {
		list[i] = e
	}
	out = pyObjSet(out, "sessions", list)
	out = append(out, pyKV{"shown", int64(len(list))})
	if len(entries) > 0 {
		return out
	}

	pool := rows
	if (opts.date != "" || opts.id != "") && len(scoped) > 0 {
		pool = scoped
	}
	if len(opts.words) > 0 {
		pool = append([]rpSCRow{}, pool...)
		hits := make(map[int]int, len(pool))
		idx := make([]int, len(pool))
		for i := range pool {
			idx[i] = i
			hits[i] = rpSCWordHits(opts.words, pool[i])
		}
		sort.SliceStable(idx, func(a, b int) bool { return hits[idx[a]] > hits[idx[b]] })
		sorted := make([]rpSCRow, len(pool))
		for i, k := range idx {
			sorted[i] = pool[k]
		}
		pool = sorted
	}
	var closest []any
	for i, r := range pool {
		if i >= 3 {
			break
		}
		e, _ := rpSCEntry(c, r, tier, opts.date, currentID)
		closest = append(closest, e)
	}
	if closest == nil {
		closest = []any{}
	}
	out = pyObjSet(out, "closest", closest)
	if opts.id != "" {
		if onDisk := rpSCUncollected(c, opts.id); len(onDisk) > 0 {
			out = pyObjSet(out, "note", "That session has a transcript but is not collected yet. "+
				"Collection runs when a session ends; run `measure.py collect` "+
				"to collect now, then ask again.")
			return append(out, pyKV{"uncollected_transcripts", rpStrList(onDisk)})
		}
	}
	return pyObjSet(out, "note", "No collected session matches. Collection runs when a session ends, "+
		"so a session still open (or ended in the last minute) may not be "+
		"here yet.")
}

// rpSCUncollected is _session_cost_uncollected(id_prefix): CLAUDE_DIR/projects/*/{safe}*.jsonl,
// directory order, case-insensitive, first three.
func rpSCUncollected(c *dbCtx, id string) []string {
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	safe := strings.ToLower(b.String())
	if safe == "" {
		return nil
	}
	base := filepath.Join(c.ClaudeDir, "projects")
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return nil
	}
	rpReadDirRaw := func(dir string) []os.DirEntry {
		f, err := os.Open(dir)
		if err != nil {
			return nil
		}
		defer f.Close()
		ents, _ := f.ReadDir(-1)
		return ents
	}
	var out []string
	for _, d := range rpReadDirRaw(base) {
		dir := filepath.Join(base, d.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		for _, e := range rpReadDirRaw(dir) {
			name := e.Name()
			low := strings.ToLower(name)
			if strings.HasPrefix(low, safe) && strings.HasSuffix(low, ".jsonl") && len(low) >= len(safe)+len(".jsonl") {
				out = append(out, filepath.Join(dir, name))
				continue
			}
			for i := 0; i < len(name); i++ {
				if name[i] >= 0x80 {
					ptQFail("non-ASCII transcript name under a case-insensitive glob")
				}
			}
		}
	}
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// ---- printing --------------------------------------------------------------------------------

func rpUSD(v any) string {
	f := 0.0
	if ptQTruthy(v) {
		f = rpNum(v).float()
	}
	if math.Abs(f) >= 1 {
		return "$" + rpF(f, ",.2f")
	}
	return "$" + rpF(f, ".4f")
}

func rpSCFmtTokens(v any) string {
	n := colPyInt(v)
	switch {
	case n >= 1_000_000:
		return rpF(float64(n)/1_000_000, ".1f") + "M"
	case n >= 1_000:
		return rpF(float64(n)/1_000, ".0f") + "K"
	}
	return rpStr(n)
}

func rpSCFmtDuration(v any) string {
	m := pyRound0(pyFl(rpNum(v).float()))
	if m >= 60 {
		return rpStr(m/60) + "h " + rpF(m%60, "02d") + "m"
	}
	return rpStr(m) + "m"
}

func rpSCPrintEntry(o *rpOut, n int, e pyObj, dateFilter string) {
	title := "(untitled session)"
	if t := rpIdx(e, "topic"); ptQTruthy(t) {
		title = rpStr(t)
	} else if s := rpIdx(e, "slug"); ptQTruthy(s) {
		title = rpStr(s)
	}
	days := rpListAny(rpIdx(e, "days"))
	if len(days) == 0 {
		ptQFail("session with no dated activity (Python raises IndexError)")
	}
	when := rpStr(days[0])
	if len(days) != 1 {
		when = rpStr(days[0]) + " to " + rpStr(days[len(days)-1])
	}
	kind := ""
	if rpEq(rpIdx(e, "kind"), "delegated") {
		kind = "  [delegated session]"
	}
	o.P(rpStr(int64(n)) + ". " + title + kind)
	o.P("   " + when + " · project " + rpStr(rpIdx(e, "project")) + " · id " + rpStr(rpIdx(e, "session_id")))
	sub := rpIdx(e, "subagents")
	count := colPyInt(rpIdx(sub, "count"))
	subTxt := ""
	if count != 0 {
		s := "s"
		if count == 1 {
			s = ""
		}
		subTxt = " · " + rpStr(count) + " subagent run" + s
	}
	o.P("   " + rpSCFmtDuration(rpIdx(e, "duration_minutes")) + " · " + rpStr(rpIdx(e, "api_calls")) + " calls" + subTxt)
	var ms []string
	for _, m := range rpListAny(rpIdx(e, "models")) {
		s := rpStr(rpIdx(m, "model")) + " " + rpUSD(rpIdx(m, "cost_usd"))
		if !ptQTruthy(rpIdx(m, "priced")) {
			s += " (no price card)"
		}
		ms = append(ms, s)
	}
	models := strings.Join(ms, " · ")
	if models == "" {
		models = "none recorded"
	}
	o.P("   Models: " + models)
	t := rpIdx(e, "tokens")
	o.P("   Tokens: " + rpSCFmtTokens(rpIdx(t, "input")) + " input · " +
		rpSCFmtTokens(rpIdx(t, "output")) + " output · " +
		rpSCFmtTokens(rpIdx(t, "cache_read")) + " cache read · " +
		rpSCFmtTokens(rpIdx(t, "cache_write")) + " cache write")
	c := rpIdx(e, "cost_usd")
	line := "   Cost:   input " + rpUSD(rpIdx(c, "input")) + " · output " + rpUSD(rpIdx(c, "output")) + " · " +
		"cache read " + rpUSD(rpIdx(c, "cache_read")) + " · cache write " + rpUSD(rpIdx(c, "cache_write"))
	if v, ok := pyObjGet(c.(pyObj), "long_context_adjustment"); ok {
		line += " · long-context " + rpUSD(v)
	}
	o.P(line)
	split := ""
	if (count != 0 || pyGT(rpNum(rpIdx(c, "subagents")), pyI(0))) && ptQTruthy(rpIdx(sub, "included")) {
		split = "  (main thread " + rpUSD(rpIdx(c, "main_thread")) + " + subagents " + rpUSD(rpIdx(c, "subagents")) + ")"
	} else if count != 0 {
		split = "  (main thread only; subagents are added on the next collection)"
	}
	o.P("   Total:  " + rpUSD(rpIdx(c, "total")) + split)
	if v, ok := pyObjGet(c.(pyObj), "on_date"); ok {
		df := "None"
		if dateFilter != "" {
			df = dateFilter
		}
		o.P("   Of which on " + df + ": " + rpUSD(v))
	}
	if ptQTruthy(rpIdx(e, "partial")) {
		o.P("   Partial: " + rpStr(rpIdx(e, "partial_reason")) + " (figures as of " + rpStr(rpIdx(e, "collected_at")) + ").")
	}
}

func runSessionCost(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		c := rpDbCtx()
		defer c.close()
		res := rpSCQuery(c, args)
		errV, _ := pyObjGet(res, "error")
		if containsStr(args, "--json") {
			o.P(pyDumpsIndent(res, false))
			if ptQTruthy(errV) {
				return 1
			}
			return 0
		}
		if ptQTruthy(errV) {
			o.P("[Token Optimizer] " + rpStr(errV))
			return 1
		}
		q := rpIdx(res, "query")
		var scope []string
		if w := rpListAny(rpIdx(q, "words")); len(w) > 0 {
			parts := make([]string, len(w))
			for i, x := range w {
				parts[i] = rpStr(x)
			}
			scope = append(scope, "“"+strings.Join(parts, " ")+"”")
		}
		if id := rpIdx(q, "id"); ptQTruthy(id) {
			scope = append(scope, "id "+rpStr(id))
		}
		date := rpIdx(q, "date")
		if ptQTruthy(date) {
			scope = append(scope, "on "+rpStr(date))
		} else if d := rpGet(q, "days", nil); ptQTruthy(d) {
			scope = append(scope, "in the last "+rpStr(d)+" days")
		}
		scopeTxt := strings.Join(scope, " ")
		if scopeTxt == "" {
			scopeTxt = "all sessions"
		}
		df := ""
		if ptQTruthy(date) {
			df = rpStr(date)
		}
		if n := colPyInt(rpIdx(res, "match_count")); n != 0 {
			s := "s"
			if n == 1 {
				s = ""
			}
			line := "Session cost: " + rpStr(n) + " session" + s + " " + scopeTxt
			if n > 1 {
				line += ", " + rpUSD(rpIdx(res, "total_cost_usd")) + " in total"
			}
			o.P(line)
			if shown := colPyInt(rpIdx(res, "shown")); shown < n {
				o.P("(showing the newest " + rpStr(shown) + "; --limit N shows more)")
			}
			o.P("")
			for i, e := range rpListAny(rpIdx(res, "sessions")) {
				rpSCPrintEntry(o, i+1, e.(pyObj), df)
				o.P("")
			}
		} else {
			o.P("Session cost: no session matches " + scopeTxt + ".")
			if note := rpGet(res, "note", nil); ptQTruthy(note) {
				o.P(rpStr(note))
			}
			if cl := rpListAny(rpIdx(res, "closest")); len(cl) > 0 {
				o.P("")
				o.P("Closest sessions:")
				o.P("")
				for i, e := range cl {
					rpSCPrintEntry(o, i+1, e.(pyObj), df)
					o.P("")
				}
			}
		}
		o.P("Basis: " + rpStr(rpIdx(res, "basis")))
		if rpEq(rpGet(res, "read_mode", nil), "snapshot") {
			o.P("Read from a lock-free snapshot; the very latest writes may be missing.")
		}
		return 0
	})
}
