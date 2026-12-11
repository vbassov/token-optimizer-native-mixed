//go:build windows

package analytics

// db_sv_struct_setup_windows.go: the setup observations structural_report.compute prices
// next to the trim ledger.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	setup_budget_monitor.evaluate (and its _epoch)        dbSvStructBudgetEvaluate
//	setup_connector_ledger.measured_values's action loop   dbSvStructConnectorActions
//	setup_attachment_counter.measure / _update / read_transcript / _epoch
//	                                                      dbSvStructMeasure, dbSvStructAttState,
//	                                                      dbSvStructReadTranscript, dbSvStructAttEpoch
//	structural_value._price                               (inline in dbSvStructMeasure)
//	setup_step.measured_epochs                            dbSvStructStepped
//	structural_report._step_value                         dbSvStructStepValue

import (
	"bufio"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- setup_attachment_counter ---------------------------------------------------------------

// dbSvStructAttEpoch is setup_attachment_counter._epoch(value) for a JSON or column value:
// ok=false is None.
func dbSvStructAttEpoch(v any) (float64, bool) {
	switch x := v.(type) {
	case nil, bool, pyx.JsonObj, []any:
		return 0, false // str(v) is no ISO date: ValueError -> None
	case string:
		e, has, _ := settings.SsStructuralToEpoch(x)
		return e, has
	}
	pyx.PtQFail("db_sv_struct_att_epoch_type") // str(number) may parse as a compact ISO date
	return 0, false
}

// dbSvStructAttFields is setup_attachment_counter._FIELDS.
var dbSvStructAttFields = map[string]string{"deferred_tools_delta": "addedLines", "mcp_instructions_delta": "addedBlocks"}

// dbSvStructAttState is the state dict _update fills: "listing" for the skill listing, a name ->
// content map for a connector component, and the "_removed" set.
type dbSvStructAttState struct {
	listing    string
	hasListing bool
	names      map[string]string
	removed    map[string]bool
}

func newDbSvStructAttState() *dbSvStructAttState {
	return &dbSvStructAttState{names: map[string]string{}}
}

func (s *dbSvStructAttState) clear() {
	s.listing, s.hasListing, s.names, s.removed = "", false, map[string]string{}, nil
}

// copyNoRemoved is dict(state) followed by state.pop("_removed", None).
func (s *dbSvStructAttState) copyNoRemoved() *dbSvStructAttState {
	out := &dbSvStructAttState{listing: s.listing, hasListing: s.hasListing, names: map[string]string{}}
	for k, v := range s.names {
		out.names[k] = v
	}
	return out
}

func (s *dbSvStructAttState) markRemoved(name string) {
	if s.removed == nil {
		s.removed = map[string]bool{}
	}
	s.removed[name] = true
}

// dbSvStructAttName is a name the state dict holds; "_removed" would collide with the set key.
func dbSvStructAttName(v any) (string, bool) {
	s, ok := v.(string)
	if ok && s == "_removed" {
		pyx.PtQFail("db_sv_struct_att_name_removed_key")
	}
	return s, ok
}

// update is _update(state, attachment, component).
func (s *dbSvStructAttState) update(att pyx.JsonObj, component string) bool {
	if settings.SsStructObjVal(att, "type") != component {
		return false
	}
	if component == "skill_listing" {
		text, ok := settings.SsStructObjVal(att, "content").(string)
		if !ok {
			return false
		}
		s.listing, s.hasListing = text, true
		return true
	}
	get := func(k string) any {
		if v, has := pyx.JsonObjGet(att, k); has {
			return v
		}
		return []any{}
	}
	names, ok1 := get("addedNames").([]any)
	contents, ok2 := get(dbSvStructAttFields[component]).([]any)
	removed, ok3 := get("removedNames").([]any)
	if !ok1 || !ok2 || len(names) != len(contents) || !ok3 {
		return false
	}
	for i, n := range names {
		name, isStr := dbSvStructAttName(n)
		content, isText := contents[i].(string)
		if isStr && isText {
			s.names[name] = content
		}
	}
	for _, n := range removed {
		if name, isStr := dbSvStructAttName(n); isStr {
			delete(s.names, name)
			s.markRemoved(name)
		}
	}
	for _, n := range names {
		if name, isStr := dbSvStructAttName(n); isStr {
			if s.removed == nil {
				s.removed = map[string]bool{}
			}
			delete(s.removed, name)
		}
	}
	return true
}

// dbSvStructAttPart is the result dict of measure (and the per-action subtotal).
type dbSvStructAttPart struct {
	calls, readTokens, writeTokens, unpriced int64
	usd, readUSD, w1hUSD, w5mUSD             float64
}

func (p *dbSvStructAttPart) add(o dbSvStructAttPart, withUnpriced bool) {
	p.calls += o.calls
	p.readTokens += o.readTokens
	p.writeTokens += o.writeTokens
	p.usd += o.usd
	p.readUSD += o.readUSD
	p.w1hUSD += o.w1hUSD
	p.w5mUSD += o.w5mUSD
	if withUnpriced {
		p.unpriced += o.unpriced
	}
}

// dbSvStructAttDict is v as a dict for `v or {}` followed by isinstance(v, dict).
func dbSvStructAttDict(v any) (pyx.JsonObj, bool) {
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}, true
	}
	o, ok := v.(pyx.JsonObj)
	return o, ok
}

// dbSvStructMeasure is setup_attachment_counter.measure(before_rows, after_rows, change_ts,
// component, estimate_tokens, card_fn, targets, seen_requests, window_start, window_end,
// confirmed_disconnect) with both window bounds given as epochs. after streams the after rows
// and reports false for an OSError (open or read): measure then raises it, and its part is lost.
func dbSvStructMeasure(before []pyx.JsonObj, after func(func(pyx.JsonObj)) bool, changeTS any, component any,
	cards *dbSvStructCards, targets []string, seen map[string]bool, start, end float64,
	confirmed bool) (dbSvStructAttPart, bool) {
	var res dbSvStructAttPart
	change, ok := dbSvStructAttEpoch(changeTS)
	comp, isStr := component.(string)
	_, isConnector := dbSvStructAttFields[comp]
	if !ok || !isStr || (comp != "skill_listing" && !isConnector) {
		return res, true
	}
	targetSet := map[string]bool{}
	for _, t := range targets {
		if t == "_removed" {
			pyx.PtQFail("db_sv_struct_att_name_removed_key") // `k in baseline` would see the set key
		}
		targetSet[t] = true
	}
	if comp != "skill_listing" && len(targetSet) == 0 {
		return res, true
	}
	baseline := newDbSvStructAttState()
	for _, row := range before {
		ts, has := dbSvStructAttEpoch(settings.SsStructObjVal(row, "timestamp"))
		typ := settings.SsStructObjVal(row, "type")
		if has && ts < change && typ == "system" && settings.SsStructObjVal(row, "subtype") == "compact_boundary" {
			baseline.clear()
		} else if has && ts < change && typ == "attachment" {
			att, isDict := dbSvStructAttDict(settings.SsStructObjVal(row, "attachment"))
			if isDict && settings.SsStructObjVal(att, "type") == comp && !baseline.update(att, comp) {
				baseline.clear()
			}
		}
	}
	if comp == "skill_listing" && !baseline.hasListing {
		return res, true
	}
	if comp != "skill_listing" {
		anyTarget := false
		for t := range targetSet {
			if _, in := baseline.names[t]; in {
				anyTarget = true
			}
		}
		if !anyTarget {
			return res, true
		}
	}
	state := baseline.copyNoRemoved()
	observed, seenAssistant, seenComponent := false, false, false
	readOK := after(func(row pyx.JsonObj) {
		ts, has := dbSvStructAttEpoch(settings.SsStructObjVal(row, "timestamp"))
		typ := settings.SsStructObjVal(row, "type")
		if typ == "system" && settings.SsStructObjVal(row, "subtype") == "compact_boundary" {
			observed, seenAssistant, seenComponent = false, false, false
			return
		}
		if !has || ts < change {
			if typ == "assistant" {
				seenAssistant = true
			}
			att, isDict := dbSvStructAttDict(settings.SsStructObjVal(row, "attachment"))
			if typ == "attachment" && isDict && settings.SsStructObjVal(att, "type") == comp {
				seenComponent = true
			}
			return
		}
		if typ == "attachment" {
			att, isDict := dbSvStructAttDict(settings.SsStructObjVal(row, "attachment"))
			if isDict && settings.SsStructObjVal(att, "type") == comp {
				initial := confirmed && comp != "skill_listing" && !seenAssistant && !seenComponent
				seenComponent = true
				observed = state.update(att, comp)
				if observed && initial {
					added := map[string]bool{}
					if list, _ := settings.SsStructObjVal(att, "addedNames").([]any); list != nil {
						for _, n := range list {
							switch x := n.(type) {
							case pyx.JsonObj, []any:
								pyx.PtQFail("db_sv_struct_att_unhashable_name") // set.difference: TypeError
							case string:
								added[x] = true
							}
						}
					}
					for t := range targetSet {
						if !added[t] {
							delete(state.names, t)
							state.markRemoved(t)
						}
					}
				}
			}
			return
		}
		if typ == "assistant" {
			seenAssistant = true
		}
		if typ != "assistant" || !observed || ts < start || ts >= end {
			return
		}
		message, isDict := dbSvStructAttDict(settings.SsStructObjVal(row, "message"))
		if !isDict {
			return
		}
		requestID := settings.SsStructObjVal(row, "requestId")
		if !pyx.PtQTruthy(requestID) {
			return
		}
		key := settings.SsStructKey(requestID) // `in seen`: an unhashable id raises TypeError
		usage, usageDict := dbSvStructAttDict(settings.SsStructObjVal(message, "usage"))
		if seen[key] || !usageDict || len(usage) == 0 {
			return
		}
		seen[key] = true
		var delta int64
		if comp == "skill_listing" {
			delta = max(0, pyx.PtEstimateTokens(baseline.listing)-pyx.PtEstimateTokens(state.listing))
		} else {
			for t := range targetSet {
				if state.removed[t] {
					if content, in := baseline.names[t]; in {
						delta += pyx.PtEstimateTokens(content)
					}
				}
			}
		}
		if delta <= 0 {
			return
		}
		cr, ok1 := dbcore.DbPricingIntOrSkip(settings.SsStructObjVal(usage, "cache_read_input_tokens"))
		cc, ok2 := dbcore.DbPricingIntOrSkip(settings.SsStructObjVal(usage, "cache_creation_input_tokens"))
		creation, ok3 := dbSvStructAttDict(settings.SsStructObjVal(usage, "cache_creation"))
		var oneHour, fiveMin, inp int64
		ok4, ok5, ok6 := false, false, false
		if ok3 {
			oneHour, ok4 = dbcore.DbPricingIntOrSkip(settings.SsStructObjVal(creation, "ephemeral_1h_input_tokens"))
			fiveMin, ok5 = dbcore.DbPricingIntOrSkip(settings.SsStructObjVal(creation, "ephemeral_5m_input_tokens"))
			inp, ok6 = dbcore.DbPricingIntOrSkip(settings.SsStructObjVal(usage, "input_tokens"))
		}
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
			res.unpriced++ // TypeError / ValueError
			return
		}
		prompt := pyx.AddN(pyx.AddN(pyx.I(cr), pyx.I(cc)), pyx.I(inp)).I
		if min(cr, cc, oneHour, fiveMin, prompt) < 0 {
			res.unpriced++ // ValueError("negative usage")
			return
		}
		card := cards.card(settings.SsStructObjVal(message, "model"), prompt)
		if card == nil {
			res.unpriced++
			return
		}
		// _price(card, delta, ...): (delta, 0, delta * cache_read / 1e6, 0.0, 0.0)
		ur := float64(float64(delta)*card["cache_read"]) / 1e6
		res.calls++
		res.readTokens += delta
		res.usd += ur
		res.readUSD += ur
		res.w1hUSD += 0.0
		res.w5mUSD += 0.0
	})
	return res, readOK
}

// dbSvStructReadTranscript streams read_transcript(path): the dict rows of the transcript read
// as text (UTF-8, errors="replace", universal newlines). A line that holds none of the type
// names of interest (and no escape) is skipped unparsed: its row could not matter. false is an
// OSError (open or read; the rows before a read error were already yielded).
func dbSvStructReadTranscript(path any, types []string, yield func(pyx.JsonObj)) bool {
	p, ok := path.(string)
	if !ok {
		pyx.PtQFail("db_sv_struct_transcript_path_not_str")
	}
	if strings.ContainsRune(p, 0) {
		pyx.PtQFail("db_sv_struct_transcript_path_nul") // open(): ValueError, not OSError
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return false
		}
		if len(raw) > 0 {
			text, _ := settings.SsStructDecode(raw)
			for _, line := range strings.Split(text, "\r") {
				relevant := strings.Contains(line, `\u`)
				for _, t := range types {
					if !relevant && strings.Contains(line, `"`+t+`"`) {
						relevant = true
					}
				}
				if !relevant || strings.HasPrefix(line, string(rune(0xFEFF))) {
					continue // json.loads rejects a leading BOM
				}
				v, jerr := pyx.JsonLoads(line)
				if jerr == pyx.ErrPyJSONUnsure {
					pyx.PtQFail("db_sv_struct_transcript_json_unsure")
				}
				if jerr != nil {
					continue
				}
				if row, ok := v.(pyx.JsonObj); ok {
					yield(row)
				}
			}
		}
		if err == io.EOF {
			return true
		}
	}
}

// dbSvStructBeforeRows is the baseline transcript as measure reads it: its attachment and
// system rows (the only ones the baseline loop looks at). ok=false: OSError.
func dbSvStructBeforeRows(path any) ([]pyx.JsonObj, bool) {
	var rows []pyx.JsonObj
	ok := dbSvStructReadTranscript(path, []string{"attachment", "system"}, func(r pyx.JsonObj) {
		if t := settings.SsStructObjVal(r, "type"); t == "attachment" || t == "system" {
			rows = append(rows, r)
		}
	})
	return rows, ok
}

// dbSvStructAfterRows is read_transcript(path) as measure's after loop consumes it.
func dbSvStructAfterRows(path any) func(func(pyx.JsonObj)) bool {
	return func(yield func(pyx.JsonObj)) bool {
		return dbSvStructReadTranscript(path, []string{"attachment", "system", "assistant"}, yield)
	}
}

// ---- setup_budget_monitor.evaluate ------------------------------------------------------------

// dbSvStructBudgetCand is one candidate dict of evaluate.
type dbSvStructBudgetCand struct {
	id, changedAt, oldBudget, newBudget any
	part                                dbSvStructAttPart
	missing                             int64
}

func (b *dbSvStructBudgetCand) obj() pyx.JsonObj {
	return pyx.JsonObj{{K: "id", V: b.id}, {K: "changed_at", V: b.changedAt}, {K: "old_budget", V: b.oldBudget}, {K: "new_budget", V: b.newBudget},
		{K: "calls", V: b.part.calls}, {K: "read_tokens", V: b.part.readTokens}, {K: "write_tokens", V: b.part.writeTokens},
		{K: "usd", V: b.part.usd}, {K: "read_usd", V: b.part.readUSD}, {K: "write_1h_usd", V: b.part.w1hUSD},
		{K: "write_5m_usd", V: b.part.w5mUSD}, {K: "unpriced_calls", V: b.part.unpriced}, {K: "missing_transcripts", V: b.missing}}
}

// dbSvStructJSONScalars is json.dumps(list, separators=(",", ":")) of a list of scalars.
func dbSvStructJSONScalars(vals ...any) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = pyx.JsonDumps(v, true, false)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// dbSvStructBudgetEvaluate is setup_budget_monitor.evaluate(conn, estimate_tokens, card_fn,
// window_start, window_end)["candidates"] (window bounds as epochs); none when the query raises.
func dbSvStructBudgetEvaluate(db *platform.SqlDB, cards *dbSvStructCards, start, end float64) []*dbSvStructBudgetCand {
	rows, err := db.Query("SELECT session_id,project,transcript_path,budget,observed_at FROM setup_budget_observations")
	if err != nil {
		return nil
	}
	type obs struct{ sid, path, budget, stamp any }
	type project struct {
		raw   any
		times map[float64][]obs
		order []float64
	}
	var projects []*project
	byKey := map[string]*project{}
	for _, r := range rows {
		for _, v := range r {
			if _, blob := v.([]byte); blob {
				pyx.PtQFail("db_sv_struct_blob_value")
			}
		}
		ts, ok := dbSvStructBudgetEpoch(r[4])
		if !ok {
			continue
		}
		switch r[3].(type) {
		case nil, int64:
		default:
			pyx.PtQFail("db_sv_struct_budget_type")
		}
		pk := settings.SsStructKey(r[1])
		p := byKey[pk]
		if p == nil {
			p = &project{raw: r[1], times: map[float64][]obs{}}
			byKey[pk] = p
			projects = append(projects, p)
		}
		if _, has := p.times[ts]; !has {
			p.order = append(p.order, ts)
		}
		p.times[ts] = append(p.times[ts], obs{r[0], r[2], r[3], r[4]})
	}
	single := func(group []obs) (any, bool) {
		first := settings.SsStructKey(group[0].budget)
		for _, o := range group[1:] {
			if settings.SsStructKey(o.budget) != first {
				return nil, false
			}
		}
		return group[0].budget, true
	}
	var candidates []*dbSvStructBudgetCand
	seen := map[string]bool{}
	for _, p := range projects {
		ordered := append([]float64(nil), p.order...)
		sort.Float64s(ordered)
		var previous *obs
		var active *dbSvStructBudgetCand
		var baseline []pyx.JsonObj
		haveBaseline := false
		var segmentEnd *float64
		for index, ts := range ordered {
			group := p.times[ts]
			budget, one := single(group)
			if !one {
				previous, active, baseline, haveBaseline = nil, nil, nil, false
				continue
			}
			cur := group[0]
			if previous != nil && settings.SsStructKey(previous.budget) != settings.SsStructKey(budget) {
				active, baseline, haveBaseline = nil, nil, false
				if previous.budget != nil && budget != nil && budget.(int64) < previous.budget.(int64) {
					segmentEnd = nil
					for _, future := range ordered[index+1:] {
						if b, oneF := single(p.times[future]); !oneF || settings.SsStructKey(b) != settings.SsStructKey(budget) {
							f := future
							segmentEnd = &f
							break
						}
					}
					baseline, haveBaseline = dbSvStructBeforeRows(previous.path)
					if !haveBaseline {
						baseline = nil
					}
					identity := dbSvStructJSONScalars(p.raw, cur.sid, cur.stamp, previous.budget, budget)
					active = &dbSvStructBudgetCand{id: PtSHA256Hex(identity), changedAt: cur.stamp,
						oldBudget: previous.budget, newBudget: budget}
					if !haveBaseline {
						active.missing = 1
					}
					candidates = append(candidates, active)
				}
			}
			if active != nil && haveBaseline {
				effEnd := end
				if segmentEnd != nil && *segmentEnd < end {
					effEnd = *segmentEnd // fromtimestamp(..., utc).isoformat() and back: the same epoch
				}
				for _, o := range group {
					part, ok := dbSvStructMeasure(baseline, dbSvStructAfterRows(o.path), active.changedAt, "skill_listing",
						cards, nil, seen, start, effEnd, false)
					if !ok {
						active.missing++
						continue
					}
					active.part.add(part, true)
				}
			}
			c := cur
			previous = &c
		}
	}
	return candidates
}

// ---- setup_connector_ledger.measured_values ---------------------------------------------------

// dbSvStructConnectorActions is the action loop of setup_connector_ledger.measured_values over
// the owner-confirmed rows (window bounds as epochs): the total dict.
func dbSvStructConnectorActions(db *platform.SqlDB, rows [][]any, cards *dbSvStructCards, start, end float64) pyx.JsonObj {
	var total dbSvStructAttPart
	var tokensSaved, missing int64
	actions := []any{}
	for _, r := range rows {
		for _, v := range r {
			if _, blob := v.([]byte); blob {
				pyx.PtQFail("db_sv_struct_blob_value")
			}
		}
		actionID, project, component, changedAt, beforePath, rawTargets := r[0], r[1], r[2], r[3], r[4], r[5]
		raw, ok := rawTargets.(string)
		if !ok {
			pyx.PtQFail("db_sv_struct_connector_targets_not_text") // json.loads(None / number): TypeError
		}
		parsed, jerr := pyx.JsonLoads(raw)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("db_sv_struct_connector_targets_json")
		}
		if jerr != nil {
			missing++ // ValueError
			continue
		}
		baseline, ok := dbSvStructBeforeRows(beforePath)
		if !ok {
			missing++ // OSError
			continue
		}
		changeEpoch, has := dbSvStructAttEpoch(changedAt)
		if !has {
			pyx.PtQFail("db_sv_struct_connector_changed_at") // fromtimestamp(None): TypeError
		}
		first := dbSvStructUTCDay(changeEpoch, -1)
		last := dbSvStructUTCDay(end, 1)
		sessions, err := db.Query("SELECT DISTINCT session_uuid,jsonl_path FROM session_log WHERE project=? "+
			"AND COALESCE(last_activity_day,date)>=? AND COALESCE(first_activity_day,date)<=?", project, first, last)
		if err != nil {
			missing++ // sqlite3.Error
			continue
		}
		var targets []string
		if len(sessions) > 0 {
			list, isList := parsed.([]any)
			if !isList {
				pyx.PtQFail("db_sv_struct_connector_targets_not_list") // set(str / dict) is not reproduced
			}
			for _, t := range list {
				s, isStr := t.(string)
				if !isStr {
					pyx.PtQFail("db_sv_struct_connector_target_not_str")
				}
				targets = append(targets, s)
			}
		}
		seen := map[string]bool{}
		var sub dbSvStructAttPart
		for _, s := range sessions {
			for _, v := range s {
				if _, blob := v.([]byte); blob {
					pyx.PtQFail("db_sv_struct_blob_value")
				}
			}
			if !pyx.PtQTruthy(s[0]) || !pyx.PtQTruthy(s[1]) {
				continue
			}
			part, ok := dbSvStructMeasure(baseline, dbSvStructAfterRows(s[1]), changedAt, component, cards, targets,
				seen, start, end, true)
			if !ok {
				missing++
				continue
			}
			sub.add(part, false)
		}
		total.calls += sub.calls
		tokensSaved += sub.readTokens + sub.writeTokens
		total.usd += sub.usd
		total.readUSD += sub.readUSD
		total.w1hUSD += sub.w1hUSD
		total.w5mUSD += sub.w5mUSD
		actions = append(actions, pyx.JsonObj{{K: "id", V: actionID}, {K: "component", V: component}, {K: "changed_at", V: changedAt},
			{K: "calls", V: sub.calls}, {K: "read_tokens", V: sub.readTokens}, {K: "write_tokens", V: sub.writeTokens},
			{K: "usd", V: sub.usd}, {K: "read_usd", V: sub.readUSD}, {K: "write_1h_usd", V: sub.w1hUSD}, {K: "write_5m_usd", V: sub.w5mUSD}})
	}
	return pyx.JsonObj{{K: "calls", V: total.calls}, {K: "tokens_saved", V: tokensSaved}, {K: "usd", V: total.usd}, {K: "read_usd", V: total.readUSD},
		{K: "write_1h_usd", V: total.w1hUSD}, {K: "write_5m_usd", V: total.w5mUSD}, {K: "overlap_suppressed", V: false},
		{K: "missing_transcripts", V: missing}, {K: "actions", V: actions}}
}

// dbSvStructUTCDay is (datetime.fromtimestamp(epoch, timezone.utc) + timedelta(days=days))
// .date().isoformat().
func dbSvStructUTCDay(epoch float64, days int) string {
	sec := int64(epoch)
	if float64(sec) > epoch {
		sec--
	}
	return time.Unix(sec, 0).UTC().Add(time.Duration(days) * 24 * time.Hour).Format("2006-01-02")
}

// ---- first-call steps ---------------------------------------------------------------------------

// dbSvStructStep is one value of setup_step.measured_epochs.
type dbSvStructStep struct {
	share      float64
	drop, size int64
	carried    []dbTrendsCarry
}

// dbSvStructStepped is setup_step.measured_epochs(TRENDS_DB, SNAPSHOT_DIR, CLAUDE_DIR,
// card_resolver()): {trim epoch: step} for each visible step.
func dbSvStructStepped(c *dbcore.DbCtx) map[float64]*dbSvStructStep {
	out := map[float64]*dbSvStructStep{}
	if !settings.SsStructExists(c.TrendsDB) {
		return out // stat OSError: {}
	}
	summary, carried := dbTrendsSetupStepsCarried(c)
	steps, _ := settings.SsStructObjVal(summary, "steps").([]any)
	for i, s := range steps {
		st, ok := s.(pyx.JsonObj)
		if !ok || settings.SsStructObjVal(st, "status") != "measured" || !pyx.PtQTruthy(settings.SsStructObjVal(st, "estimated_tokens")) {
			continue
		}
		drop, _ := settings.SsStructObjVal(st, "drop_tokens").(int64)
		size, _ := settings.SsStructObjVal(st, "estimated_tokens").(int64)
		epoch, _ := settings.SsStructObjVal(st, "trim_epoch").(float64)
		share := pyx.MinN(pyx.Fl(1.0), pyx.DivN(pyx.I(drop), pyx.I(size))).Float()
		var cs []dbTrendsCarry
		if i < len(carried) {
			cs = carried[i]
		}
		out[epoch] = &dbSvStructStep{share: share, drop: drop, size: size, carried: cs}
	}
	return out
}

// dbSvStructStepValue is structural_report._step_value(t, r, p, start, end).
func dbSvStructStepValue(c *dbcore.DbCtx, t pyx.JsonObj, st *dbSvStructStep, r, p pyx.JsonObj, start, end string) (pyx.JsonObj, pyx.JsonObj) {
	perCall := pyx.DivN(pyx.MulN(pyx.I(st.drop), pyx.I(settings.SsStructInt(settings.SsStructItem(t, "tokens")))), pyx.I(st.size)).F
	lo := dbSvStructMidnight(c, start)
	endDay, err := time.ParseInLocation("2006-01-02", end, c.Loc)
	if err != nil {
		pyx.PtQFail("db_sv_struct_day_format")
	}
	hi := float64(time.Date(endDay.Year(), endDay.Month(), endDay.Day()+1, 0, 0, 0, 0, c.Loc).Unix())
	var priced []pyx.Num
	var requests int64
	for _, cr := range st.carried {
		if !(lo <= cr.ts && cr.ts < hi) {
			continue
		}
		requests += cr.n
		if cr.priced {
			priced = append(priced, pyx.Fl(float64(float64(perCall*float64(cr.n))*cr.rate)))
		}
	}
	usd := pyx.SumN(priced...).Value()
	toks := pyx.TruncInt(float64(perCall * float64(requests)))
	r2 := make(pyx.JsonObj, 0, len(r))
	for _, kv := range r {
		switch kv.V.(type) {
		case int64, bool:
			r2 = append(r2, pyx.JsonKV{K: kv.K, V: int64(0)})
		default:
			r2 = append(r2, pyx.JsonKV{K: kv.K, V: 0.0})
		}
	}
	r2 = quality.JsonObjSet(r2, "requests", requests)
	r2 = quality.JsonObjSet(r2, "read_tokens", toks)
	r2 = quality.JsonObjSet(r2, "usd", usd)
	r2 = quality.JsonObjSet(r2, "read_usd", usd)
	p2 := make(pyx.JsonObj, 0, len(p))
	for _, kv := range p {
		v := kv.V
		if kv.K != "requests" {
			switch x := v.(type) {
			case float64:
				v = float64(x * st.share)
			case int64:
				v = pyx.TruncInt(float64(float64(x) * st.share))
			default:
				pyx.PtQFail("db_sv_struct_step_value_type")
			}
		}
		p2 = append(p2, pyx.JsonKV{K: kv.K, V: v})
	}
	return r2, p2
}
