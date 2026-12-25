//go:build windows

package analytics

// db_sv_struct_value_windows.go: the per-request valuation and the transcript
// listing check under the savings-structural unit. Mirrors
// (skills/token-optimizer/scripts/_measure/):
//
//	structural_value.cloud_sessions / proven_foreign / scope_matches /
//	  _session_start / load_sessions / load_requests / value_trims / window /
//	  card_resolver / call_coverage             dbSvStruct* below
//	structural_dedupe.canonical_sessions / request_weight / _first_requests /
//	  _completeness                              dbSvStructCanonical
//	structural_listing.first_listing_chars / observe / apply_listing_check /
//	  listing_growth                             dbSvStructListing*
//	fixture_context.benchmark_path               store.ColBenchTranscriptPatterns
//
// Python exceptions travel as dbcore.TrendsRaise / dbcore.SsStructRaise panics (see
// db_trends_windows.go); the callers in db_sv_struct_windows.go decide what
// each except clause does with them.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- local time ------------------------------------------------------------------------------

// dbSvStructFromTS is datetime.fromtimestamp(epoch) (local, microseconds rounded half-even).
func dbSvStructFromTS(c *dbcore.Ctx, epoch float64) time.Time {
	if math.IsNaN(epoch) || math.IsInf(epoch, 0) {
		dbTrendsThrow("ValueError")
	}
	sec := math.Floor(epoch)
	us := math.RoundToEven((epoch - sec) * 1e6)
	if us >= 1e6 {
		sec++
		us -= 1e6
	}
	return time.Unix(int64(sec), int64(us)*1000).In(c.Loc)
}

// dbSvStructNow is datetime.now() (naive local) and its .timestamp().
func dbSvStructNow(c *dbcore.Ctx) (time.Time, float64) {
	now := c.Now().In(c.Loc)
	return now, float64(now.UnixMicro()) / 1e6
}

// dbSvStructMidnight is datetime.strptime(day, "%Y-%m-%d").timestamp() (local midnight).
func dbSvStructMidnight(c *dbcore.Ctx, day string) float64 {
	t, err := time.ParseInLocation("2006-01-02", day, c.Loc)
	if err != nil {
		pyx.Fail("db_sv_struct_day_format") // strptime is laxer (one-digit fields)
	}
	return float64(t.Unix())
}

// dbSvStructWindow is structural_value.window(days, now): (start, end) local days.
func dbSvStructWindow(c *dbcore.Ctx, days int) (string, string) {
	now, _ := dbSvStructNow(c)
	if days < 1 {
		days = 1
	}
	return now.AddDate(0, 0, -(days - 1)).Format("2006-01-02"), now.Format("2006-01-02")
}

// ---- values ----------------------------------------------------------------------------------

// dbSvStructIntOr0 is int(v or 0).
func dbSvStructIntOr0(v any) int64 {
	if _, blob := v.([]byte); blob {
		pyx.Fail("db_sv_struct_blob_value")
	}
	if !pyx.PtQTruthy(v) {
		return 0
	}
	return settings.SsStructInt(v)
}

// dbSvStructStr is a value the code uses as a str (a TEXT column or a JSON string).
func dbSvStructStr(v any, why string) string {
	s, ok := v.(string)
	if !ok {
		pyx.Fail("db_sv_struct_" + why)
	}
	return s
}

// dbSvStructHash63 is structural_value._hash63(text) for a str.
func dbSvStructHash63(v any) int64 {
	return collect.StableHash63(dbSvStructStr(v, "hash_of_non_str"))
}

// ---- sessions ----------------------------------------------------------------------------------

// dbSvStructCloud is structural_value.cloud_sessions(conn): the session uuids
// rebuilt from a transcript backfill (any error ends the scan with what it has).
func dbSvStructCloud(db *platform.SQLDB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table'")
	if err != nil {
		return out
	}
	names := map[string]bool{}
	for _, r := range rows {
		if s, ok := r[0].(string); ok {
			names[s] = true
		}
	}
	for _, table := range []string{"savings_events", "compression_events"} {
		if !names[table] {
			continue
		}
		cols, err := store.ColTableColumns(db, table)
		if err != nil {
			return out
		}
		if !cols["origin"] {
			continue
		}
		got, err := db.Query("SELECT DISTINCT session_uuid FROM " + table +
			" WHERE origin = 'transcript_backfill' AND session_uuid IS NOT NULL")
		if err != nil {
			return out
		}
		for _, r := range got {
			out[settings.SsStructKey(r[0])] = true
		}
	}
	return out
}

// dbSvStructBenchmark is fixture_context.benchmark_path(path).
func dbSvStructBenchmark(path any) bool {
	if !pyx.PtQTruthy(path) {
		return false
	}
	text := strings.ReplaceAll(dbSvStructStr(path, "path_not_str"), `\`, "/")
	for _, pat := range store.ColBenchTranscriptPatterns {
		if ledger.ColFnmatchCase(text, pat) {
			return true
		}
	}
	return false
}

// dbSvStructSession is one session_log row of canonical_sessions.
type dbSvStructSession struct {
	id, path, project, metrics, firstDay, date any
	uuid                                       any // r[1] or ""
	apiCalls, messages, tokens                 any
	foreign                                    bool
}

func (s *dbSvStructSession) completeness() [5]int64 {
	local := int64(0)
	if !s.foreign {
		local = 1
	}
	return [5]int64{dbSvStructIntOr0(s.apiCalls), dbSvStructIntOr0(s.messages), dbSvStructIntOr0(s.tokens), local,
		dbSvStructIntOr0(s.id)}
}

// dbSvStructCanon is canonical_sessions' (winners, canon); canon keeps the
// first-insertion order of its path keys.
type dbSvStructCanon struct {
	winners   []*dbSvStructSession
	canonKeys []string
	canonPath map[string]any
	canon     map[string]*dbSvStructSession
}

// dbSvStructFirstRequests is structural_dedupe._first_requests(conn).
func dbSvStructFirstRequests(db *platform.SQLDB) map[int64]any {
	rows, err := db.Query("SELECT owner_hash, request_hash, day FROM usage_request_claims")
	if err != nil {
		return map[int64]any{}
	}
	type key struct {
		day     string
		request any
	}
	less := func(a, b key) bool {
		if a.day != b.day {
			return a.day < b.day
		}
		switch x := a.request.(type) {
		case string:
			if y, ok := b.request.(string); ok {
				return x < y
			}
		case int64:
			if y, ok := b.request.(int64); ok {
				return x < y
			}
		}
		pyx.Fail("db_sv_struct_request_hash_types")
		return false
	}
	first := map[int64]key{}
	for _, r := range rows {
		owner, ok := r[0].(int64)
		if !ok {
			pyx.Fail("db_sv_struct_owner_hash_type")
		}
		day := ""
		if pyx.PtQTruthy(r[2]) {
			day = dbSvStructStr(r[2], "claim_day_not_str")
		}
		k := key{day, r[1]}
		if prev, has := first[owner]; !has || less(k, prev) {
			first[owner] = k
		}
	}
	out := make(map[int64]any, len(first))
	for o, k := range first {
		out[o] = k.request
	}
	return out
}

// dbSvStructCanonical is structural_dedupe.canonical_sessions(conn, proven_foreign over cloud_sessions).
func dbSvStructCanonical(db *platform.SQLDB) *dbSvStructCanon {
	cloud := dbSvStructCloud(db)
	rows, err := db.Query("SELECT id, session_uuid, jsonl_path, project, daily_metrics_json, first_activity_day, date, " +
		"api_calls, message_count, COALESCE(input_tokens,0) + COALESCE(output_tokens,0) FROM session_log")
	if err != nil {
		dbSvStructSQLThrow(err)
	}
	var all []*dbSvStructSession
	for _, r := range rows {
		for _, v := range r {
			if _, blob := v.([]byte); blob {
				pyx.Fail("db_sv_struct_blob_value")
			}
		}
		uuid := r[1]
		if !pyx.PtQTruthy(uuid) {
			uuid = ""
		}
		foreign := (pyx.PtQTruthy(r[1]) && cloud[settings.SsStructKey(r[1])]) || dbSvStructBenchmark(r[2])
		all = append(all, &dbSvStructSession{id: r[0], uuid: uuid, path: r[2], project: r[3], metrics: r[4],
			firstDay: r[5], date: r[6], apiCalls: r[7], messages: r[8], tokens: r[9], foreign: foreign})
	}
	var first map[int64]any
	var order []string
	groups := map[string][]*dbSvStructSession{}
	for _, s := range all {
		var k string
		if pyx.PtQTruthy(s.uuid) {
			k = "u" + settings.SsStructKey(s.uuid)
		} else {
			if first == nil {
				first = dbSvStructFirstRequests(db)
			}
			var request any
			if pyx.PtQTruthy(s.path) {
				request = first[dbSvStructHash63(s.path)]
			}
			if request != nil {
				k = "r" + settings.SsStructKey(request)
			} else {
				k = "p" + settings.SsStructKey(s.path) + "\x00" + settings.SsStructKey(s.id)
			}
		}
		if _, has := groups[k]; !has {
			order = append(order, k)
		}
		groups[k] = append(groups[k], s)
	}
	out := &dbSvStructCanon{canonPath: map[string]any{}, canon: map[string]*dbSvStructSession{}}
	for _, k := range order {
		members := groups[k]
		best := members[0]
		bc := best.completeness()
		for _, s := range members[1:] {
			if sc := s.completeness(); dbSvStructTupleGT(sc, bc) {
				best, bc = s, sc
			}
		}
		out.winners = append(out.winners, best)
		for _, s := range members {
			pk := settings.SsStructKey(s.path)
			if _, has := out.canon[pk]; !has {
				out.canonKeys = append(out.canonKeys, pk)
				out.canonPath[pk] = s.path
			}
			out.canon[pk] = best
		}
	}
	return out
}

func dbSvStructTupleGT(a, b [5]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// dbSvStructSessionStart is structural_value._session_start(metrics_json, first_day):
// ok=false is None.
func dbSvStructSessionStart(c *dbcore.Ctx, metrics, firstDay any) (float64, bool) {
	if start, ok := dbSvStructMetricsStart(metrics); ok {
		return start, true
	}
	if !pyx.PtQTruthy(firstDay) {
		return 0, false
	}
	var s string
	switch x := firstDay.(type) {
	case string:
		s = x
	default:
		pyx.Fail("db_sv_struct_first_day_not_str")
	}
	if pyx.RuneLen(s) > 10 {
		s = pyx.RuneHead(s, 10)
	}
	if !dbSvStructDayRe().MatchString(s) {
		pyx.Fail("db_sv_struct_first_day_format") // strptime ValueError or a lax match
	}
	return dbSvStructMidnight(c, s), true
}

var dbSvStructDayRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}$`)

// dbSvStructMetricsStart is the try block of _session_start: min of the "first"
// values of daily_metrics_json (ok=false: nothing, or a caught ValueError /
// TypeError / AttributeError).
func dbSvStructMetricsStart(metrics any) (float64, bool) {
	text := "{}"
	if pyx.PtQTruthy(metrics) {
		s, ok := metrics.(string)
		if !ok {
			return 0, false // json.loads(non-str): TypeError
		}
		text = s
	}
	v, err := pyx.Loads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_sv_struct_metrics_json")
	}
	if err != nil {
		return 0, false
	}
	d, ok := v.(pyx.Dict)
	if !ok {
		return 0, false // .values(): AttributeError
	}
	best, have := 0.0, false
	for _, kv := range d {
		day, ok := kv.V.(pyx.Dict)
		if !ok {
			continue
		}
		f, has := pyx.DictGet(day, "first")
		if !has || f == nil {
			continue
		}
		var x float64
		switch n := f.(type) {
		case json.Number:
			x = pyx.FloatOf(n)
		case bool:
			if n {
				x = 1
			}
		case string:
			pyx.Fail("db_sv_struct_first_str")
		default:
			return 0, false // float(list/dict): TypeError
		}
		if !have || x < best {
			best, have = x, true
		}
	}
	return best, have
}

// dbSvStructSess is load_sessions' value: (project, start, foreign).
type dbSvStructSess struct {
	project  string
	start    float64
	hasStart bool
	foreign  bool
}

// dbSvStructLoadSessions is structural_value.load_sessions(conn, canonical).
func dbSvStructLoadSessions(c *dbcore.Ctx, canon *dbSvStructCanon) map[int64]dbSvStructSess {
	out := map[int64]dbSvStructSess{}
	for _, pk := range canon.canonKeys {
		win := canon.canon[pk]
		project := ""
		if pyx.PtQTruthy(win.project) {
			project = dbSvStructStr(win.project, "project_not_str")
		}
		day := win.firstDay
		if !pyx.PtQTruthy(day) {
			day = win.date
		}
		start, has := dbSvStructSessionStart(c, win.metrics, day)
		v := dbSvStructSess{project, start, has, win.foreign}
		for _, key := range []any{win.uuid, canon.canonPath[pk]} {
			if pyx.PtQTruthy(key) {
				out[dbSvStructHash63(key)] = v
			}
		}
	}
	return out
}

// dbSvStructLocal is one (start_epoch, transcript_path) of _local_sessions.
type dbSvStructLocal struct {
	start    float64
	hasStart bool
	path     any
}

// dbSvStructLocalSessions is structural_report._local_sessions(conn, home, canonical).
func dbSvStructLocalSessions(c *dbcore.Ctx, canon *dbSvStructCanon) []dbSvStructLocal {
	var out []dbSvStructLocal
	for _, row := range canon.winners {
		if row.foreign { // scope_matches("global", ...) is always True
			continue
		}
		day := row.firstDay
		if !pyx.PtQTruthy(day) {
			day = row.date
		}
		start, has := dbSvStructSessionStart(c, row.metrics, day)
		out = append(out, dbSvStructLocal{start, has, row.path})
	}
	return out
}

// dbSvStructScopeMatches is structural_value.scope_matches(scope, project, home).
func dbSvStructScopeMatches(c *dbcore.Ctx, scope, project string) bool {
	switch {
	case scope == "global":
		return true
	case strings.HasPrefix(scope, "project:"):
		return project == scope[len("project:"):]
	case strings.HasPrefix(scope, "tree:"):
		key := scope[len("tree:"):]
		return project == key || (strings.HasPrefix(project, key+"-") && dbSvStructRunsBelow(c, key, project))
	}
	return false
}

// dbSvStructRunsBelow is trim_truth.runs_below(key, project, home) is True: every real folder
// the project key can stand for lies inside the folder key names. `C:\shop\old` and
// `C:\shop-old` share the key "C--shop-old", so the name alone does not tell. False when no
// folder is known.
func dbSvStructRunsBelow(c *dbcore.Ctx, key, project string) bool {
	folders := c.Memo("db_sv_struct.folders\x00"+project, func() any { return dbSvStructProjectFolders(c, project) }).([]string)
	for _, f := range folders {
		paths := []string{f}
		if real, err := filepath.EvalSymlinks(f); err == nil {
			paths = append(paths, real)
		}
		below := false
		for _, dir := range paths {
			for !below {
				below = strings.EqualFold(settings.UpsEncodeProjectDir(dir), key)
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
		if !below {
			return false
		}
	}
	return len(folders) > 0
}

// dbSvStructProjectFolders is trim_truth.project_folders(project, home): the folders Claude
// Code lists under this key in ~/.claude.json, else the ones its transcripts name.
func dbSvStructProjectFolders(c *dbcore.Ctx, project string) []string {
	var found []string
	add := func(dir string) {
		if dir != "" && strings.EqualFold(settings.UpsEncodeProjectDir(dir), project) {
			found = append(found, filepath.Clean(dir))
		}
	}
	if raw, err := os.ReadFile(filepath.Join(c.Home, ".claude.json")); err == nil {
		var doc struct {
			Projects map[string]json.RawMessage `json:"projects"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			for dir := range doc.Projects {
				add(dir)
			}
		}
	}
	if len(found) > 0 {
		return found
	}
	dir := filepath.Join(c.ClaudeDir, "projects", project)
	entries, _ := os.ReadDir(dir)
	read := 0
	for _, en := range entries {
		if strings.HasSuffix(strings.ToLower(en.Name()), ".jsonl") && read < 20 {
			read++
			add(dbSvStructFirstCwd(filepath.Join(dir, en.Name())))
		}
	}
	return found
}

// dbSvStructFirstCwd is trim_truth._first_cwd(transcript): the folder a transcript names in
// its first 40 lines ("" = none).
func dbSvStructFirstCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for range 40 {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, []byte(`"cwd"`)) {
			var rec struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Cwd != "" {
				return rec.Cwd
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}

// ---- pricing ---------------------------------------------------------------------------------

// dbSvStructCards is structural_value.card_resolver(): model, prompt size -> exact card (nil: None).
type dbSvStructCards struct {
	c     *dbcore.Ctx
	tier  string
	cache map[string]map[string]float64
}

func dbSvStructNewCards(c *dbcore.Ctx) *dbSvStructCards {
	return &dbSvStructCards{c: c, tier: DbSmallPricingTier(c), cache: map[string]map[string]float64{}}
}

const dbSvStructLongContext = 100_000 // ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD

func (r *dbSvStructCards) card(model any, prompt int64) map[string]float64 {
	key := settings.SsStructKey(model) + "\x00" + strconv.FormatBool(prompt > dbSvStructLongContext)
	if v, ok := r.cache[key]; ok {
		return v
	}
	var card map[string]float64
	if s, ok := model.(string); ok && s != "" {
		card = dbcore.PricingExactCard(r.c, s, r.tier, &prompt)
		if len(card) == 0 {
			card = nil
		}
	}
	r.cache[key] = card
	return card
}

// ---- value_trims -----------------------------------------------------------------------------

// dbSvStructClaim is one usage_request_claims row of load_requests.
type dbSvStructClaim struct {
	owner                 int64
	day, model, calls     any
	cr, cc, cc1h, cc5m, n any
}

// dbSvStructLoadRequests is structural_value.load_requests(conn, start, end) ([] on any error).
// The rows come in the day index's order (day, then the primary key), the order the
// unordered query always got: value_trims adds their floats in it.
func dbSvStructLoadRequests(db *platform.SQLDB, start, end string) []dbSvStructClaim {
	// The rows go into fixed chunks, then into one slice of the exact size:
	// appending to one slice reallocates it about 1.25x at a time, which
	// allocated about five times the final size (a month is ~45k claims).
	const chunk = 1024
	var chunks [][]dbSvStructClaim
	cur := []dbSvStructClaim{} // non-nil: an empty load is not a failed one
	n := 0
	fail := "" // the first row's hand-off, raised once the query has succeeded
	err := db.QueryEach("SELECT owner_hash, day, model, calls, cr, cc, cc_1h, cc_5m, inp FROM usage_request_claims "+
		"WHERE day >= ? AND day <= ? ORDER BY day, request_hash, owner_hash", func(r []any) {
		if fail != "" {
			return
		}
		for _, v := range r {
			if _, blob := v.([]byte); blob {
				fail = "db_sv_struct_blob_value"
				return
			}
		}
		owner, ok := r[0].(int64)
		if !ok {
			fail = "db_sv_struct_owner_hash_type"
			return
		}
		if len(cur) == chunk {
			chunks = append(chunks, cur)
			cur = make([]dbSvStructClaim, 0, chunk)
		}
		cur = append(cur, dbSvStructClaim{owner, r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8]})
		n++
	}, start, end)
	if err != nil {
		return nil
	}
	if fail != "" {
		pyx.Fail(fail)
	}
	if len(chunks) == 0 {
		return cur
	}
	out := make([]dbSvStructClaim, 0, n)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(out, cur...)
}

// dbSvStructClaimsIn is the part of claims (one load over a range covering
// [start, end]) that load_requests(conn, start, end) returns, in its order: the
// load is sorted by day, so it is one run of it, shared, not copied.
func dbSvStructClaimsIn(claims []dbSvStructClaim, start, end string) []dbSvStructClaim {
	if claims == nil {
		return nil
	}
	day := func(i int) string { d, _ := claims[i].day.(string); return d } // in the loaded range: TEXT
	lo := sort.Search(len(claims), func(i int) bool { return day(i) >= start })
	hi := sort.Search(len(claims), func(i int) bool { return day(i) > end })
	if hi < lo {
		hi = lo
	}
	return claims[lo:hi:hi]
}

// dbSvStructAcc is one trim's accumulator of value_trims.
type dbSvStructAcc struct {
	readTokens, requests, unpriced int64
	usd                            float64
}

func (a *dbSvStructAcc) obj() pyx.Dict {
	usd := pyx.RoundN(pyx.Fl(a.usd), 4).Value()
	return pyx.Dict{{K: "read_tokens", V: a.readTokens}, {K: "write_tokens", V: int64(0)}, {K: "usd", V: usd}, {K: "read_usd", V: usd},
		{K: "write_1h_usd", V: 0.0}, {K: "write_5m_usd", V: 0.0}, {K: "requests", V: a.requests}, {K: "unpriced_tokens", V: a.unpriced}}
}

// dbSvStructValued is value_trims' result.
type dbSvStructValued struct {
	perKeys  []string
	per      map[string]*dbSvStructAcc
	days     pyx.Dict
	requests int64
	unmatch  int64
	unpriced int64
}

func (v *dbSvStructValued) trim(t pyx.Dict) pyx.Dict {
	return v.per[settings.SsStructKey(settings.SsStructItem(t, "id"))].obj()
}

// dbSvStructValueTrims is structural_value.value_trims(conn, trims, start, end, card_fn, home,
// projected, sessions); rows is load_requests(conn, start, end).
func dbSvStructValueTrims(c *dbcore.Ctx, rows []dbSvStructClaim, trims []pyx.Dict, cards *dbSvStructCards,
	projected bool, sessions map[int64]dbSvStructSess) *dbSvStructValued {
	res := &dbSvStructValued{per: map[string]*dbSvStructAcc{}}
	for _, t := range trims {
		k := settings.SsStructKey(settings.SsStructItem(t, "id"))
		if _, has := res.per[k]; !has {
			res.perKeys = append(res.perKeys, k)
		}
		res.per[k] = &dbSvStructAcc{}
	}
	var live []pyx.Dict
	for _, t := range trims {
		if dbSvStructTokens(t) > 0 && !(projected && pyx.PtQTruthy(settings.SsStructObjVal(t, "closed_at"))) {
			live = append(live, t)
		}
	}
	var scopes []string
	byScope := map[string][]pyx.Dict{}
	for _, t := range live {
		s := dbSvStructStr(settings.SsStructItem(t, "scope"), "scope_not_str")
		if _, has := byScope[s]; !has {
			scopes = append(scopes, s)
		}
		byScope[s] = append(byScope[s], t)
	}
	type span struct {
		trim, closed string
		hasClosed    bool
	}
	spans := make([]span, len(live))
	if !projected {
		for i, t := range live {
			sp := span{trim: dbSvStructFromTS(c, dbSvStructEpoch(t, "ts_epoch")).Format("2006-01-02")}
			if ce := settings.SsStructObjVal(t, "closed_epoch"); ce != nil {
				sp.closed, sp.hasClosed = dbSvStructFromTS(c, ce.(float64)).Format("2006-01-02"), true
			}
			spans[i] = sp
		}
	}
	liveIndex := map[string]int{}
	for i, t := range live {
		liveIndex[settings.SsStructKey(settings.SsStructItem(t, "id"))] = i // value_trims keys trim_days by id as well
	}
	scopeCache := map[string]bool{}
	dayTokens, dayUSD := map[string]int64{}, map[string]float64{}
	var dayOrder []string
	for _, row := range rows {
		sess, ok := sessions[row.owner]
		if !ok {
			res.unmatch++
			continue
		}
		prompt := dbSvStructIntOr0(row.cr) + dbSvStructIntOr0(row.cc) + dbSvStructIntOr0(row.n)
		card := cards.card(row.model, prompt)
		var cacheRead float64
		if card != nil {
			cacheRead = card["cache_read"]
		}
		var n int64
		if row.calls == nil {
			n = 1
		} else if n = settings.SsStructInt(row.calls); n < 0 {
			n = 0
		}
		if n == 0 {
			continue
		}
		for _, scope := range scopes {
			if sess.foreign && scope == "global" {
				continue
			}
			key := scope + "\x00" + sess.project
			m, has := scopeCache[key]
			if !has {
				m = dbSvStructScopeMatches(c, scope, sess.project)
				scopeCache[key] = m
			}
			if !m {
				continue
			}
			for _, t := range byScope[scope] {
				if !projected {
					day := dbSvStructStr(row.day, "claim_day_not_str")
					sp := spans[liveIndex[settings.SsStructKey(settings.SsStructItem(t, "id"))]]
					if day < sp.trim || (day == sp.trim && (!sess.hasStart || sess.start < dbSvStructEpoch(t, "ts_epoch"))) {
						continue
					}
					if sp.hasClosed && day >= sp.closed {
						continue
					}
				}
				acc := res.per[settings.SsStructKey(settings.SsStructItem(t, "id"))]
				tokens := dbSvStructTokens(t)
				if card == nil {
					acc.unpriced += tokens * n
					continue
				}
				// _price: (S, 0, S * cache_read / 1e6, 0.0, 0.0); usd = ur + u1 + u5
				ur := float64(float64(float64(tokens)*cacheRead) / 1e6)
				usd := float64(float64(ur+0.0) + 0.0)
				acc.readTokens += tokens * n
				acc.usd = float64(acc.usd + float64(usd*float64(n)))
				acc.requests += n
				day := dbSvStructStr(row.day, "claim_day_not_str")
				if _, has := dayTokens[day]; !has {
					dayOrder = append(dayOrder, day)
					dayUSD[day] = 0.0
				}
				dayTokens[day] += tokens * n
				dayUSD[day] = float64(dayUSD[day] + float64(usd*float64(n)))
			}
		}
	}
	sort.Strings(dayOrder)
	res.days = pyx.Dict{}
	for _, d := range dayOrder {
		res.days = append(res.days, pyx.DictItem{K: d, V: pyx.Dict{{K: "tokens", V: dayTokens[d]}, {K: "usd", V: pyx.RoundN(pyx.Fl(dayUSD[d]), 4).Value()}}})
	}
	res.requests = int64(len(rows))
	for _, k := range res.perKeys {
		res.unpriced += res.per[k].unpriced
	}
	return res
}

// dbSvStructTokens is t["tokens"] (an int the loader or the listing check set).
func dbSvStructTokens(t pyx.Dict) int64 {
	v, _ := pyx.DictGet(t, "tokens")
	n, ok := v.(int64)
	if !ok {
		pyx.Fail("db_sv_struct_tokens_type")
	}
	return n
}

func dbSvStructEpoch(t pyx.Dict, k string) float64 {
	v, _ := pyx.DictGet(t, k)
	f, ok := v.(float64)
	if !ok {
		pyx.Fail("db_sv_struct_epoch_type")
	}
	return f
}

// dbSvStructCoverage is structural_value.call_coverage(conn, start).
func dbSvStructCoverage(db *platform.SQLDB, start string) pyx.Dict {
	unknown := int64(0)
	if store.ColEnsureActivityView(db) == nil {
		if row, err := db.QueryRow("SELECT COALESCE(SUM(CASE WHEN COALESCE(api_calls_known,0)=0 THEN 1 ELSE 0 END),0) "+
			"FROM session_activity WHERE date >= ?", start); err == nil && row != nil {
			unknown = dbSvStructIntOr0(row[0])
		}
	}
	return pyx.Dict{{K: "api_calls_complete", V: unknown == 0}, {K: "api_calls_unknown_days", V: unknown}}
}

// ---- structural_listing ----------------------------------------------------------------------

const (
	dbSvStructMinSessions = 3
	dbSvStructLookback    = 7 * 86400
	dbSvStructMaxLines    = 200
	dbSvStructListingFile = "structural_listing_checks.json"
	dbSvStructCharsPerTok = 4.0 // CHARS_PER_TOKEN
)

var dbSvStructListingComponents = map[string]bool{"skills": true, "commands": true, "plugin_skills": true, "plugin_commands": true}

// dbSvStructFirstListingChars is structural_listing.first_listing_chars(path): ok=false is None.
func dbSvStructFirstListingChars(path string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	i := -1
	for {
		chunk, err := r.ReadBytes('\n')
		if len(chunk) > 0 {
			pieces := [][]byte{chunk}
			if bytes.IndexByte(chunk, '\r') >= 0 {
				pieces = dbSvStructSplitlinesKeep(chunk)
			}
			for _, line := range pieces {
				i++
				if i > dbSvStructMaxLines {
					return 0, false
				}
				if !bytes.Contains(line, []byte(`"skill_listing"`)) {
					continue
				}
				text, _ := settings.SsStructDecode(line)
				v, jerr := pyx.Loads(text)
				if jerr == pyx.ErrPyJSONUnsure {
					pyx.Fail("db_sv_struct_listing_json")
				}
				if jerr != nil {
					continue
				}
				d, ok := v.(pyx.Dict)
				if !ok {
					dbTrendsThrow("AttributeError")
				}
				a := settings.SsStructObjVal(d, "attachment")
				if !pyx.PtQTruthy(a) {
					continue // {}.get(...) is None
				}
				ad, ok := a.(pyx.Dict)
				if !ok {
					dbTrendsThrow("AttributeError")
				}
				if settings.SsStructObjVal(ad, "type") != "skill_listing" || !pyx.PtQTruthy(settings.SsStructObjVal(ad, "isInitial")) {
					continue
				}
				switch content := settings.SsStructObjVal(ad, "content").(type) {
				case string:
					return int64(pyx.RuneLen(content)), true
				case []any:
					return int64(len(content)), true
				case pyx.Dict:
					return int64(len(content)), true
				default:
					if pyx.PtQTruthy(content) {
						dbTrendsThrow("TypeError")
					}
					return 0, true
				}
			}
		}
		if err != nil {
			return 0, false // end of file (None), or an OSError
		}
	}
}

// dbSvStructSplitlinesKeep is bytes.splitlines(keepends=True) (\n, \r, \r\n).
func dbSvStructSplitlinesKeep(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '\n':
			out = append(out, b[start:i+1])
			start = i + 1
		case '\r':
			end := i + 1
			if end < len(b) && b[end] == '\n' {
				end++
			}
			out = append(out, b[start:end])
			start = end
			i = end - 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

// dbSvStructReadListing is first_listing_chars for a transcript path value, as `read(path)`.
func dbSvStructReadListing(path any) (int64, bool) {
	return dbSvStructFirstListingChars(dbSvStructStr(path, "transcript_path_not_str"))
}

// dbSvStructObserve is structural_listing.observe(sessions, ts_epoch, CHARS_PER_TOKEN).
func dbSvStructObserve(sessions []dbSvStructLocal, ts float64) pyx.Dict {
	var before, after []pyx.Num
	for _, s := range sessions {
		if !s.hasStart || !pyx.PtQTruthy(s.path) {
			continue
		}
		var side *[]pyx.Num
		switch {
		case ts-dbSvStructLookback <= s.start && s.start < ts:
			side = &before
		case s.start >= ts:
			side = &after
		default:
			continue
		}
		if n, ok := dbSvStructReadListing(s.path); ok && n != 0 {
			*side = append(*side, pyx.I(n))
		}
	}
	if len(before) < dbSvStructMinSessions || len(after) < dbSvStructMinSessions {
		return pyx.Dict{{K: "before", V: int64(len(before))}, {K: "after", V: int64(len(after))}, {K: "observed_tokens", V: nil}}
	}
	mb, ma := dbTrendsMedianN(before), dbTrendsMedianN(after)
	obs := pyx.DivN(pyx.SubN(mb, ma), pyx.Fl(dbSvStructCharsPerTok))
	return pyx.Dict{{K: "before", V: int64(len(before))}, {K: "after", V: int64(len(after))}, {K: "median_before_chars", V: mb.Value()},
		{K: "median_after_chars", V: ma.Value()}, {K: "observed_tokens", V: pyx.MaxN(pyx.I(0), pyx.I(pyx.TruncInt(obs.Float()))).Value()}}
}

// dbSvStructApplyListing is structural_listing.apply_listing_check(trims, sessions,
// CHARS_PER_TOKEN, SNAPSHOT_DIR): it updates the trims in place.
func dbSvStructApplyListing(c *dbcore.Ctx, trims []pyx.Dict, sessions []dbSvStructLocal) {
	cpath := filepath.Join(c.SnapshotDir, dbSvStructListingFile)
	var cache any = pyx.Dict{}
	if b, err := os.ReadFile(cpath); err == nil {
		if text, bad := settings.SsStructDecode(b); bad < 0 {
			v, err := pyx.Loads(text)
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("db_sv_struct_listing_cache_json")
			}
			if err == nil {
				cache = v
			}
		} // a UnicodeDecodeError is a ValueError: cache = {}
	}
	var order []string
	groups := map[string][]int{}
	for i, t := range trims {
		comp, _ := settings.SsStructObjVal(t, "component").(string)
		if dbSvStructListingComponents[comp] && settings.SsStructObjVal(t, "scope") == "global" {
			ts := dbSvStructStr(settings.SsStructItem(t, "ts"), "trim_ts_not_str")
			if _, has := groups[ts]; !has {
				order = append(order, ts)
			}
			groups[ts] = append(groups[ts], i)
		}
	}
	if len(groups) == 0 {
		return
	}
	cacheObj, ok := cache.(pyx.Dict)
	if !ok {
		dbTrendsThrow("AttributeError") // cache.get
	}
	changed := false
	for _, ts := range order {
		group := groups[ts]
		estimated := int64(0)
		for _, i := range group {
			estimated += settings.SsStructInt(settings.SsStructItem(trims[i], "tokens_before")) - settings.SsStructInt(settings.SsStructItem(trims[i], "tokens_after"))
		}
		var obs pyx.Dict
		cached := settings.SsStructObjVal(cacheObj, ts)
		if cached != nil {
			o, ok := cached.(pyx.Dict)
			if !ok {
				dbTrendsThrow("AttributeError")
			}
			obs = o
		}
		if obs == nil || settings.SsStructObjVal(obs, "observed_tokens") == nil {
			obs = dbSvStructObserve(sessions, dbSvStructEpoch(trims[group[0]], "ts_epoch"))
			afterN, _ := pyx.NumOf(settings.SsStructObjVal(obs, "after"))
			if settings.SsStructObjVal(obs, "observed_tokens") != nil && pyx.GE(afterN, pyx.I(20)) {
				cacheObj = quality.JsonObjSet(cacheObj, ts, obs)
				changed = true
			}
		}
		for _, i := range group {
			t := trims[i]
			est := settings.SsStructInt(settings.SsStructItem(t, "tokens_before")) - settings.SsStructInt(settings.SsStructItem(t, "tokens_after"))
			t = quality.JsonObjSet(t, "tokens_estimated", est)
			t = quality.JsonObjSet(t, "listing_observation", obs)
			ot := settings.SsStructObjVal(obs, "observed_tokens")
			if ot == nil {
				t = quality.JsonObjSet(t, "listing_check", "pending")
				t = quality.JsonObjSet(t, "tokens", int64(0))
				trims[i] = t
				continue
			}
			factor := 0.0
			if estimated > 0 {
				on, ok := pyx.NumOf(ot)
				if !ok {
					dbTrendsThrow("TypeError")
				}
				ratio := float64(on.Float() / float64(estimated))
				factor = ratio
				if !(ratio < 1.0) {
					factor = 1.0 // min(1.0, x) keeps 1.0 unless x is smaller
				}
			}
			t = quality.JsonObjSet(t, "listing_check", "measured")
			t = quality.JsonObjSet(t, "listing_factor", pyx.RoundN(pyx.Fl(factor), 4).Value())
			t = quality.JsonObjSet(t, "tokens", pyx.Round0(pyx.Fl(float64(float64(est)*factor))))
			trims[i] = t
		}
	}
	if changed {
		body := strings.ReplaceAll(dbSvStructDumpIndent1(cacheObj), "\n", "\r\n")
		_ = os.WriteFile(cpath, []byte(body), 0o666) // OSError: pass
	}
}

// dbSvStructDumpIndent1 is json.dumps(v, indent=1, sort_keys=True) (ensure_ascii).
func dbSvStructDumpIndent1(v any) string {
	var b strings.Builder
	var walk func(v any, level int)
	pad := func(n int) { b.WriteByte('\n'); b.WriteString(strings.Repeat(" ", n)) }
	walk = func(v any, level int) {
		switch x := v.(type) {
		case []any:
			if len(x) == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteByte('[')
			for i, e := range x {
				if i > 0 {
					b.WriteByte(',')
				}
				pad(level + 1)
				walk(e, level+1)
			}
			pad(level)
			b.WriteByte(']')
		case pyx.Dict:
			if len(x) == 0 {
				b.WriteString("{}")
				return
			}
			kvs := append(pyx.Dict{}, x...)
			sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
			b.WriteByte('{')
			for i, kv := range kvs {
				if i > 0 {
					b.WriteByte(',')
				}
				pad(level + 1)
				b.WriteString(pyx.Dumps(kv.K, true, false))
				b.WriteString(": ")
				walk(kv.V, level+1)
			}
			pad(level)
			b.WriteByte('}')
		default:
			b.WriteString(pyx.Dumps(v, true, false))
		}
	}
	walk(v, 0)
	return b.String()
}

// dbSvStructListingGrowth is structural_listing.listing_growth(sessions, now_epoch,
// CHARS_PER_TOKEN): nil is None.
func dbSvStructListingGrowth(c *dbcore.Ctx, sessions []dbSvStructLocal, now float64) pyx.Dict {
	currentMonth := dbSvStructFromTS(c, now).Format("2006-01")
	var recent []pyx.Num
	var monthOrder []string
	months := map[string][]pyx.Num{}
	for _, s := range sessions {
		if !s.hasStart || !pyx.PtQTruthy(s.path) {
			continue
		}
		n, ok := dbSvStructReadListing(s.path)
		if !ok || n == 0 {
			continue
		}
		if now-dbSvStructLookback <= s.start && s.start <= now {
			recent = append(recent, pyx.I(n))
		}
		month := dbSvStructFromTS(c, s.start).Format("2006-01")
		if month < currentMonth {
			if _, has := months[month]; !has {
				monthOrder = append(monthOrder, month)
			}
			months[month] = append(months[month], pyx.I(n))
		}
	}
	if len(recent) < dbSvStructMinSessions || len(months) == 0 {
		return nil
	}
	sizes := make([]pyx.Num, 0, len(monthOrder))
	for _, m := range monthOrder {
		sizes = append(sizes, pyx.I(int64(len(months[m]))))
	}
	share := pyx.MulN(pyx.Fl(0.1), dbTrendsMedianN(sizes)).Float()
	floor := int64(math.Ceil(share))
	if floor < dbSvStructMinSessions {
		floor = dbSvStructMinSessions
	}
	baseMonth, found := "", false
	var base pyx.Num
	for _, m := range monthOrder {
		if int64(len(months[m])) < floor {
			continue
		}
		med := dbTrendsMedianN(months[m])
		if !found || pyx.LT(med, base) || (!pyx.LT(base, med) && m < baseMonth) {
			baseMonth, base, found = m, med, true
		}
	}
	if !found {
		return nil
	}
	current := dbTrendsMedianN(recent)
	growth := pyx.DivN(pyx.SubN(current, base), pyx.Fl(dbSvStructCharsPerTok))
	return pyx.Dict{{K: "current_chars", V: dbSvStructIntOfNum(current)}, {K: "baseline_chars", V: dbSvStructIntOfNum(base)},
		{K: "baseline_month", V: baseMonth}, {K: "recent_sessions", V: int64(len(recent))},
		{K: "baseline_sessions", V: int64(len(months[baseMonth]))}, {K: "month_floor", V: floor},
		{K: "growth_tokens", V: pyx.MaxN(pyx.I(0), pyx.I(pyx.TruncInt(growth.Float()))).Value()}}
}

func dbSvStructIntOfNum(n pyx.Num) int64 {
	if n.IsF {
		return pyx.TruncInt(n.F)
	}
	return n.I
}
