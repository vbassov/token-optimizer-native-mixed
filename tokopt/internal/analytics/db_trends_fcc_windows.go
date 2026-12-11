package analytics

// db_trends_fcc_windows.go: trends["first_call_context"].
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	first_call_context._optimizer_commands / _text / observe / _quantile / summarize /
//	  transcript / collect (_collect_uncached)          dbTrendsFirstCallContext and helpers
//	evidence_parallel.first_call                      dbTrendsFirstCall (the process pool of
//	                                                   256+ files yields the same items in order)
//	structural_ledger._read_jsonl / load_trims / load_trims_from   dbTrendsLoadTrims
//
// collect's one-minute process cache never matters: the build calls it once.

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var dbTrendsRelevantType = pyx.LazyPy(`"type"\s*:\s*"(?:assistant|user|attachment)"`, 0)

// dbTrendsLazyCommands is _optimizer_commands() behind its lru_cache: read on first use only.
func dbTrendsLazyCommands(c *dbcore.DbCtx) func() map[string]bool {
	var m map[string]bool
	return func() map[string]bool {
		if m == nil {
			m = dbTrendsCommands(c)
		}
		return m
	}
}

// dbTrendsCommands is first_call_context._optimizer_commands(): the command strings registered in
// the plugin's hooks/hooks.json.
func dbTrendsCommands(c *dbcore.DbCtx) map[string]bool {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_trends_no_plugin_root")
	}
	out := map[string]bool{}
	f := platform.PtQReadJSON(filepath.Join(c.PluginRoot, "hooks", "hooks.json"), false)
	if f.State != platform.JsonFileOK {
		return out // OSError / ValueError: frozenset()
	}
	pending := []any{f.V}
	for len(pending) > 0 {
		item := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch x := item.(type) {
		case pyx.JsonObj:
			if s, ok := settings.SsStructObjVal(x, "command").(string); ok {
				out[s] = true
			}
			for _, kv := range x {
				pending = append(pending, kv.V)
			}
		case []any:
			pending = append(pending, x...)
		}
	}
	return out
}

// dbTrendsText is first_call_context._text(value).
func dbTrendsText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = dbTrendsText(it)
		}
		return strings.Join(parts, "\n")
	case pyx.JsonObj:
		if t, ok := pyx.JsonObjGet(x, "text"); ok {
			return dbTrendsText(t)
		}
		cv, _ := pyx.JsonObjGet(x, "content")
		return dbTrendsText(cv)
	}
	return ""
}

// dbTrendsEstimate is `lambda value: round(len(value) / 4)` (code points, half to even).
func dbTrendsEstimate(s string) int64 {
	n := int64(pyx.RuneLen(s))
	q, r := n/4, n%4
	if r > 2 || (r == 2 && q%2 == 1) {
		q++
	}
	return q
}

// dbTrendsTranscript is first_call_context.transcript(path): the dict rows of a transcript read
// as text (UTF-8, errors="replace", universal newlines), keeping only lines that can matter.
// Opening or reading failures raise OSError.
func dbTrendsTranscript(path string) func(func(pyx.JsonObj) bool) {
	return func(yield func(pyx.JsonObj) bool) {
		if st, err := os.Stat(path); err != nil || st.IsDir() {
			dbTrendsThrow("OSError")
		}
		f, err := os.Open(path)
		if err != nil {
			dbTrendsThrow("OSError")
		}
		defer f.Close()
		r := bufio.NewReaderSize(f, 1<<16)
		for {
			raw, err := r.ReadBytes('\n')
			if err != nil && err != io.EOF {
				dbTrendsThrow("OSError")
			}
			if len(raw) > 0 {
				text, _ := settings.SsStructDecode(raw)
				for _, line := range strings.Split(text, "\r") {
					if !strings.Contains(line, `\u`) && (!strings.Contains(line, `"type"`) || pyx.ReSearch(dbTrendsRelevantType(), line) == nil) {
						continue
					}
					if strings.HasPrefix(line, string(rune(0xFEFF))) {
						continue // json.loads: "Unexpected UTF-8 BOM"
					}
					v, jerr := pyx.JsonLoads(line)
					if jerr == pyx.ErrPyJSONUnsure {
						pyx.PtQFail("db_trends_transcript_json_unsure")
					}
					if jerr != nil {
						continue
					}
					if row, ok := v.(pyx.JsonObj); ok && !yield(row) {
						return
					}
				}
			}
			if err == io.EOF {
				return
			}
		}
	}
}

// dbTrendsHookOutput is one (hookEvent, additionalContext) a token-optimizer hook printed.
type dbTrendsHookOutput struct {
	event any
	ctx   string
}

// dbTrendsGetDictOr is `row.get(k) or {}` used as a dict (.get on anything else raises
// AttributeError).
func dbTrendsGetDictOr(row pyx.JsonObj, k string) pyx.JsonObj {
	v, _ := pyx.JsonObjGet(row, k)
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	return dbTrendsDict(v)
}

// dbTrendsIter is `for item in v or []` over a JSON value (a dict yields its keys, a str its
// characters; a number is not iterable: TypeError).
func dbTrendsIter(v any) []any {
	if !pyx.PtQTruthy(v) {
		return nil
	}
	switch x := v.(type) {
	case []any:
		return x
	case pyx.JsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	}
	dbTrendsThrow("TypeError")
	return nil
}

// dbTrendsStrOf is str(v or "") for a JSON value.
func dbTrendsStrOf(v any) string {
	if !pyx.PtQTruthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return pyx.PtQStr(v)
}

// dbTrendsObservation is observe()'s dict: month, total, components.
type dbTrendsObservation struct {
	month      string
	total      int64
	components pyx.JsonObj // name -> int64, in first-touch order
}

func (o *dbTrendsObservation) obj() pyx.JsonObj {
	return pyx.JsonObj{{K: "month", V: o.month}, {K: "total", V: o.total}, {K: "components", V: append(pyx.JsonObj{}, o.components...)}}
}

// dbTrendsObserve is first_call_context.observe(rows, estimate): the first parent call's measured
// input and the estimated parts in front of it, or nil (None).
func dbTrendsObserve(commands func() map[string]bool, rows func(func(pyx.JsonObj) bool)) *dbTrendsObservation {
	parts := pyx.JsonObj{}
	add := func(name string, n int64) {
		cur, _ := pyx.JsonObjGet(parts, name)
		c, _ := cur.(int64)
		parts = quality.JsonObjSet(parts, name, pyx.AddN(pyx.I(c), pyx.I(n)).I)
	}
	firstUser := false
	var hookOutputs []dbTrendsHookOutput
	for row := range rows {
		if pyx.PtQTruthy(settings.SsStructObjVal(row, "isSidechain")) {
			continue
		}
		kind := settings.SsStructObjVal(row, "type")
		if kind == "assistant" {
			message := dbTrendsGetDictOr(row, "message")
			usage, _ := pyx.JsonObjGet(message, "usage")
			if !pyx.PtQTruthy(usage) {
				usage = pyx.JsonObj{}
			}
			ud, ok := usage.(pyx.JsonObj)
			if !ok || len(ud) == 0 {
				continue
			}
			total := pyx.I(0)
			for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
				n, ok := dbcore.DbPricingIntOrSkip(pyx.PtQGet(ud, k, nil))
				if !ok {
					return nil // TypeError / ValueError
				}
				total = pyx.AddN(total, pyx.I(n))
			}
			ts, isStr := settings.SsStructObjVal(row, "timestamp").(string)
			if total.I <= 0 || !isStr || pyx.RuneLen(ts) < 7 {
				return nil
			}
			return &dbTrendsObservation{month: pyx.RuneHead(ts, 7), total: total.I, components: parts}
		}
		if kind == "user" && !firstUser && !pyx.PtQTruthy(settings.SsStructObjVal(row, "isMeta")) {
			mv, _ := pyx.JsonObjGet(row, "message")
			if !pyx.PtQTruthy(mv) {
				mv = pyx.JsonObj{}
			}
			if message, ok := mv.(pyx.JsonObj); ok && settings.SsStructObjVal(message, "role") == "user" {
				add("first_user", dbTrendsEstimate(dbTrendsText(settings.SsStructObjVal(message, "content"))))
				firstUser = true
			}
		}
		if kind != "attachment" {
			continue
		}
		av, _ := pyx.JsonObjGet(row, "attachment")
		if !pyx.PtQTruthy(av) {
			av = pyx.JsonObj{}
		}
		a, ok := av.(pyx.JsonObj)
		if !ok {
			continue
		}
		typ := settings.SsStructObjVal(a, "type")
		if typ == "hook_success" {
			command := dbTrendsStrOf(settings.SsStructObjVal(a, "command"))
			low := settings.SsStructLower(command)
			if commands()[command] || strings.Contains(low, "token-optimizer") || strings.Contains(low, "token_optimizer") {
				dbTrendsHookContext(a, &hookOutputs)
			}
		}
		switch typ.(type) {
		case []any, pyx.JsonObj:
			dbTrendsThrow("TypeError") // `typ in mapping`: unhashable
		}
		typS, _ := typ.(string)
		mapping := map[string][2]string{
			"skill_listing":          {"skills", "content"},
			"deferred_tools_delta":   {"mcp_tools", "addedLines"},
			"mcp_instructions_delta": {"mcp_instructions", "addedBlocks"},
			"agent_listing_delta":    {"agents", "addedLines"},
		}
		if m, ok := mapping[typS]; ok {
			add(m[0], dbTrendsEstimate(dbTrendsText(settings.SsStructObjVal(a, m[1]))))
			if typS == "deferred_tools_delta" {
				var sum int64
				for _, item := range dbTrendsIter(settings.SsStructObjVal(a, "surfacedDefinitions")) {
					if d, ok := item.(pyx.JsonObj); ok {
						sum += dbTrendsEstimate(dbTrendsText(settings.SsStructObjVal(d, "definition")))
					}
				}
				add(m[0], sum)
			}
			continue
		}
		switch typS {
		case "instructions":
			for _, item := range dbTrendsIter(settings.SsStructObjVal(a, "files")) {
				d, ok := item.(pyx.JsonObj)
				if !ok {
					continue
				}
				path := settings.SsStructLower(strings.ReplaceAll(dbTrendsStrOf(settings.SsStructObjVal(d, "path")), `\`, "/"))
				k := settings.SsStructLower(dbTrendsStrOf(settings.SsStructObjVal(d, "type")))
				name := "other_instructions"
				switch {
				case strings.HasSuffix(path, "/claude.md") || path == "claude.md":
					name = "claude_md"
				case strings.Contains(path, "/memory/") || strings.HasSuffix(path, "/memory.md") || k == "memory":
					name = "memory_files"
				}
				add(name, dbTrendsEstimate(dbTrendsText(settings.SsStructObjVal(d, "content"))))
			}
		case "hook_additional_context":
			event, ok := settings.SsStructObjVal(a, "hookEvent").(string)
			if !ok || (event != "SessionStart" && event != "UserPromptSubmit") {
				continue
			}
			content := dbTrendsText(settings.SsStructObjVal(a, "content"))
			for _, item := range append([]dbTrendsHookOutput(nil), hookOutputs...) {
				if ev, ok := item.event.(string); !ok || ev != event || !strings.Contains(content, item.ctx) {
					continue
				}
				add(event+"_token_optimizer", dbTrendsEstimate(item.ctx))
				content = strings.Replace(content, item.ctx, "", 1)
				for i, h := range hookOutputs {
					if ev, ok := h.event.(string); ok && ev == event && h.ctx == item.ctx {
						hookOutputs = append(hookOutputs[:i:i], hookOutputs[i+1:]...)
						break
					}
				}
			}
			add(event+"_other_or_unknown", dbTrendsEstimate(content))
		}
	}
	return nil
}

// dbTrendsHookContext is the hook_success branch's try block: the hook's JSON stdout and its
// additionalContext (ValueError / TypeError / AttributeError are swallowed).
func dbTrendsHookContext(a pyx.JsonObj, out *[]dbTrendsHookOutput) {
	stdout := settings.SsStructObjVal(a, "stdout")
	if !pyx.PtQTruthy(stdout) {
		stdout = "{}"
	}
	s, ok := stdout.(string)
	if !ok {
		return // json.loads(non-str): TypeError
	}
	v, err := pyx.JsonLoads(s)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_trends_hook_stdout_unsure")
	}
	if err != nil {
		return
	}
	output, ok := v.(pyx.JsonObj)
	if !ok {
		return // AttributeError
	}
	hso := settings.SsStructObjVal(output, "hookSpecificOutput")
	if !pyx.PtQTruthy(hso) {
		hso = pyx.JsonObj{}
	}
	hd, ok := hso.(pyx.JsonObj)
	if !ok {
		return // AttributeError
	}
	if ctx, ok := settings.SsStructObjVal(hd, "additionalContext").(string); ok && ctx != "" {
		*out = append(*out, dbTrendsHookOutput{settings.SsStructObjVal(a, "hookEvent"), ctx})
	}
}

// dbTrendsFirstCall is evidence_parallel.first_call(path): (observation, failed).
func dbTrendsFirstCall(commands func() map[string]bool, path string) (*dbTrendsObservation, bool) {
	var obs *dbTrendsObservation
	cls := dbTrendsTry(func() { obs = dbTrendsObserve(commands, dbTrendsTranscript(path)) })
	if cls != "" {
		if dbTrendsIsA(cls, "OSError", "ValueError", "TypeError") {
			return nil, true
		}
		dbTrendsThrow(cls)
	}
	return obs, false
}

// dbTrendsMedianRound is round(statistics.median(values)) for ints.
func dbTrendsMedianRound(values []int64) int64 {
	v := append([]int64(nil), values...)
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return pyx.Round0(pyx.DivN(pyx.AddN(pyx.I(v[n/2-1]), pyx.I(v[n/2])), pyx.I(2)))
}

// dbTrendsQuantile is first_call_context._quantile(values, fraction).
func dbTrendsQuantile(values []int64, fraction float64) int64 {
	v := append([]int64(nil), values...)
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	index := float64(float64(len(v)-1) * fraction)
	lo := int(index)
	hi := min(lo+1, len(v)-1)
	diff := pyx.SubN(pyx.I(v[hi]), pyx.I(v[lo])).Float()
	return pyx.Round0(pyx.Fl(float64(float64(v[lo]) + float64(diff*float64(index-float64(lo))))))
}

// dbTrendsSummarize is first_call_context.summarize(observations).
func dbTrendsSummarize(obs []*dbTrendsObservation) []any {
	groups := map[string][]*dbTrendsObservation{}
	var months []string
	for _, o := range obs {
		if _, ok := groups[o.month]; !ok {
			months = append(months, o.month)
		}
		groups[o.month] = append(groups[o.month], o)
	}
	sort.Strings(months)
	result := []any{}
	for _, month := range months {
		rows := groups[month]
		totals := make([]int64, len(rows))
		names := map[string]bool{}
		for i, r := range rows {
			totals[i] = r.total
			for _, kv := range r.components {
				names[kv.K] = true
			}
		}
		sorted := make([]string, 0, len(names))
		for n := range names {
			sorted = append(sorted, n)
		}
		sort.Strings(sorted)
		components := pyx.JsonObj{}
		for _, name := range sorted {
			var found []int64
			for _, r := range rows {
				if v, ok := pyx.JsonObjGet(r.components, name); ok {
					found = append(found, v.(int64))
				}
			}
			components = append(components, pyx.JsonKV{K: name, V: pyx.JsonObj{{K: "median", V: dbTrendsMedianRound(found)}, {K: "observed", V: int64(len(found))}}})
		}
		result = append(result, pyx.JsonObj{
			{K: "month", V: month}, {K: "n", V: int64(len(rows))}, {K: "median", V: dbTrendsMedianRound(totals)},
			{K: "p25", V: dbTrendsQuantile(totals, .25)}, {K: "p75", V: dbTrendsQuantile(totals, .75)},
			{K: "components", V: components},
		})
	}
	return result
}

// dbTrendsFirstCallContext is first_call_context.collect(TRENDS_DB, SNAPSHOT_DIR).
func dbTrendsFirstCallContext(c *dbcore.DbCtx) pyx.JsonObj {
	empty := func(missing int64) pyx.JsonObj {
		return pyx.JsonObj{{K: "months", V: []any{}}, {K: "trim_dates", V: []any{}}, {K: "missing", V: missing}}
	}
	if !settings.SsStructIsFile(c.TrendsDB) {
		return empty(0)
	}
	var missing int64
	var out pyx.JsonObj
	cls := dbTrendsTry(func() {
		db, err := c.DB()
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		rows := dbTrendsQ(db, "SELECT DISTINCT jsonl_path FROM session_log WHERE jsonl_path IS NOT NULL AND COALESCE(is_sidechain,0)=0")
		seen := map[string]bool{}
		var files []string
		for _, r := range rows {
			name, ok := r[0].(string)
			if !ok {
				if _, blob := r[0].([]byte); blob {
					pyx.PtQFail("db_trends_jsonl_path_blob")
				}
				dbTrendsThrow("TypeError") // Path(number)
			}
			p := dbTrendsPathStr(name)
			key := settings.SsStructLower(p)
			if seen[key] {
				continue
			}
			seen[key] = true
			if strings.ContainsRune(p, 0) {
				missing++ // ValueError: embedded null character
				continue
			}
			if _, err := os.Stat(p); err != nil {
				missing++
				continue
			}
			files = append(files, p)
		}
		commands := dbTrendsLazyCommands(c)
		var observations []*dbTrendsObservation
		for _, p := range files {
			item, failed := dbTrendsFirstCall(commands, p)
			if failed {
				missing++
			}
			if item != nil {
				observations = append(observations, item)
			}
		}
		dates := map[string]bool{}
		for _, t := range dbTrendsLoadTrims(settings.SsStructReadJSONL(filepath.Join(c.SnapshotDir, "structural_trims.jsonl"))) {
			ts := settings.SsStructObjVal(t.row, "ts")
			if pyx.PtQTruthy(ts) && t.tokens > 0 {
				dates[pyx.RuneHead(pyx.PtQStr(ts), 10)] = true
			}
		}
		sorted := make([]string, 0, len(dates))
		for d := range dates {
			sorted = append(sorted, d)
		}
		sort.Strings(sorted)
		trimDates := make([]any, len(sorted))
		for i, d := range sorted {
			trimDates[i] = d
		}
		out = pyx.JsonObj{{K: "months", V: dbTrendsSummarize(observations)}, {K: "trim_dates", V: trimDates}, {K: "missing", V: missing}}
	})
	if cls != "" {
		if dbTrendsIsA(cls, "sqlite3.Error", "OSError", "ValueError", "TypeError") {
			return empty(missing)
		}
		dbTrendsThrow(cls)
	}
	return out
}

// ---- structural_ledger.load_trims -------------------------------------------------------------

// dbTrendsTrim is one load_trims_from entry: the record plus its resolved state.
type dbTrendsTrim struct {
	row         pyx.JsonObj
	tsEpoch     float64
	closed      bool
	closedEpoch float64
	tokens      int64
}

// dbTrendsLoadTrims is structural_ledger.load_trims_from(rows) (load_trims(data_dir) when rows
// is _read_jsonl(data_dir/structural_trims.jsonl)).
func dbTrendsLoadTrims(rows []any) []dbTrendsTrim {
	voided := map[string]bool{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") == "void" {
			if b := settings.SsStructGet(r, "batch"); pyx.PtQTruthy(b) {
				voided[settings.SsStructKey(b)] = true
			}
		}
	}
	closes := map[string]float64{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") != "close" {
			continue
		}
		tid := settings.SsStructGet(r, "trim_id")
		if !pyx.PtQTruthy(tid) {
			continue
		}
		e, has, _ := settings.SsStructuralToEpoch(settings.SsStructGet(r, "ts"))
		if !has {
			continue
		}
		k := settings.SsStructKey(tid)
		if prev, ok := closes[k]; !ok || e < prev {
			closes[k] = e
		}
	}
	var out []dbTrendsTrim
	seen := map[string]bool{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") != "trim" {
			continue
		}
		idk := settings.SsStructKey(settings.SsStructGet(r, "id"))
		if seen[idk] {
			continue
		}
		seen[idk] = true
		if b := settings.SsStructGet(r, "batch"); pyx.PtQTruthy(b) && voided[settings.SsStructKey(b)] {
			continue
		}
		row := r.(pyx.JsonObj)
		e, has, _ := settings.SsStructuralToEpoch(settings.SsStructObjVal(row, "ts"))
		if !has {
			continue
		}
		t := dbTrendsTrim{row: row, tsEpoch: e}
		if ce, ok := closes[settings.SsStructKey(settings.SsStructItem(row, "id"))]; ok {
			t.closed, t.closedEpoch = true, ce
		}
		t.tokens = settings.SsStructInt(settings.SsStructItem(row, "tokens_before")) - settings.SsStructInt(settings.SsStructItem(row, "tokens_after"))
		out = append(out, t)
	}
	return out
}
