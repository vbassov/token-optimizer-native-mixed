//go:build windows

package report

// rp_session_cost_windows.go: `session-cost` (savings.py session_cost_main,
// session_cost_query, _session_cost_parse_args, _session_cost_open_db,
// _session_cost_entry, _session_cost_components, _print_session_cost_entry;
// sessions._price_session_row for the rows it reads). Strictly read-only.
//
// Hand-offs: text with a character newer than Unicode 15.0 that NFKC or
// casefold would touch (CPython 3.12 leaves it as it is), a date word or
// an --id / session id with such a character, a year before 1000, a
// transcript name holding U+FFFD, a trends.db that no read-only mode opens or a query
// error (Python prints SQLite's message), a collected_at that is not a plain
// isoformat() timestamp, blob columns, and a text answer for a session with
// no dated activity (Python raises IndexError there).

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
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

var rpSCIDRe = pyx.LazyRe(`^[0-9a-fA-F]{8}[0-9a-fA-F-]*$`)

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
	if !utf8.ValidString(s) {
		pyx.PtQFail("session-cost text this port cannot normalize")
	}
	for _, r := range s {
		if pyx.NewerThanPython(r) && !rpSCInert(r) {
			pyx.PtQFail("session-cost text with a character newer than Unicode 15.0")
		}
	}
	// unicodedata.normalize("NFKC", s).casefold(): x/text's NFKC and full
	// case folding (CaseFolding.txt C+F, as str.casefold). For characters
	// assigned by Unicode 15.0 CPython 3.12 agrees with x/text's newer
	// tables (normalization and case-folding stability); a newer character
	// is let through only when it is inert under both, as an unknown
	// character is to an older CPython.
	return cases.Fold().String(norm.NFKC.String(s))
}

// rpSCInert reports whether r passes NFKC and casefold untouched without
// touching its neighbours: no decomposition, combining class 0, no
// composition with either side, no case folding.
func rpSCInert(r rune) bool {
	p := norm.NFKC.PropertiesString(string(r))
	if p.CCC() != 0 || len(p.Decomposition()) != 0 || !p.BoundaryBefore() || !p.BoundaryAfter() {
		return false
	}
	return cases.Fold().String(string(r)) == string(r)
}

// rpPyLowerASCII is str.lower() (maint.MtLower: exact, or a hand-off).
func rpPyLowerASCII(s string) string { return maint.MtLower(s) }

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
	// _SESSION_COST_DATE_RX (\d: any Nd digit), then strptime("%Y-%m-%d"):
	// Y is \d\d\d\d, m is 1[0-2]|0[1-9] (ASCII only), d is 3[0-1]|[1-2]\d|0[1-9]
	// (only the second digit after 1 or 2 may be non-ASCII); int() reads any
	// Nd digit.
	ascii := make([]byte, 10)
	for i, r := range rs {
		if i == 4 || i == 7 {
			ascii[i] = '-'
			continue
		}
		if !unicode.IsDigit(r) {
			return ""
		}
		if r > '9' {
			if pyx.NewerThanPython(r) {
				pyx.PtQFail("date word with a digit newer than Unicode 15.0")
			}
			if i == 5 || i == 6 || i == 8 || i == 9 && rs[8] != '1' && rs[8] != '2' {
				return "" // strptime raises ValueError
			}
		}
		ascii[i] = byte('0' + checkpoint.RpDigitValue(r))
	}
	w = string(ascii)
	y, m, d := rpAtoi(w[:4]), rpAtoi(w[5:7]), rpAtoi(w[8:10])
	if y < 1 || m < 1 || m > 12 || d < 1 {
		return ""
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return ""
	}
	if y < 1000 {
		pyx.PtQFail("strftime of a year before 1000")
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
					pyx.PtQFail("--id of blank text") // opts["id"] = "" (falsy, not None)
				}
			case "--date":
				d := rpSCResolveDate(val, today)
				if d == "" {
					return o, "--date takes YYYY-MM-DD, today or yesterday (got " + sessionstart.SsDmn2PyRepr(val) + ")"
				}
				o.date = d
			default:
				n, ok := cmdmisc.ExPyInt(val)
				if !ok {
					return o, a + " takes a whole number (got " + sessionstart.SsDmn2PyRepr(val) + ")"
				}
				if n.Sign() < 1 {
					return o, a + " must be at least 1"
				}
				if !n.IsInt64() || a == "--days" && n.Int64() > 700_000 {
					pyx.PtQFail("session-cost window beyond the date range")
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
			if rpSCIDRe().MatchString(w) && o.id == "" {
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
func rpSCOpen(dbPath string) (*platform.SqlDB, string) {
	p := platform.ResolveLoose(dbPath)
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
		db, err := platform.SqlConnectURI(codemap.CmFileURI(p, a.query), 1500*time.Millisecond)
		if err != nil {
			continue
		}
		if _, err := db.Exec("PRAGMA query_only=1"); err != nil {
			db.Close()
			continue
		}
		if _, err := db.Query("SELECT 1 FROM session_log LIMIT 1"); err != nil {
			db.Close()
			continue
		}
		return db, a.mode
	}
	pyx.PtQFail("trends.db unreadable read-only (Python prints SQLite's message)")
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
	pyx.PtQFail("session_log." + k + " that is not text")
	return "", false
}

// text is str(v) of a truthy scalar column ("" for a falsy one).
func (r rpSCRow) text(k string) string {
	v := r[k]
	if !pyx.PtQTruthy(v) {
		return ""
	}
	return rpStr(v)
}

// rpSCRowID is _session_cost_row_id(row).
func rpSCRowID(r rpSCRow) string {
	if pyx.PtQTruthy(r["session_uuid"]) {
		return rpStr(r["session_uuid"])
	}
	if pyx.PtQTruthy(r["jsonl_path"]) {
		jp, _ := r.str("jsonl_path")
		return maint.MtStem(maint.MtPathName(jp))
	}
	return "row-" + rpStr(r["id"])
}

// rpSCHaystack is _session_cost_haystack(row).
func rpSCHaystack(r rpSCRow) string {
	project := ""
	if pyx.PtQTruthy(r["project"]) {
		project, _ = r.str("project")
	}
	var parts []string
	for _, p := range []string{r.text("topic"), r.text("slug"), project, collect.ColCleanProjectName(project)} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if pyx.PtQTruthy(r["jsonl_path"]) {
		jp, _ := r.str("jsonl_path")
		if n := maint.MtPathName(maint.MtPathParent(jp)); n != "" {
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
		if pyx.RuneLen(w) <= 3 && tokens[w] || pyx.RuneLen(w) > 3 && strings.Contains(hay, w) {
			hits++
		}
	}
	return hits
}

// ---- pricing -------------------------------------------------------------------------------

type rpSCPriced struct {
	main, total      float64
	slices           []analytics.DbTrendsSlice
	hasDaily         bool
	activityComplete bool
	unpriced         int64
	dom              string
	mb, du           pyx.JsonObj
}

// rpSCPrice is sessions._price_session_row(sr, pricing_tier) for a session-cost row.
func rpSCPrice(c *dbcore.DbCtx, r rpSCRow, tier string) rpSCPriced {
	inp := analytics.DbTrendsN(analytics.DbTrendsOr0(r["input_tokens"]))
	out := analytics.DbTrendsN(analytics.DbTrendsOr0(r["output_tokens"]))
	chr := analytics.DbTrendsN(analytics.DbTrendsOr0(r["cache_hit_rate"]))
	cacheReadEst := pyx.I(pyx.PtQSafeInt(pyx.MulN(inp, chr).Value()))
	cc1h := analytics.DbTrendsN(analytics.DbTrendsOr0(r["cache_create_1h_tokens"]))
	cc5m := analytics.DbTrendsN(analytics.DbTrendsOr0(r["cache_create_5m_tokens"]))
	ccTotal := pyx.AddN(cc1h, cc5m)
	uncached := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(inp, cacheReadEst), ccTotal))

	mu := dbcore.DbPricingSafeJSONDict(r["model_usage_json"])
	dom := "unknown"
	if len(mu) > 0 {
		var best pyx.Num
		dom = mu[0].K
		for i, kv := range mu {
			if len(mu) == 1 {
				break
			}
			n, ok := pyx.PtQNumOf(kv.V)
			if !ok {
				pyx.PtQFail("model_usage value that is not a number")
			}
			if i == 0 || pyx.GT(n, best) {
				dom, best = kv.K, n
			}
		}
	}
	mb := dbcore.DbPricingSafeJSONDict(r["model_usage_breakdown_json"])
	du := dbcore.DbPricingSafeJSONDict(r["daily_usage_json"])
	if len(mb) > 0 {
		analytics.DbTrendsPriceBuckets(c, mb, tier)
	} else {
		dbcore.DbPricingIsPriced(c, dom, tier)
	}
	split := cc1h.Truthy() || cc5m.Truthy()
	var a1, a5 any
	if split {
		a1, a5 = cc1h.Value(), cc5m.Value()
	}
	sessionCost := dbcore.DbPricingCostFromBreakdown(c, mb, tier, a1, a5)
	if sessionCost == 0.0 {
		if split {
			sessionCost = dbcore.DbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, &cc1h, &cc5m, false)
		} else {
			sessionCost = dbcore.DbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, nil, nil, false)
		}
	}
	res := rpSCPriced{main: sessionCost, dom: dom, mb: mb, du: du, hasDaily: len(du) > 0}
	valid := map[string]bool{}
	for _, d := range store.ColActivityDays(du) {
		valid[d] = true
	}
	res.activityComplete = len(du) > 0 && len(valid) == len(du)
	if len(du) == 0 {
		res.total = sessionCost
		return res
	}
	var days []string
	byDay := map[string]pyx.JsonObj{}
	for _, kv := range du {
		dayMB, ok := kv.V.(pyx.JsonObj)
		if !ok || !valid[kv.K] {
			continue
		}
		merged := collect.ColMergeDailyUsage(pyx.JsonObj{}, pyx.JsonObj{{K: "_", V: dayMB}})
		if _, seen := byDay[kv.K]; !seen {
			days = append(days, kv.K)
		}
		m, _ := pyx.JsonObjGet(merged, "_")
		mo, _ := m.(pyx.JsonObj)
		byDay[kv.K] = mo
	}
	sort.Strings(days)
	for _, day := range days {
		dayMB := byDay[day]
		sl := analytics.DbTrendsSlice{Date: day, Cost: dbcore.DbPricingCostFromBreakdown(c, dayMB, tier, nil, nil)}
		sl.Priced, sl.Unpriced = analytics.DbTrendsPriceBuckets(c, dayMB, tier)
		res.slices = append(res.slices, sl)
		res.unpriced = pyx.AddN(pyx.I(res.unpriced), pyx.I(sl.Unpriced)).I
	}
	var costs []pyx.Num
	for _, kv := range du {
		if models, ok := kv.V.(pyx.JsonObj); ok {
			costs = append(costs, pyx.Fl(dbcore.DbPricingCostFromBreakdown(c, models, tier, nil, nil)))
		}
	}
	res.total = pyx.SumN(costs...).Float()
	return res
}

// rpSCComponents is _session_cost_components(priced, row, tier).
func rpSCComponents(c *dbcore.DbCtx, p rpSCPriced, r rpSCRow, tier string) (models []any, tokens pyx.JsonObj, parts [4]float64) {
	var buckets pyx.JsonObj
	switch {
	case p.hasDaily:
		acc := pyx.JsonObj{}
		for _, kv := range p.du {
			if d, ok := kv.V.(pyx.JsonObj); ok {
				acc = collect.ColMergeDailyUsage(acc, pyx.JsonObj{{K: "_", V: d}})
			}
		}
		b, _ := pyx.JsonObjGet(acc, "_")
		buckets, _ = b.(pyx.JsonObj)
	case len(p.mb) > 0:
		for _, kv := range p.mb {
			if _, ok := kv.V.(pyx.JsonObj); ok {
				buckets = quality.JsonObjSet(buckets, kv.K, kv.V)
			}
		}
	default:
		inp := collect.ColPyInt(rpSCNumCol(r, "input_tokens"))
		cr := pyx.PtQSafeInt(pyx.MulN(pyx.I(inp), analytics.DbTrendsN(analytics.DbTrendsOr0(r["cache_hit_rate"]))).Value())
		cc1 := collect.ColPyInt(rpSCNumCol(r, "cache_create_1h_tokens"))
		cc5 := collect.ColPyInt(rpSCNumCol(r, "cache_create_5m_tokens"))
		fresh := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(pyx.SubN(pyx.I(inp), pyx.I(cr)), pyx.I(cc1)), pyx.I(cc5))).I
		buckets = pyx.JsonObj{{K: p.dom, V: pyx.JsonObj{
			{K: "fresh_input", V: fresh}, {K: "cache_read", V: cr}, {K: "cache_create", V: pyx.AddN(pyx.I(cc1), pyx.I(cc5)).I},
			{K: "cache_create_1h", V: cc1}, {K: "cache_create_5m", V: cc5},
			{K: "output", V: collect.ColPyInt(rpSCNumCol(r, "output_tokens"))}}}}
	}
	var tk [4]int64 // input, output, cache_read, cache_write
	type mrow struct {
		obj    pyx.JsonObj
		cost   float64
		tokens int64
	}
	var rows []mrow
	for _, kv := range buckets {
		pp := kv.V.(pyx.JsonObj)
		get := func(k string) int64 {
			v, _ := pyx.JsonObjGet(pp, k)
			return collect.ColPyInt(v)
		}
		fi, out, cr, cc := get("fresh_input"), get("output"), get("cache_read"), get("cache_create")
		_, h1 := pyx.JsonObjGet(pp, "cache_create_1h")
		_, h5 := pyx.JsonObjGet(pp, "cache_create_5m")
		var c1, c5 *int64
		if h1 || h5 {
			a, b := get("cache_create_1h"), get("cache_create_5m")
			c1, c5 = &a, &b
		}
		cIn := dbcore.DbPricingModelCost(c, kv.K, fi, 0, 0, 0, tier, nil, nil, false)
		cOut := dbcore.DbPricingModelCost(c, kv.K, 0, out, 0, 0, tier, nil, nil, false)
		cCR := dbcore.DbPricingModelCost(c, kv.K, 0, 0, cr, 0, tier, nil, nil, false)
		cCW := dbcore.DbPricingModelCost(c, kv.K, 0, 0, 0, cc, tier, c1, c5, false)
		for i, v := range []int64{fi, out, cr, cc} {
			tk[i] = pyx.AddN(pyx.I(tk[i]), pyx.I(v)).I
		}
		for i, v := range []float64{cIn, cOut, cCR, cCW} {
			parts[i] += v
		}
		n := pyx.AddN(pyx.AddN(pyx.AddN(pyx.I(fi), pyx.I(out)), pyx.I(cr)), pyx.I(cc)).I
		cost := pyx.RoundN(pyx.Fl(cIn+cOut+cCR+cCW), 4).F
		rows = append(rows, mrow{pyx.JsonObj{{K: "model", V: kv.K}, {K: "priced", V: dbcore.DbPricingIsPriced(c, kv.K, tier)},
			{K: "tokens", V: n}, {K: "cost_usd", V: cost}}, cost, n})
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
	tokens = pyx.JsonObj{{K: "input", V: tk[0]}, {K: "output", V: tk[1]}, {K: "cache_read", V: tk[2]}, {K: "cache_write", V: tk[3]}}
	return models, tokens, parts
}

// rpSCNumCol is `row[k] or 0` for int(): text would be parsed by int(), so it hands off.
func rpSCNumCol(r rpSCRow, k string) any {
	v := analytics.DbTrendsOr0(r[k])
	if _, isStr := v.(string); isStr {
		pyx.PtQFail("int() of a text column")
	}
	return v
}

// rpSCCollected is datetime.fromisoformat(str(collected)) for the partial check:
// ok=false is the ValueError / TypeError (aware vs naive) the check swallows.
var rpSCISORe = pyx.LazyRe(`^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{3}|\d{6}))?)?)?(Z|[+-]\d{2}:\d{2})?$`)

func rpSCCollected(s string) (time.Time, bool) {
	m := rpSCISORe().FindStringSubmatch(s)
	if m == nil {
		pyx.PtQFail("collected_at that is not a plain isoformat() timestamp")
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
func rpSCPartialGrown(c *dbcore.DbCtx, r rpSCRow) bool {
	if !pyx.PtQTruthy(r["jsonl_path"]) || !pyx.PtQTruthy(r["collected_at"]) {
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
func rpSCEntry(c *dbcore.DbCtx, r rpSCRow, tier, dateFilter, currentID string) (pyx.JsonObj, rpSCPriced) {
	p := rpSCPrice(c, r, tier)
	total := p.total
	models, tokens, parts := rpSCComponents(c, p, r, tier)
	subagents := dbcore.DbPricingSafeJSONDict(r["subagents_json"])
	subCount := pyx.I(0)
	for _, kv := range subagents {
		switch kv.V.(type) {
		case bool, int64, float64:
			subCount = pyx.AddN(subCount, pyx.I(collect.ColPyInt(kv.V)))
		default:
			if n, ok := pyx.PtQNumOf(kv.V); ok {
				subCount = pyx.AddN(subCount, pyx.I(collect.ColPyInt(n.Value())))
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
	adjustment := total - pyx.SumN(pyx.Fl(parts[0]), pyx.Fl(parts[1]), pyx.Fl(parts[2]), pyx.Fl(parts[3])).Float()
	seen := map[string]bool{}
	var days []string
	for _, sl := range p.slices {
		if sl.Date != "" && !seen[sl.Date] {
			seen[sl.Date] = true
			days = append(days, sl.Date)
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
	if pyx.PtQTruthy(r["topic"]) {
		s, _ := r.str("topic")
		topic = rpNoneStr(ledger.ColStripANSI(s))
	}
	if pyx.PtQTruthy(r["slug"]) {
		s, _ := r.str("slug")
		slug = rpNoneStr(ledger.ColStripANSI(s))
	}
	project := ""
	if pyx.PtQTruthy(r["project"]) {
		project, _ = r.str("project")
	}
	kind := "session"
	if pyx.PtQTruthy(r["is_sidechain"]) {
		kind = "delegated"
	}
	dur := analytics.DbTrendsN(rpSCNumCol(r, "duration_minutes"))
	round4 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 4).F }
	cost := pyx.JsonObj{
		{K: "input", V: round4(parts[0])}, {K: "output", V: round4(parts[1])},
		{K: "cache_read", V: round4(parts[2])}, {K: "cache_write", V: round4(parts[3])},
		{K: "total", V: round4(total)}, {K: "main_thread", V: round4(main)}, {K: "subagents", V: round4(sub)},
	}
	if math.Abs(adjustment) >= 0.0001 {
		cost = append(cost, pyx.JsonKV{K: "long_context_adjustment", V: round4(adjustment)})
	}
	if dateFilter != "" {
		var on []pyx.Num
		for _, sl := range p.slices {
			if sl.Date == dateFilter {
				on = append(on, pyx.Fl(sl.Cost))
			}
		}
		cost = append(cost, pyx.JsonKV{K: "on_date", V: pyx.RoundN(pyx.SumN(on...), 4).Value()})
	}
	entry := pyx.JsonObj{
		{K: "session_id", V: sid},
		{K: "date", V: r["date"]},
		{K: "days", V: rpStrList(days)},
		{K: "topic", V: topic},
		{K: "slug", V: slug},
		{K: "project", V: ledger.ColStripANSI(collect.ColCleanProjectName(project))},
		{K: "kind", V: kind},
		{K: "origin", V: r["origin"]},
		{K: "duration_minutes", V: pyx.RoundN(pyx.Fl(dur.Float()), 1).F},
		{K: "api_calls", V: collect.ColPyInt(rpSCNumCol(r, "api_calls"))},
		{K: "models", V: models},
		{K: "tokens", V: tokens},
		{K: "cost_usd", V: cost},
		{K: "subagents", V: pyx.JsonObj{{K: "count", V: subCount.I}, {K: "types", V: subagents},
			{K: "included", V: p.hasDaily || subCount.I == 0}}},
		{K: "unpriced_tokens", V: p.unpriced},
		{K: "collected_at", V: r["collected_at"]},
		{K: "partial", V: partial},
		{K: "partial_reason", V: reason},
		{K: "activity_complete", V: p.activityComplete},
	}
	return entry, p
}

// ---- query ------------------------------------------------------------------------------------

// rpSCQuery is session_cost_query(argv).
func rpSCQuery(c *dbcore.DbCtx, argv []string) pyx.JsonObj {
	today := c.Now().In(c.Loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	opts, perr := rpSCParse(argv, today)
	tier := analytics.DbSmallPricingTier(c)
	var days any
	if opts.days != 0 {
		days = opts.days
	}
	query := pyx.JsonObj{{K: "words", V: rpStrList(opts.words)}, {K: "id", V: rpNoneStr(opts.id)}, {K: "date", V: rpNoneStr(opts.date)}, {K: "days", V: days}}
	out := pyx.JsonObj{
		{K: "db", V: c.TrendsDB},
		{K: "basis", V: strings.Replace(rpSCBasis, "{tier}", analytics.DbSmallPricingTierLabel(tier), 1)},
		{K: "query", V: query},
		{K: "sessions", V: []any{}},
		{K: "match_count", V: int64(0)},
		{K: "total_cost_usd", V: 0.0},
		{K: "closest", V: []any{}},
		{K: "note", V: nil},
	}
	if perr != "" {
		return append(out, pyx.JsonKV{K: "error", V: perr})
	}
	if _, err := os.Stat(c.TrendsDB); err != nil {
		return append(out, pyx.JsonKV{K: "error", V: "No Token Optimizer history yet (no trends database at this " +
			"path). Sessions are collected when they end."})
	}
	db, mode := rpSCOpen(c.TrendsDB)
	defer db.Close()
	out = append(out, pyx.JsonKV{K: "read_mode", V: mode})
	currentID := rpPyStrip(c.Getenv("CLAUDE_CODE_SESSION_ID"))
	currentID = rpPyLowerASCII(currentID)

	info, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		pyx.PtQFail("PRAGMA table_info failed (Python prints SQLite's message)")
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
		query = quality.JsonObjSet(query, "days", d)
		out = quality.JsonObjSet(out, "query", query)
		if cols["daily_usage_json"] {
			where = append(where, "(daily_usage_json IS NULL OR daily_usage_json IN ('{}','null') OR EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(daily_usage_json) THEN daily_usage_json ELSE '{}' END) WHERE length(key)=10 AND date(key)=key AND key >= ?))")
			params = append(params, cutoff)
		}
	}
	sql := "SELECT " + strings.Join(sel, ", ") + " FROM session_log"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	raw, err := db.Query(sql+" ORDER BY date DESC, id DESC", params...)
	if err != nil {
		pyx.PtQFail("session_log query failed (Python prints SQLite's message)")
	}

	type best struct {
		rank collect.ColRank
		row  rpSCRow
	}
	var order []string
	bestBy := map[string]*best{}
	for _, vals := range raw {
		r := rpSCRow{}
		for i, n := range names {
			if _, isBlob := vals[i].([]byte); isBlob {
				pyx.PtQFail("blob in session_log")
			}
			r[n] = vals[i]
		}
		key := rpSCRowID(r)
		rank := collect.ColSessionRank(rpSCNumCol(r, "message_count"), rpSCNumCol(r, "input_tokens"), rpSCNumCol(r, "output_tokens"))
		if b, ok := bestBy[key]; !ok {
			order = append(order, key)
			bestBy[key] = &best{rank, r}
		} else if rank.Cmp(b.rank) > 0 {
			b.rank, b.row = rank, r
		}
	}
	rows := make([]rpSCRow, len(order))
	for i, k := range order {
		rows[i] = bestBy[k].row
	}
	sortKey := func(r rpSCRow) (string, int64) {
		d := ""
		if pyx.PtQTruthy(r["date"]) {
			d = rpStr(r["date"])
		}
		return d, collect.ColPyInt(rpSCNumCol(r, "id"))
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
		if pyx.PtQTruthy(r["jsonl_path"]) {
			jp, _ = r.str("jsonl_path")
		}
		stem := rpPyLowerASCII(maint.MtStem(maint.MtPathName(jp)))
		return strings.HasPrefix(sid, opts.id) || strings.HasPrefix(stem, opts.id)
	}
	dateOK := func(r rpSCRow) bool {
		if opts.date == "" {
			return true
		}
		for _, d := range store.ColActivityDays(dbcore.DbPricingSafeJSONDict(r["daily_usage_json"])) {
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
	var entries []pyx.JsonObj
	var priced []rpSCPriced
	for _, r := range matched {
		e, p := rpSCEntry(c, r, tier, opts.date, currentID)
		entries = append(entries, e)
		priced = append(priced, p)
	}
	switch {
	case opts.id == "" && opts.date == "":
		for i, e := range entries {
			var in []pyx.Num
			for _, sl := range priced[i].slices {
				if sl.Date >= cutoff {
					in = append(in, pyx.Fl(sl.Cost))
				}
			}
			cost := rpIdx(e, "cost_usd").(pyx.JsonObj)
			entries[i] = quality.JsonObjSet(e, "cost_usd", append(cost, pyx.JsonKV{K: "in_window", V: pyx.RoundN(pyx.SumN(in...), 4).Value()}))
		}
		out = append(out, pyx.JsonKV{K: "total_scope", V: "dated activity in the requested window; entries retain lifetime totals"})
	case opts.date != "":
		out = append(out, pyx.JsonKV{K: "total_scope", V: "activity on the requested date; entries retain lifetime totals"})
	default:
		out = append(out, pyx.JsonKV{K: "total_scope", V: "session lifetime"})
	}
	all := true
	var sums []pyx.Num
	for _, e := range entries {
		if !pyx.PtQTruthy(rpIdx(e, "activity_complete")) {
			all = false
		}
		cost := rpIdx(e, "cost_usd")
		v := cmdmisc.RpGet(cost, "on_date", cmdmisc.RpGet(cost, "in_window", rpIdx(cost, "total")))
		sums = append(sums, rpNum(v))
	}
	out = append(out, pyx.JsonKV{K: "activity_complete", V: all})
	out = quality.JsonObjSet(out, "match_count", int64(len(entries)))
	out = quality.JsonObjSet(out, "total_cost_usd", pyx.RoundN(pyx.SumN(sums...), 4).Value())
	shown := entries
	if int64(len(shown)) > opts.limit {
		shown = shown[:opts.limit]
	}
	list := make([]any, len(shown))
	for i, e := range shown {
		list[i] = e
	}
	out = quality.JsonObjSet(out, "sessions", list)
	out = append(out, pyx.JsonKV{K: "shown", V: int64(len(list))})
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
	out = quality.JsonObjSet(out, "closest", closest)
	if opts.id != "" {
		if onDisk := rpSCUncollected(c, opts.id); len(onDisk) > 0 {
			out = quality.JsonObjSet(out, "note", "That session has a transcript but is not collected yet. "+
				"Collection runs when a session ends; run `"+keepwarm.McCmdText(dbcore.ExFindPluginRoot(), "measure.py")+" collect` "+
				"to collect now, then ask again.")
			return append(out, pyx.JsonKV{K: "uncollected_transcripts", V: rpStrList(onDisk)})
		}
	}
	return quality.JsonObjSet(out, "note", "No collected session matches. Collection runs when a session ends, "+
		"so a session still open (or ended in the last minute) may not be "+
		"here yet.")
}

// rpSCGlobMatch is pathlib's (CPython 3.12) re.compile(fnmatch.translate(
// safe + "*.jsonl"), re.IGNORECASE).match(name) for a lowercase safe of hex
// digits and '-': each literal letter matches its ASCII cases and any
// character whose simple lowercase is it, plus sre's extra equivalence
// s / U+017F (no non-ASCII character lowercases to a-f, j, l, n, o or s).
func rpSCGlobMatch(name, safe string) bool {
	rs := []rune(name)
	const suffix = ".jsonl"
	if len(rs) < len(safe)+len(suffix) {
		return false
	}
	eq := func(r rune, p byte) bool {
		if r < 0x80 {
			return byte(unicode.ToLower(r)) == p
		}
		return p == 's' && r == 0x17F
	}
	for i := 0; i < len(safe); i++ {
		if !eq(rs[i], safe[i]) {
			return false
		}
	}
	tail := rs[len(rs)-len(suffix):]
	for i := 0; i < len(suffix); i++ {
		if !eq(tail[i], suffix[i]) {
			return false
		}
	}
	return true
}

// rpSCUncollected is _session_cost_uncollected(id_prefix): CLAUDE_DIR/projects/*/{safe}*.jsonl,
// directory order, case-insensitive, first three.
func rpSCUncollected(c *dbcore.DbCtx, id string) []string {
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
			if rpSCGlobMatch(name, safe) {
				if strings.ContainsRune(name, utf8.RuneError) {
					pyx.PtQFail("transcript name with U+FFFD (maybe a lone surrogate)")
				}
				out = append(out, filepath.Join(dir, name))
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
	if pyx.PtQTruthy(v) {
		f = rpNum(v).Float()
	}
	if math.Abs(f) >= 1 {
		return "$" + rpF(f, ",.2f")
	}
	return "$" + rpF(f, ".4f")
}

func rpSCFmtTokens(v any) string {
	n := collect.ColPyInt(v)
	switch {
	case n >= 1_000_000:
		return rpF(float64(n)/1_000_000, ".1f") + "M"
	case n >= 1_000:
		return rpF(float64(n)/1_000, ".0f") + "K"
	}
	return rpStr(n)
}

func rpSCFmtDuration(v any) string {
	m := pyx.Round0(pyx.Fl(rpNum(v).Float()))
	if m >= 60 {
		return rpStr(m/60) + "h " + rpF(m%60, "02d") + "m"
	}
	return rpStr(m) + "m"
}

func rpSCPrintEntry(o *rpOut, n int, e pyx.JsonObj, dateFilter string) {
	title := "(untitled session)"
	if t := rpIdx(e, "topic"); pyx.PtQTruthy(t) {
		title = rpStr(t)
	} else if s := rpIdx(e, "slug"); pyx.PtQTruthy(s) {
		title = rpStr(s)
	}
	days := rpListAny(rpIdx(e, "days"))
	if len(days) == 0 {
		pyx.PtQFail("session with no dated activity (Python raises IndexError)")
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
	count := collect.ColPyInt(rpIdx(sub, "count"))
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
		if !pyx.PtQTruthy(rpIdx(m, "priced")) {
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
	if v, ok := pyx.JsonObjGet(c.(pyx.JsonObj), "long_context_adjustment"); ok {
		line += " · long-context " + rpUSD(v)
	}
	o.P(line)
	split := ""
	if (count != 0 || pyx.GT(rpNum(rpIdx(c, "subagents")), pyx.I(0))) && pyx.PtQTruthy(rpIdx(sub, "included")) {
		split = "  (main thread " + rpUSD(rpIdx(c, "main_thread")) + " + subagents " + rpUSD(rpIdx(c, "subagents")) + ")"
	} else if count != 0 {
		split = "  (main thread only; subagents are added on the next collection)"
	}
	o.P("   Total:  " + rpUSD(rpIdx(c, "total")) + split)
	if v, ok := pyx.JsonObjGet(c.(pyx.JsonObj), "on_date"); ok {
		df := "None"
		if dateFilter != "" {
			df = dateFilter
		}
		o.P("   Of which on " + df + ": " + rpUSD(v))
	}
	if pyx.PtQTruthy(rpIdx(e, "partial")) {
		o.P("   Partial: " + rpStr(rpIdx(e, "partial_reason")) + " (figures as of " + rpStr(rpIdx(e, "collected_at")) + ").")
	}
}

func RunSessionCost(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		c := rpDbCtx()
		defer c.Close()
		res := rpSCQuery(c, args)
		errV, _ := pyx.JsonObjGet(res, "error")
		if settings.ContainsStr(args, "--json") {
			o.P(quality.JsonDumpsIndent(res, false))
			if pyx.PtQTruthy(errV) {
				return 1
			}
			return 0
		}
		if pyx.PtQTruthy(errV) {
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
		if id := rpIdx(q, "id"); pyx.PtQTruthy(id) {
			scope = append(scope, "id "+rpStr(id))
		}
		date := rpIdx(q, "date")
		if pyx.PtQTruthy(date) {
			scope = append(scope, "on "+rpStr(date))
		} else if d := cmdmisc.RpGet(q, "days", nil); pyx.PtQTruthy(d) {
			scope = append(scope, "in the last "+rpStr(d)+" days")
		}
		scopeTxt := strings.Join(scope, " ")
		if scopeTxt == "" {
			scopeTxt = "all sessions"
		}
		df := ""
		if pyx.PtQTruthy(date) {
			df = rpStr(date)
		}
		if n := collect.ColPyInt(rpIdx(res, "match_count")); n != 0 {
			s := "s"
			if n == 1 {
				s = ""
			}
			line := "Session cost: " + rpStr(n) + " session" + s + " " + scopeTxt
			if n > 1 {
				line += ", " + rpUSD(rpIdx(res, "total_cost_usd")) + " in total"
			}
			o.P(line)
			if shown := collect.ColPyInt(rpIdx(res, "shown")); shown < n {
				o.P("(showing the newest " + rpStr(shown) + "; --limit N shows more)")
			}
			o.P("")
			for i, e := range rpListAny(rpIdx(res, "sessions")) {
				rpSCPrintEntry(o, i+1, e.(pyx.JsonObj), df)
				o.P("")
			}
		} else {
			o.P("Session cost: no session matches " + scopeTxt + ".")
			if note := cmdmisc.RpGet(res, "note", nil); pyx.PtQTruthy(note) {
				o.P(rpStr(note))
			}
			if cl := rpListAny(rpIdx(res, "closest")); len(cl) > 0 {
				o.P("")
				o.P("Closest sessions:")
				o.P("")
				for i, e := range cl {
					rpSCPrintEntry(o, i+1, e.(pyx.JsonObj), df)
					o.P("")
				}
			}
		}
		o.P("Basis: " + rpStr(rpIdx(res, "basis")))
		if rpEq(cmdmisc.RpGet(res, "read_mode", nil), "snapshot") {
			o.P("Read from a lock-free snapshot; the very latest writes may be missing.")
		}
		return 0
	})
}
