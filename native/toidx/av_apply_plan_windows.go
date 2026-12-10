//go:build windows

package main

// av_apply_plan_windows.go: apply_safe.build_plan / plan_token and the helpers
// they read (prefix_cost._ledger_activity, limit_units._resolve_card,
// apply_safe._price_prefix / _live_usage / _old_enough).
//
// Every raise of build_plan reaches main's `except Exception` ("Could not build
// a safe plan ..."): this port hands those off (ptQFail or a panic before the
// first write), so Python prints the message itself.

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// avExc is a Python exception this port raises on purpose; the lane wrappers
// (`except Exception`) catch it, anything else goes on up.
type avExc struct{ name string }

func avRaise(name string) { panic(avExc{name}) }

// avCaught is an emulated Python exception the apply lanes' `except
// Exception` catches, by its class name: avExc, the runway and story
// exceptions of the reused dashboard code, and ssStructRaise.
type avCaught interface{ avClass() string }

func (e avExc) avClass() string         { return e.name }
func (dbRunwayExc) avClass() string     { return "Exception" }
func (dbSvStoryExc) avClass() string    { return "Exception" }
func (e ssStructRaise) avClass() string { return avExcClass(e.what) }

// avCatch runs fn as `try: ... except Exception:`; name is the class of the
// exception caught ("" when fn returned). Hand-offs (ptQFail, colFail) are
// not exceptions and go on up.
func avCatch(fn func()) string {
	if e, caught := catchAs[avCaught](fn); caught {
		return e.avClass()
	}
	return ""
}

// avCatchOnly is avCatch for `except (names...)` over avExc: any other
// exception goes on as it was raised.
func avCatchOnly(fn func(), names ...string) string {
	e, caught := catchAs[avExc](fn)
	if caught && !containsStr(names, e.name) {
		panic(e)
	}
	return e.name
}

// avExcClass is the class name a "Class: detail" message starts with.
func avExcClass(what string) string {
	if i := strings.IndexByte(what, ':'); i > 0 && !strings.ContainsAny(what[:i], " ") {
		return what[:i]
	}
	return "Exception"
}

// avIntOf is int(v) for a value that is not None.
func avIntOf(v any) int64 {
	if s, ok := v.(string); ok {
		n, valid, sure := pyIntStr(s)
		if !sure {
			ptQFail("int() of a str this port does not judge")
		}
		if !valid {
			avRaise("ValueError")
		}
		return n
	}
	n, ok := ptQNumOf(v)
	if !ok {
		avRaise("TypeError")
	}
	if !n.isF {
		return n.i
	}
	if math.IsNaN(n.f) {
		avRaise("ValueError")
	}
	if math.IsInf(n.f, 0) || math.Abs(n.f) >= 9.2e18 {
		ptQFail("int() of a huge float")
	}
	return pyTruncInt(n.f)
}

// avIntOr0 is int(v or 0).
func avIntOr0(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	return avIntOf(v)
}

// avFloatOf is float(v).
func avFloatOf(v any) float64 {
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		if st == pyFloatTypeError {
			avRaise("TypeError")
		}
		avRaise("ValueError")
	}
	return f
}

// avNum is a pyNum as a JSON value.
func avNum(n pyNum) any {
	if n.isF {
		return n.f
	}
	return n.i
}

// avQuery is conn.execute(sql, args).fetchall(); a sqlite3 error raises.
func avQuery(db *sqlDB, sql string, args ...any) [][]any {
	rows, err := db.query(sql, args...)
	if err != nil {
		if e, ok := err.(*sqlError); ok {
			avRaise(e.class)
		}
		avRaise("OperationalError")
	}
	return rows
}

// avOpenTrendsRO is facade._open_trends_db_readonly(timeout): a missing or
// unopenable database raises.
func avOpenTrendsRO(x *avCtx, timeout time.Duration) *sqlDB {
	db, ok := sqlConnectRO(x.db.TrendsDB, timeout)
	if !ok {
		avRaise("OperationalError")
	}
	return db
}

// avLocalDaysAgo is (datetime.now() - timedelta(days=n)) as a local wall time.
func avLocalDaysAgo(now time.Time, n int) time.Time {
	t := now.In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day()-n, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
}

// ---- limit_units._resolve_card -------------------------------------------------------------

// avCard is limit_units._resolve_card(facade, model, per_request=perRequest,
// full_input=fullInput): the rates, nil for None.
func avCard(x *avCtx, model any, perRequest bool, fullInput float64) map[string]float64 {
	if !ptQTruthy(model) {
		return nil
	}
	m, ok := model.(string)
	if !ok {
		ptQFail("rate card of a model that is not a str")
	}
	card := dbPricingTables(x.db).card(m, dbPricingTier(x.db))
	if card.Kind != "claude" || len(card.Rates) == 0 {
		return nil
	}
	if perRequest && card.LC != nil && fullInput > card.LCThreshold {
		return card.LC
	}
	return card.Rates
}

// avRate is card.get(key, def) (has=false: the key is missing and def is None).
func avRate(card map[string]float64, key string) (float64, bool) {
	v, ok := card[key]
	return v, ok
}

// ---- prefix_cost._ledger_activity ----------------------------------------------------------

type avActivity struct {
	models        []string // requests_by_model keys, insertion order
	requests      map[string]int64
	writes        map[string]int64
	totalRequests int64
}

func avLedgerActivity(x *avCtx, db *sqlDB, now time.Time, days int) avActivity {
	cutoff := avLocalDaysAgo(now, days).Format("2006-01-02")
	today := now.In(time.Local).Format("2006-01-02")
	cols := map[string]bool{}
	for _, r := range avQuery(db, "PRAGMA table_info(session_log)") {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	usageCol, callsCol := "daily_usage_json", "NULL"
	if cols["parent_daily_usage_json"] {
		usageCol = "parent_daily_usage_json"
	}
	if cols["daily_calls_json"] {
		callsCol = "daily_calls_json"
	}
	act := avActivity{requests: map[string]int64{}, writes: map[string]int64{}}
	for _, r := range avQuery(db, "SELECT "+usageCol+", "+callsCol+" FROM session_log") {
		raw := r[0]
		if !ptQTruthy(raw) {
			raw = "{}"
		}
		s, ok := raw.(string)
		if !ok {
			if _, blob := raw.([]byte); blob {
				ptQFail("usage JSON stored as a blob")
			}
			continue // json.loads(int / float): TypeError
		}
		dv, err := jsonLoads(s)
		if err == errPyJSONUnsure {
			ptQFail("usage JSON this port does not judge")
		}
		daily, isObj := dv.(jsonObj)
		if err != nil || !isObj {
			continue
		}
		calls := jsonObj{}
		if ptQTruthy(r[1]) {
			cs, ok := r[1].(string)
			if !ok {
				if _, blob := r[1].([]byte); blob {
					ptQFail("calls JSON stored as a blob")
				}
			} else if cv, err := jsonLoads(cs); err == nil {
				if o, ok := cv.(jsonObj); ok {
					calls = o
				}
			} else if err == errPyJSONUnsure {
				ptQFail("calls JSON this port does not judge")
			}
		}
		started := false
		keys := make([]int, len(daily))
		for i := range daily {
			keys[i] = i
		}
		sort.SliceStable(keys, func(i, j int) bool { return daily[keys[i]].k < daily[keys[j]].k })
		for _, ki := range keys {
			day, modelsV := daily[ki].k, daily[ki].v
			models, isObj := modelsV.(jsonObj)
			if !(cutoff <= day && day <= today && isObj) {
				continue
			}
			dayCalls := avIntOr0(ptQGet(calls, day, nil))
			var items []jsonKV
			for _, kv := range models {
				if _, ok := kv.v.(jsonObj); ok {
					items = append(items, kv)
				}
			}
			for _, kv := range items {
				model, usage := kv.k, kv.v.(jsonObj)
				dbRunwayLimitUnits(x.db, model, usage) // raises where Python's limit_units does
				var n int64
				switch req := ptQGet(usage, "requests", nil); {
				case ptQTruthy(req):
					n = avIntOf(req)
				case dayCalls != 0:
					n = dayCalls
				default:
					n = 1
				}
				n = max(1, n)
				if _, seen := act.requests[model]; !seen {
					act.models = append(act.models, model)
				}
				act.requests[model] += n
				act.totalRequests += n
				starts := int64(1)
				if started {
					starts = 0
				}
				started = true
				cr := avIntOr0(ptQGet(usage, "cache_read", nil))
				cwV := ptQGet(usage, "cache_create", nil)
				if !ptQTruthy(cwV) {
					cwV = ptQGet(usage, "cache_create_1h", nil)
				}
				cw := avIntOr0(cwV)
				var cold int64
				if v := ptQGet(usage, "cold_rewrites", nil); ptQTruthy(v) {
					cold = avIntOf(v)
				} else if cw > cr && cw > 0 {
					cold = 1
				}
				act.writes[model] += starts + cold
			}
		}
	}
	return act
}

// avPricePrefix is apply_safe._price_prefix(facade, activity, tokens): has=false is None.
func avPricePrefix(x *avCtx, act avActivity, tokens int64) (float64, bool) {
	total := 0.0
	for _, model := range act.models {
		card := avCard(x, model, false, 0)
		cr, okR := avRate(card, "cache_read")
		in, okI := avRate(card, "input")
		if card == nil || !okR || !okI {
			return 0, false
		}
		write, ok := avRate(card, "cache_write_1h")
		if !ok {
			write = in * 2
		}
		count, writes := float64(act.requests[model]), float64(act.writes[model])
		total = float64(total + float64(float64(tokens)*float64(float64(count*cr)+float64(writes*write)))/1000000)
	}
	return total, len(act.models) > 0
}

// ---- _live_usage / _old_enough ----------------------------------------------------------------

// avNamesWithCount adds the names of d whose count is truthy.
func avNamesWithCount(d jsonObj, into map[string]bool) {
	for _, kv := range d {
		if ptQTruthy(kv.v) {
			into[kv.k] = true
		}
	}
}

// avLiveUsage is apply_safe._live_usage(facade, cutoff): ok=false is None.
func avLiveUsage(x *avCtx, cutoff string) (used, tools map[string]bool, ok bool) {
	e := x.sc.e
	files := colFindAllJSONLDays(e, 30)
	if len(files) == 0 {
		return nil, nil, false
	}
	used, tools = map[string]bool{}, map[string]bool{}
	for _, f := range files {
		for _, t := range append([]string{f.Path}, colFindSubagentJSONL(f.Path)...) {
			parsed := colParseSession(e, t)
			if parsed == nil {
				return nil, nil, false
			}
			daily, isObj := ptQGet(parsed, "daily_metrics", nil).(jsonObj)
			if !isObj {
				return nil, nil, false
			}
			for _, field := range []struct {
				key    string
				target map[string]bool
			}{{"skills_used", used}, {"tool_calls", tools}} {
				life := ptQGet(parsed, field.key, nil)
				if !ptQTruthy(life) {
					life = jsonObj{}
				}
				d, isObj := life.(jsonObj)
				if !isObj {
					return nil, nil, false
				}
				avNamesWithCount(d, field.target)
			}
			for _, kv := range daily {
				if kv.k < cutoff {
					continue
				}
				m, isObj := kv.v.(jsonObj)
				sk, ok1 := ptQGet(m, "skills", nil).(jsonObj)
				tc, ok2 := ptQGet(m, "tool_calls", nil).(jsonObj)
				if !isObj || !ok1 || !ok2 {
					return nil, nil, false
				}
				avNamesWithCount(sk, used)
				avNamesWithCount(tc, tools)
			}
		}
	}
	return used, tools, true
}

// avOldEnough is apply_safe._old_enough(path).
func avOldEnough(p string, now time.Time) bool {
	st, err := os.Lstat(p)
	if err != nil {
		return false
	}
	cut := avLocalDaysAgo(now, 30)
	return !st.ModTime().After(cut)
}

// avAlnumLower is the plan's `normalized` lambda (str.isalnum / str.lower).
func avAlnumLower(s string) string {
	if pyUnicodeRisky(s) {
		ptQFail("MCP name with characters Python's Unicode tables read differently")
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsNumber(r):
		case r == 'İ': // the one character str.lower() turns into two
			b.WriteString("i̇")
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// ---- build_plan ------------------------------------------------------------------------------

type avInvRow struct {
	name, kind string
	tokens     int64
	duplicate  bool
}

// avBuildPlan is apply_safe.build_plan(facade).
func avBuildPlan(x *avCtx) jsonObj {
	now := time.Now()
	comps := x.components()
	var management jsonObj
	if ssStructCatch(func() { management = dmManageData(x.c) }) {
		ptQFail("_collect_management_data raised")
	}
	db := avOpenTrendsRO(x, time.Second)
	act := avLedgerActivity(x, db, now, 30)
	cutoff := avLocalDaysAgo(now, 30).Format("2006-01-02")
	used := map[string]bool{}
	for _, r := range avQuery(db, "SELECT DISTINCT skill FROM skill_daily WHERE date >= ? AND invocations > 0", cutoff) {
		if s, ok := r[0].(string); ok {
			used[s] = true
		}
	}
	metrics := avQuery(db, "SELECT daily_metrics_json FROM session_log WHERE COALESCE(last_activity_day,date) >= ?", cutoff)
	db.close()
	tools := map[string]bool{}
	toolsKnown := len(metrics) > 0
	for _, r := range metrics {
		s, ok := r[0].(string)
		if !ok {
			if _, blob := r[0].([]byte); blob {
				ptQFail("metrics JSON stored as a blob")
			}
			toolsKnown = false // json.loads(None / int): TypeError
			continue
		}
		v, err := jsonLoads(s)
		if err == errPyJSONUnsure {
			ptQFail("metrics JSON this port does not judge")
		}
		days, isObj := v.(jsonObj)
		if err != nil || !isObj {
			toolsKnown = false
			continue
		}
		local := map[string]bool{}
		bad := false
		for _, kv := range days {
			if kv.k < cutoff {
				continue
			}
			vals, isObj := kv.v.(jsonObj)
			tc, ok := ptQGet(vals, "tool_calls", nil).(jsonObj)
			if !isObj || !ok {
				bad = true
				break
			}
			avNamesWithCount(tc, local)
		}
		for k := range local { // names added before the raise stay in the set
			tools[k] = true
		}
		if bad {
			toolsKnown = false
		}
	}

	skillInfo := dbCoachDict(comps, "skills")
	if liveUsed, liveTools, ok := avLiveUsage(x, cutoff); ok {
		for k := range liveUsed {
			used[k] = true
		}
		for k := range liveTools {
			tools[k] = true
		}
	} else {
		used = map[string]bool{}
		names, _ := ptQGet(skillInfo, "names", nil).([]any)
		for _, n := range names {
			if s, ok := n.(string); ok {
				used[s] = true
			}
		}
		toolsKnown = false
	}

	product := dbPlanProductFromFacade(x.db)
	atCapFalse := false
	if b, ok := product.atCap.(bool); ok && !b {
		atCapFalse = true
	}
	listingEligible := !product.incomplete && atCapFalse
	aliases, _ := ptQGet(skillInfo, "name_to_dir", nil).(jsonObj)
	usedDirs := map[string]bool{}
	for name := range used {
		for _, part := range append([]string{name}, strings.Split(name, ":")...) {
			usedDirs[part] = true
			if a, ok := ptQGet(aliases, part, nil).(string); ok {
				usedDirs[a] = true
			} else if _, has := jsonObjGet(aliases, part); has {
				ptQFail("skill alias that is not a str")
			} else {
				usedDirs[part] = true
			}
		}
	}
	pluginNames := map[string]bool{}
	pnames, _ := ptQGet(dbCoachDict(comps, "plugin_skills"), "names", nil).([]any)
	for _, n := range pnames {
		s, ok := n.(string)
		if !ok {
			ptQFail("plugin skill name that is not a str")
		}
		parts := strings.SplitN(s, ":", 2)
		pluginNames[parts[len(parts)-1]] = true
	}
	details := dbCoachDict(comps, "skills_detail")
	var inventory []avInvRow
	if listingEligible {
		names, _ := ptQGet(skillInfo, "names", nil).([]any)
		for _, n := range names {
			name, ok := n.(string)
			if !ok || name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
				continue
			}
			p := filepath.Join(x.c.env.claudeDir, "skills", name)
			if !dmIsDir(p) || !avOldEnough(p, now) || usedDirs[name] {
				continue
			}
			d, _ := ptQGet(details, name, nil).(jsonObj)
			tokens := avIntOr0(ptQGet(d, "frontmatter_tokens", nil))
			if tokens <= 0 {
				continue
			}
			dup := false
			if pluginNames[name] {
				if dmIsLink(p) {
					dup = true
				} else {
					entries, err := os.ReadDir(p)
					if err != nil {
						ptQFail("skill directory that does not list")
					}
					dup = true
					for _, e := range entries {
						if e.Name() != "SKILL.md" && !strings.HasPrefix(e.Name(), ".") {
							dup = false
							break
						}
					}
				}
			}
			inventory = append(inventory, avInvRow{name, "skill", tokens, dup})
		}
	}
	if toolsKnown && avOldEnough(ssSettingsPath(x.c), now) {
		rows := map[string]int64{}
		for _, u := range product.unused {
			if u.server != "" {
				rows[dbPlanNormalize(u.server)] = u.tokens
			}
		}
		active, _ := ptQGet(dbCoachDict(management, "mcp_servers"), "active", []any{}).([]any)
		for _, sv := range active {
			server, _ := sv.(jsonObj)
			name, _ := ptQGet(server, "name", nil).(string)
			called := false
			if name != "" {
				want := avAlnumLower(name)
				for tool := range tools {
					if strings.HasPrefix(tool, "mcp__") && avAlnumLower(strings.SplitN(tool, "__", 3)[1]) == want {
						called = true
						break
					}
				}
			}
			tokens := int64(0)
			if name != "" {
				tokens = rows[dbPlanNormalize(name)]
			}
			if name != "" && tokens > 0 && !called && !product.incomplete {
				inventory = append(inventory, avInvRow{name: name, kind: "mcp_server", tokens: tokens})
			}
		}
	}
	// prefix_cost_report(days=30, inventory): every row is unused here and keeps its tokens;
	// its second ledger read is the same read again.
	db2 := avOpenTrendsRO(x, time.Second)
	avLedgerActivity(x, db2, now, 30)
	db2.close()
	evidence := map[string]int64{}
	for _, row := range inventory {
		evidence[row.kind+"\x00"+row.name] = row.tokens
	}

	var items []jsonObj
	if act.totalRequests > 0 {
		for _, row := range inventory {
			tokens := evidence[row.kind+"\x00"+row.name]
			kind := "unused_mcp"
			if row.kind == "skill" {
				kind = "unused_skill"
				if row.duplicate {
					kind = "duplicate_skill"
				}
			}
			var net any
			if f, ok := avPricePrefix(x, act, tokens); ok {
				if f <= 0 {
					continue
				}
				net = f
			}
			label := "Archive skill "
			if kind == "unused_mcp" {
				label = "Disable unused server "
			}
			items = append(items, jsonObj{
				{"id", kind + ":" + row.name}, {"kind", kind}, {"label", label + row.name},
				{"tokens_per_request", tokens}, {"net_usd_month", net}, {"own_cost_usd_month", 0.0},
				{"basis", "0 uses in 30 days; " + itoa64(tokens) + " tokens on " + itoa64(act.totalRequests) + " requests"},
				{"undo", mcCmdText(x.c.plan.root, "measure.py apply-safe --undo <receipt_id>")}, {"default_selected", true},
			})
		}
	}
	order := map[string]int{"duplicate_skill": 0, "unused_skill": 1, "unused_mcp": 2}
	sort.SliceStable(items, func(i, j int) bool {
		ki, kj := order[ptQGet(items[i], "kind", "").(string)], order[ptQGet(items[j], "kind", "").(string)]
		if ki != kj {
			return ki < kj
		}
		return ptQGet(items[i], "id", "").(string) < ptQGet(items[j], "id", "").(string)
	})
	advice := avRecommend(x)
	if advice != nil && !ptQTruthy(ptQGet(advice, "blocked", nil)) {
		items = append(items, avCompactPlanItem(advice))
	}
	for _, planner := range []func(*avCtx) jsonObj{avColdPlanItem, avKeepwarmPlanItem} {
		var item jsonObj
		if avCatch(func() { item = planner(x) }) != "" || item == nil {
			continue
		}
		net := ptQGet(item, "net_usd_month", nil)
		if net == nil || avFloatOf(net) > 0 {
			items = append(items, item)
		}
	}
	plan := jsonObj{{"schema", int64(1)}, {"generated_at", dbISOFormat(now, time.Local)}, {"window_days", int64(30)},
		{"items", avItemsAny(items)}}
	if advice != nil && ptQTruthy(ptQGet(advice, "blocked", nil)) {
		plan = append(plan, jsonKV{"advice", ptQGet(advice, "text", nil)})
	}
	plan = append(plan, jsonKV{"total_net_usd_month", avTotalNet(items)}, jsonKV{"token", avPlanToken(items)})
	return plan
}

func avItemsAny(items []jsonObj) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, it)
	}
	return out
}

// avPlanItems is plan['items'] as dicts.
func avPlanItems(plan jsonObj) []jsonObj {
	list, _ := ptQGet(plan, "items", nil).([]any)
	out := make([]jsonObj, 0, len(list))
	for _, v := range list {
		o, ok := v.(jsonObj)
		if !ok {
			ptQFail("plan item that is not a dict")
		}
		out = append(out, o)
	}
	return out
}

// avTotalNet is sum(float(i['net_usd_month']) for i in items if not None).
func avTotalNet(items []jsonObj) any {
	var vals []pyNum
	for _, it := range items {
		if v := ptQGet(it, "net_usd_month", nil); v != nil {
			vals = append(vals, pyFl(avFloatOf(v)))
		}
	}
	return avNum(pySumN(vals...))
}

// avSortedJSON is v with every dict's keys sorted (json.dumps(sort_keys=True)).
func avSortedJSON(v any) any {
	switch x := v.(type) {
	case jsonObj:
		out := make(jsonObj, len(x))
		copy(out, x)
		sort.SliceStable(out, func(i, j int) bool { return out[i].k < out[j].k })
		for i := range out {
			out[i].v = avSortedJSON(out[i].v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = avSortedJSON(e)
		}
		return out
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			avRaise("ValueError") // allow_nan=False
		}
	}
	return v
}

// avPlanToken is apply_safe.plan_token(items).
func avPlanToken(items []jsonObj) string {
	entries := make([]jsonObj, 0, len(items))
	for _, it := range items {
		e := jsonObj{}
		for _, k := range []string{"id", "kind", "tokens_per_request", "model", "per_model", "current", "target"} {
			e = append(e, jsonKV{k, ptQGet(it, k, nil)})
		}
		for _, k := range []string{"net_usd_month", "own_cost_usd_month"} {
			var r any
			if v := ptQGet(it, k, nil); v != nil {
				r = pyRoundN(pyFl(avFloatOf(v)), 2).f
			}
			e = append(e, jsonKV{k, r})
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, ok1 := ptQGet(entries[i], "id", nil).(string)
		b, ok2 := ptQGet(entries[j], "id", nil).(string)
		if !ok1 || !ok2 {
			ptQFail("plan item id that is not a str")
		}
		return a < b
	})
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = avSortedJSON(e)
	}
	sum := sha256.Sum256([]byte(colTailDumpsCompact(list)))
	return hex.EncodeToString(sum[:])
}
