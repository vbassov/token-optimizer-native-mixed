//go:build windows

package analytics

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// AvExc is a Python exception this port raises on purpose; the lane wrappers
// (`except Exception`) catch it, anything else goes on up.
type AvExc struct{ Name string }

func AvRaise(name string) { panic(AvExc{name}) }

// avCaught is an emulated Python exception the apply lanes' `except
// Exception` catches, by its class name: AvExc, the runway and story
// exceptions of the reused dashboard code, and dbcore.SsStructRaise. The
// method is exported: dbcore's types cannot implement an unexported one.
type avCaught interface{ AvClass() string }

func (e AvExc) AvClass() string { return e.Name }

// AvCatch runs fn as `try: ... except Exception:`; name is the class of the
// exception caught ("" when fn returned). Hand-offs (pyx.Fail, store.ColFail) are
// not exceptions and go on up.
func AvCatch(fn func()) string {
	if e, caught := platform.CatchAs[avCaught](fn); caught {
		return e.AvClass()
	}
	return ""
}

// AvIntOf is int(v) for a value that is not None.
func AvIntOf(v any) int64 {
	if s, ok := v.(string); ok {
		n, valid, sure := pyx.IntStr(s)
		if !sure {
			pyx.Fail("int() of a str this port does not judge")
		}
		if !valid {
			AvRaise("ValueError")
		}
		return n
	}
	n, ok := pyx.NumOf(v)
	if !ok {
		AvRaise("TypeError")
	}
	if !n.IsF {
		return n.I
	}
	if math.IsNaN(n.F) {
		AvRaise("ValueError")
	}
	if math.IsInf(n.F, 0) || math.Abs(n.F) >= 9.2e18 {
		pyx.Fail("int() of a huge float")
	}
	return pyx.TruncInt(n.F)
}

// AvIntOr0 is int(v or 0).
func AvIntOr0(v any) int64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	return AvIntOf(v)
}

// AvFloatOf is float(v).
func AvFloatOf(v any) float64 {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		if st == pyx.FloatTypeError {
			AvRaise("TypeError")
		}
		AvRaise("ValueError")
	}
	return f
}

// avNum is a pyx.Num as a JSON value.
func avNum(n pyx.Num) any {
	if n.IsF {
		return n.F
	}
	return n.I
}

// avQuery is conn.execute(sql, args).fetchall(); a sqlite3 error raises.
func avQuery(db *platform.SQLDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
	if err != nil {
		if e, ok := err.(*platform.SQLError); ok {
			AvRaise(e.Class)
		}
		AvRaise("OperationalError")
	}
	return rows
}

// avOpenTrendsRO is facade._open_trends_db_readonly(timeout): a missing or
// unopenable database raises.
func avOpenTrendsRO(x *AvCtx, timeout time.Duration) *platform.SQLDB {
	db, ok := platform.SQLConnectRO(x.Db.TrendsDB, timeout)
	if !ok {
		AvRaise("OperationalError")
	}
	return db
}

// avLocalDaysAgo is (datetime.now() - timedelta(days=n)) as a local wall time.
func avLocalDaysAgo(now time.Time, n int) time.Time {
	t := now.In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day()-n, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
}

// AvCard is limit_units._resolve_card(facade, model, per_request=perRequest,
// full_input=fullInput): the rates, nil for None.
func AvCard(x *AvCtx, model any, perRequest bool, fullInput float64) map[string]float64 {
	if !pyx.PtQTruthy(model) {
		return nil
	}
	m, ok := model.(string)
	if !ok {
		pyx.Fail("rate card of a model that is not a str")
	}
	card := dbcore.PricingTables(x.Db).Card(m, dbcore.PricingTier(x.Db))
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

type avActivity struct {
	models        []string // requests_by_model keys, insertion order
	requests      map[string]int64
	writes        map[string]int64
	totalRequests int64
}

func avLedgerActivity(x *AvCtx, db *platform.SQLDB, now time.Time, days int) avActivity {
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
		if !pyx.PtQTruthy(raw) {
			raw = "{}"
		}
		s, ok := raw.(string)
		if !ok {
			if _, blob := raw.([]byte); blob {
				pyx.Fail("usage JSON stored as a blob")
			}
			continue // json.loads(int / float): TypeError
		}
		dv, err := pyx.Loads(s)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("usage JSON this port does not judge")
		}
		daily, isObj := dv.(pyx.Dict)
		if err != nil || !isObj {
			continue
		}
		calls := pyx.Dict{}
		if pyx.PtQTruthy(r[1]) {
			cs, ok := r[1].(string)
			if !ok {
				if _, blob := r[1].([]byte); blob {
					pyx.Fail("calls JSON stored as a blob")
				}
			} else if cv, err := pyx.Loads(cs); err == nil {
				if o, ok := cv.(pyx.Dict); ok {
					calls = o
				}
			} else if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("calls JSON this port does not judge")
			}
		}
		started := false
		keys := make([]int, len(daily))
		for i := range daily {
			keys[i] = i
		}
		sort.SliceStable(keys, func(i, j int) bool { return daily[keys[i]].K < daily[keys[j]].K })
		for _, ki := range keys {
			day, modelsV := daily[ki].K, daily[ki].V
			models, isObj := modelsV.(pyx.Dict)
			if !(cutoff <= day && day <= today && isObj) {
				continue
			}
			dayCalls := AvIntOr0(pyx.DictGetOr(calls, day, nil))
			var items []pyx.DictItem
			for _, kv := range models {
				if _, ok := kv.V.(pyx.Dict); ok {
					items = append(items, kv)
				}
			}
			for _, kv := range items {
				model, usage := kv.K, kv.V.(pyx.Dict)
				dbRunwayLimitUnits(x.Db, model, usage) // raises where Python's limit_units does
				var n int64
				switch req := pyx.DictGetOr(usage, "requests", nil); {
				case pyx.PtQTruthy(req):
					n = AvIntOf(req)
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
				cr := AvIntOr0(pyx.DictGetOr(usage, "cache_read", nil))
				cwV := pyx.DictGetOr(usage, "cache_create", nil)
				if !pyx.PtQTruthy(cwV) {
					cwV = pyx.DictGetOr(usage, "cache_create_1h", nil)
				}
				cw := AvIntOr0(cwV)
				var cold int64
				if v := pyx.DictGetOr(usage, "cold_rewrites", nil); pyx.PtQTruthy(v) {
					cold = AvIntOf(v)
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
func avPricePrefix(x *AvCtx, act avActivity, tokens int64) (float64, bool) {
	total := 0.0
	for _, model := range act.models {
		card := AvCard(x, model, false, 0)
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

// avNamesWithCount adds the names of d whose count is truthy.
func avNamesWithCount(d pyx.Dict, into map[string]bool) {
	for _, kv := range d {
		if pyx.PtQTruthy(kv.V) {
			into[kv.K] = true
		}
	}
}

// avLiveUsage is apply_safe._live_usage(facade, cutoff): ok=false is None.
func avLiveUsage(x *AvCtx, cutoff string) (used, tools map[string]bool, ok bool) {
	e := x.Sc.E
	files := collect.FindAllJSONLDays(e, 30)
	if len(files) == 0 {
		return nil, nil, false
	}
	used, tools = map[string]bool{}, map[string]bool{}
	pre := avPrefetchSessions(e, files)
	defer pre.Stop()
	for i, f := range files {
		pre.Reached(i)
		for _, t := range append([]string{f.Path}, collect.FindSubagentJSONL(f.Path)...) {
			parsed := ledger.ColParseSessionShared(e, t) // read only
			if parsed == nil {
				return nil, nil, false
			}
			daily, isObj := pyx.DictGetOr(parsed, "daily_metrics", nil).(pyx.Dict)
			if !isObj {
				return nil, nil, false
			}
			for _, field := range []struct {
				key    string
				target map[string]bool
			}{{"skills_used", used}, {"tool_calls", tools}} {
				life := pyx.DictGetOr(parsed, field.key, nil)
				if !pyx.PtQTruthy(life) {
					life = pyx.Dict{}
				}
				d, isObj := life.(pyx.Dict)
				if !isObj {
					return nil, nil, false
				}
				avNamesWithCount(d, field.target)
			}
			for _, kv := range daily {
				if kv.K < cutoff {
					continue
				}
				m, isObj := kv.V.(pyx.Dict)
				sk, ok1 := pyx.DictGetOr(m, "skills", nil).(pyx.Dict)
				tc, ok2 := pyx.DictGetOr(m, "tool_calls", nil).(pyx.Dict)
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

// avPrefetchSessions warms ColParseSession of each file and its subagents
// ahead of avLiveUsage's loop (ledger/col_prefetch.go). nil: no prefetch.
func avPrefetchSessions(e *store.ColEnv, files []collect.ColFile) *ledger.ColPrefetch {
	if !ledger.ColPrefetchOK(e) {
		return nil
	}
	return ledger.StartColPrefetch(len(files), ledger.ColPrefetchWorkers(),
		func(i int, step ledger.ColPrefetchStep) {
			if !step(files[i].Size()) {
				return
			}
			ledger.ColPrefetchSession(e, files[i].Path)
			for _, s := range collect.FindSubagentJSONL(files[i].Path) {
				if !step(ledger.ColPrefetchFileSize(s)) {
					return
				}
				ledger.ColPrefetchSession(e, s)
			}
		})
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
	if pyx.UnicodeRisky(s) {
		pyx.Fail("MCP name with characters Python's Unicode tables read differently")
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

type avInvRow struct {
	name, kind string
	tokens     int64
	duplicate  bool
}

// AvBuildPlan is apply_safe.build_plan(facade).
func AvBuildPlan(x *AvCtx) pyx.Dict {
	now := time.Now()
	comps := x.Components()
	var management pyx.Dict
	if settings.SsStructCatch(func() { management = DmManageData(x.C) }) {
		pyx.Fail("_collect_management_data raised")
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
	covered := avHistoryCovers(db, cutoff)
	db.Close()
	tools := map[string]bool{}
	toolsKnown := len(metrics) > 0
	for _, r := range metrics {
		s, ok := r[0].(string)
		if !ok {
			if _, blob := r[0].([]byte); blob {
				pyx.Fail("metrics JSON stored as a blob")
			}
			toolsKnown = false // json.loads(None / int): TypeError
			continue
		}
		v, err := pyx.Loads(s)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("metrics JSON this port does not judge")
		}
		days, isObj := v.(pyx.Dict)
		if err != nil || !isObj {
			toolsKnown = false
			continue
		}
		local := map[string]bool{}
		bad := false
		for _, kv := range days {
			if kv.K < cutoff {
				continue
			}
			vals, isObj := kv.V.(pyx.Dict)
			tc, ok := pyx.DictGetOr(vals, "tool_calls", nil).(pyx.Dict)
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

	skillInfo := DbCoachDict(comps, "skills")
	if liveUsed, liveTools, ok := avLiveUsage(x, cutoff); ok {
		for k := range liveUsed {
			used[k] = true
		}
		for k := range liveTools {
			tools[k] = true
		}
	} else {
		used = map[string]bool{}
		names, _ := pyx.DictGetOr(skillInfo, "names", nil).([]any)
		for _, n := range names {
			if s, ok := n.(string); ok {
				used[s] = true
			}
		}
		toolsKnown = false
	}

	product := DbPlanProductFromFacade(x.Db)
	atCapFalse := false
	if b, ok := product.atCap.(bool); ok && !b {
		atCapFalse = true
	}
	listingEligible := !product.incomplete && atCapFalse
	aliases, _ := pyx.DictGetOr(skillInfo, "name_to_dir", nil).(pyx.Dict)
	usedDirs := map[string]bool{}
	for name := range used {
		for _, part := range append([]string{name}, strings.Split(name, ":")...) {
			usedDirs[part] = true
			if a, ok := pyx.DictGetOr(aliases, part, nil).(string); ok {
				usedDirs[a] = true
			} else if _, has := pyx.DictGet(aliases, part); has {
				pyx.Fail("skill alias that is not a str")
			} else {
				usedDirs[part] = true
			}
		}
	}
	pluginDirs := avPluginSkillDirs(x)
	details := DbCoachDict(comps, "skills_detail")
	var inventory []avInvRow
	if listingEligible {
		names, _ := pyx.DictGetOr(skillInfo, "names", nil).([]any)
		for _, n := range names {
			name, ok := n.(string)
			if !ok || name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
				continue
			}
			p := filepath.Join(x.C.Env.ClaudeDir, "skills", name)
			if !platform.DmIsDir(p) || !avOldEnough(p, now) || usedDirs[name] {
				continue
			}
			d, _ := pyx.DictGetOr(details, name, nil).(pyx.Dict)
			tokens := AvIntOr0(pyx.DictGetOr(d, "frontmatter_tokens", nil))
			if tokens <= 0 {
				continue
			}
			dup, _ := AvSkillDuplicate(p, pluginDirs[name])
			inventory = append(inventory, avInvRow{name, "skill", tokens, dup})
		}
	}

	// "Unused" needs 30 days of history and no file that names the skill; a
	// duplicate needs neither, its plugin copy stays.
	var notes []string
	if !covered {
		notes = append(notes, "Unused skills and MCP servers are not offered: local history does not reach back 30 days yet.")
		toolsKnown = false
	}
	want := map[string][]string{}
	for _, row := range inventory {
		if row.duplicate || !covered {
			continue
		}
		names := []string{strings.ToLower(row.name)}
		for _, kv := range aliases {
			if dir, _ := kv.V.(string); dir == row.name && kv.K != row.name {
				names = append(names, strings.ToLower(kv.K))
			}
		}
		want[row.name] = names
	}
	referenced, unchecked := map[string]bool{}, ""
	if len(want) > 0 {
		referenced, unchecked = avSkillReferences(x, want)
		if unchecked != "" {
			notes = append(notes, "Unused skills are not offered: "+unchecked+" could not be checked for references to them.")
		}
	}
	kept := inventory[:0]
	for _, row := range inventory {
		if row.duplicate || covered && unchecked == "" && !referenced[row.name] {
			kept = append(kept, row)
		}
	}
	inventory = kept

	if toolsKnown && avOldEnough(settings.SsSettingsPath(x.C), now) {
		rows := map[string]int64{}
		for _, u := range product.unused {
			if u.server != "" {
				rows[dbPlanNormalize(u.server)] = u.tokens
			}
		}
		active, _ := pyx.DictGetOr(DbCoachDict(management, "mcp_servers"), "active", []any{}).([]any)
		for _, sv := range active {
			server, _ := sv.(pyx.Dict)
			name, _ := pyx.DictGetOr(server, "name", nil).(string)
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
	db2.Close()
	evidence := map[string]int64{}
	for _, row := range inventory {
		evidence[row.kind+"\x00"+row.name] = row.tokens
	}

	var items []pyx.Dict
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
			why := "0 uses in 30 days; "
			if kind == "duplicate_skill" {
				why = "same content as the plugin's copy; "
			}
			item := pyx.Dict{
				{K: "id", V: kind + ":" + row.name}, {K: "kind", V: kind}, {K: "label", V: label + row.name},
				{K: "tokens_per_request", V: tokens}, {K: "net_usd_month", V: net}, {K: "own_cost_usd_month", V: 0.0},
				{K: "basis", V: why + pyx.Itoa64(tokens) + " tokens on " + pyx.Itoa64(act.totalRequests) + " requests"},
				{K: "undo", V: keepwarm.McCmdText(x.C.Plan.Root, "measure.py apply-safe --undo <receipt_id>")}, {K: "default_selected", V: true},
			}
			if row.kind == "skill" {
				digest, ok := AvSkillDigest(filepath.Join(x.C.Env.ClaudeDir, "skills", row.name))
				if !ok {
					notes = append(notes, "Skill "+row.name+" is not offered: its files could not all be read.")
					continue
				}
				item = append(item, pyx.DictItem{K: "content", V: digest})
			}
			items = append(items, item)
		}
	}
	order := map[string]int{"duplicate_skill": 0, "unused_skill": 1, "unused_mcp": 2}
	sort.SliceStable(items, func(i, j int) bool {
		ki, kj := order[pyx.DictGetOr(items[i], "kind", "").(string)], order[pyx.DictGetOr(items[j], "kind", "").(string)]
		if ki != kj {
			return ki < kj
		}
		return pyx.DictGetOr(items[i], "id", "").(string) < pyx.DictGetOr(items[j], "id", "").(string)
	})
	advice := AvRecommend(x)
	if advice != nil && !pyx.PtQTruthy(pyx.DictGetOr(advice, "blocked", nil)) {
		items = append(items, avCompactPlanItem(advice))
	}
	for _, planner := range []func(*AvCtx) pyx.Dict{avColdPlanItem, avKeepwarmPlanItem} {
		var item pyx.Dict
		if AvCatch(func() { item = planner(x) }) != "" || item == nil {
			continue
		}
		net := pyx.DictGetOr(item, "net_usd_month", nil)
		if net == nil || AvFloatOf(net) > 0 {
			items = append(items, item)
		}
	}
	plan := pyx.Dict{{K: "schema", V: int64(1)}, {K: "generated_at", V: dbcore.ISOFormat(now, time.Local)}, {K: "window_days", V: int64(30)},
		{K: "items", V: AvItemsAny(items)}}
	if advice != nil && pyx.PtQTruthy(pyx.DictGetOr(advice, "blocked", nil)) {
		if s, ok := pyx.DictGetOr(advice, "text", nil).(string); ok && s != "" {
			notes = append([]string{s}, notes...)
		}
	}
	if len(notes) > 0 {
		plan = append(plan, pyx.DictItem{K: "advice", V: strings.Join(notes, " ")})
	}
	plan = append(plan, pyx.DictItem{K: "total_net_usd_month", V: AvTotalNet(items)}, pyx.DictItem{K: "token", V: AvPlanToken(items)})
	return plan
}

func AvItemsAny(items []pyx.Dict) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, it)
	}
	return out
}

// AvTotalNet is sum(float(i['net_usd_month']) for i in items if not None).
func AvTotalNet(items []pyx.Dict) any {
	var vals []pyx.Num
	for _, it := range items {
		if v := pyx.DictGetOr(it, "net_usd_month", nil); v != nil {
			vals = append(vals, pyx.Fl(AvFloatOf(v)))
		}
	}
	return avNum(pyx.SumN(vals...))
}

// avSortedJSON is v with every dict's keys sorted (json.dumps(sort_keys=True)).
func avSortedJSON(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		out := make(pyx.Dict, len(x))
		copy(out, x)
		sort.SliceStable(out, func(i, j int) bool { return out[i].K < out[j].K })
		for i := range out {
			out[i].V = avSortedJSON(out[i].V)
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
			AvRaise("ValueError") // allow_nan=False
		}
	}
	return v
}

// AvPlanToken is apply_safe.plan_token(items).
func AvPlanToken(items []pyx.Dict) string {
	entries := make([]pyx.Dict, 0, len(items))
	for _, it := range items {
		e := pyx.Dict{}
		for _, k := range []string{"id", "kind", "tokens_per_request", "model", "per_model", "current", "target"} {
			e = append(e, pyx.DictItem{K: k, V: pyx.DictGetOr(it, k, nil)})
		}
		for _, k := range []string{"net_usd_month", "own_cost_usd_month"} {
			var r any
			if v := pyx.DictGetOr(it, k, nil); v != nil {
				r = pyx.RoundN(pyx.Fl(AvFloatOf(v)), 2).F
			}
			e = append(e, pyx.DictItem{K: k, V: r})
		}
		// a skill item is bound to the content shown
		if v := pyx.DictGetOr(it, "content", nil); v != nil {
			e = append(e, pyx.DictItem{K: "content", V: v})
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, ok1 := pyx.DictGetOr(entries[i], "id", nil).(string)
		b, ok2 := pyx.DictGetOr(entries[j], "id", nil).(string)
		if !ok1 || !ok2 {
			pyx.Fail("plan item id that is not a str")
		}
		return a < b
	})
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = avSortedJSON(e)
	}
	sum := sha256.Sum256([]byte(collect.TailDumpsCompact(list)))
	return hex.EncodeToString(sum[:])
}
