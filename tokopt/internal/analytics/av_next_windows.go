//go:build windows

package analytics

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

const AvNextPlanName = "next_apply_plan.json"

// AvNextRead is next_actions._read(path): a dict, or {} on any read or parse error.
func AvNextRead(path string) pyx.JsonObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return pyx.JsonObj{}
	}
	v, err := pyx.JsonLoads(SsPyText(data))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("next file JSON this port does not judge")
	}
	if o, ok := v.(pyx.JsonObj); err == nil && ok {
		return o
	}
	return pyx.JsonObj{}
}

// AvNextWrite is next_actions._write(path, value): mkstemp beside it, json.dump, os.replace.
func AvNextWrite(path string, value pyx.JsonObj) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	return platform.WriteStringAtomic(path, pyx.JsonDumps(value, true, false), 0o600)
}

// AvNumber is next_actions._number(value): a finite float, or ok=false for None.
func AvNumber(v any) (float64, bool) {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// avISOAware is datetime.isoformat() of an aware value.
func avISOAware(t time.Time) string {
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + pyx.LeftPad6(us)
	}
	_, off := t.Zone()
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	return s + sign + avPad2(off/3600) + ":" + avPad2(off%3600/60)
}

func avPad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// AvNextCachedPlan is _cached_plan(path, now): (plan, stamp.isoformat()) or (nil, nil).
func AvNextCachedPlan(x *AvCtx, path string, now time.Time) (pyx.JsonObj, any) {
	cached := AvNextRead(path)
	v, has := pyx.JsonObjGet(cached, "computed_at")
	s, isStr := v.(string)
	if !has || !isStr {
		return nil, nil // KeyError / TypeError
	}
	var stamp time.Time
	switch {
	case AvISOAwareRe().MatchString(s):
		t, ok := AvParseAware(s)
		if !ok {
			pyx.PtQFail("plan stamp this port does not judge")
		}
		stamp = t
	case AvISONaiveRe().MatchString(s):
		return nil, nil // aware now minus a naive stamp: TypeError
	default:
		if _, st := quality.IsoEpoch(x.C.Env, s, false); st == quality.PtQISOInvalid {
			return nil, nil
		}
		pyx.PtQFail("plan stamp this port does not judge")
	}
	age := now.UnixMicro() - stamp.UnixMicro()
	if !(0 <= age && age < 3600*1_000_000) {
		return nil, nil
	}
	pv, has := pyx.JsonObjGet(cached, "plan")
	plan, isObj := pv.(pyx.JsonObj)
	if !has || !isObj {
		return nil, nil
	}
	// A plan without its item list is an older record: its total cannot be split by overlap.
	if _, isList := pyx.PtQGet(plan, "items", nil).([]any); !isList {
		return nil, nil
	}
	return plan, avISOAware(stamp)
}

type AvNextCand struct{ Id, Label, Value, Bound, Basis, How any }

type AvNextReportT struct {
	AsOf         any
	Cands        []AvNextCand
	Overlap      []any
	HasPlanItems bool
	Items        []pyx.JsonObj // the safe plan's items, for the itemized list
}

// AvNextPlanItems is the plan's item list without the items a malformed kind
// would break; the rest of the plan still shows.
func AvNextPlanItems(v any) []pyx.JsonObj {
	list, _ := v.([]any)
	var items []pyx.JsonObj
	for _, e := range list {
		it, ok := e.(pyx.JsonObj)
		if !ok {
			continue
		}
		if kind := pyx.PtQGet(it, "kind", nil); kind != nil {
			if _, isStr := kind.(string); !isStr {
				continue
			}
		}
		items = append(items, it)
	}
	return items
}

func AvDictOr(v any) pyx.JsonObj {
	if o, ok := v.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}

// AvNextBuildReport is _report(summary, as_of, plan, pool).
func AvNextBuildReport(summary pyx.JsonObj, asOf any, plan pyx.JsonObj, poolV any) AvNextReportT {
	if plan == nil {
		plan = pyx.JsonObj{}
	}
	items := AvNextPlanItems(pyx.PtQGet(plan, "items", nil))
	kinds := map[string]bool{}
	for _, it := range items {
		kind, _ := pyx.PtQGet(it, "kind", nil).(string)
		if kind == "" {
			kind = strings.SplitN(pyx.PtQStr(pyx.PtQGet(it, "id", "")), ":", 2)[0]
		}
		kinds[kind] = true
	}
	pool := AvDictOr(poolV)
	listing := pyx.JsonObj{}
	if l := pyx.PtQGet(summary, "skill_listing_budget", nil); pyx.PtQTruthy(l) {
		listing = AvDictOr(l)
	}
	part := func(key string) pyx.JsonObj { return AvDictOr(pyx.PtQGet(summary, key, nil)) }
	count := len(items)
	noun := "changes"
	if count == 1 {
		noun = "change"
	}
	var listingCost any
	if pyx.PtQTruthy(pyx.PtQGet(listing, "available", nil)) {
		listingCost = pyx.PtQGet(listing, "cost_usd", nil)
	}
	coldValue, has := pyx.JsonObjGet(pool, "cost_saved_usd")
	if !has {
		coldValue = pyx.PtQGet(pool, "cost_usd", nil)
	}
	cands := []AvNextCand{
		{"apply_safe", "Apply safe savings (" + strconv.Itoa(count) + " " + noun + ", one approval)", pyx.PtQGet(plan, "total_net_usd_month", nil), "firm",
			"Based on your last 30 days, after each change’s own costs.", "Run /token-optimizer:apply-safe."},
		{"skill_list", "Trim the skill list", listingCost, "firm", "Based on skill list growth and your calls in the last 30 days.",
			"Review the skill list in the dashboard and choose what to archive."},
		{"cold_fresh", "Start fresh on cold big sessions", coldValue, "upper", "Based on cold sessions in your last 30 days.",
			"Start fresh when you return after an hour: /clear, then your message"},
		{"writes", "Use targeted edits", pyx.PtQGet(part("output_waste"), "cost_saved_usd", nil), "upper",
			"Based on full-file writes in your last 30 days.", "Use targeted edits instead of rewriting whole files."},
		{"stale_reads", "Avoid stale re-reads", pyx.PtQGet(part("stale_reads_reclaimable"), "cost_usd", nil), "upper",
			"Based on stale re-reads in your last 30 days.", "Avoid re-reading unchanged files or use .contextignore."},
		{"routing", "Review model routing", pyx.PtQGet(part("model_routing"), "potential_cost_usd", nil), "upper",
			"Based on your model usage in the last 30 days.", "Open the routing section of the dashboard."},
	}
	var overlap []any
	if kinds["cold_guard"] || kinds["keepwarm_auto"] {
		overlap = append(overlap, "cold_fresh")
	}
	if kinds["unused_skill"] || kinds["duplicate_skill"] {
		overlap = append(overlap, "skill_list")
	}
	return AvNextReportT{AsOf: asOf, Cands: cands, Overlap: overlap, HasPlanItems: count > 0, Items: items}
}

// AvNextResult is _result(facade, report, show_all).
func AvNextResult(x *AvCtx, report AvNextReportT, showAll bool) pyx.JsonObj {
	var counted any
	AvCatch(func() { counted = DbSvCloseHeadline(x.Db, true) })
	declined := AvNextRead(filepath.Join(x.C.Snap, "next_declined.json"))
	_, disabled := SsReadMarker(x.C.Snap, "routing_removed_at")
	disabled = disabled || SsRoutingEnvDisabled()
	type action struct {
		o     pyx.JsonObj
		firm  bool
		value float64
	}
	var actions []action
	hidden := []any{}
	for _, c := range report.Cands {
		number, isNum := AvNumber(c.Value)
		unpricedPlan := ledger.SsPyEq(c.Id, "apply_safe") && report.HasPlanItems
		var inDeclined bool
		switch id := c.Id.(type) {
		case string:
			_, inDeclined = pyx.JsonObjGet(declined, id)
		case []any, pyx.JsonObj:
			pyx.PtQFail("next candidate id that is not hashable")
		}
		inOverlap := false
		for _, o := range report.Overlap {
			if ledger.SsPyEq(c.Id, o) {
				inOverlap = true
			}
		}
		reason := ""
		switch {
		case ledger.SsPyEq(c.Id, "routing") && disabled:
			reason = "routing-off"
		case inDeclined:
			reason = "declined"
		case inOverlap:
			reason = "overlap"
		case (!isNum || number <= 0) && !unpricedPlan:
			reason = "not-positive"
		}
		if reason != "" {
			hidden = append(hidden, pyx.JsonObj{{K: "id", V: c.Id}, {K: "why", V: reason}})
			continue
		}
		var net any
		value := 0.0
		if isNum && number > 0 {
			net, value = number, number
		}
		actions = append(actions, action{
			o:    pyx.JsonObj{{K: "id", V: c.Id}, {K: "label", V: c.Label}, {K: "net_usd_month", V: net}, {K: "bound", V: c.Bound}, {K: "basis", V: c.Basis}, {K: "how", V: c.How}},
			firm: ledger.SsPyEq(c.Bound, "firm"), value: value,
		})
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].firm != actions[j].firm {
			return actions[i].firm
		}
		return -actions[i].value < -actions[j].value
	})
	if !showAll && len(actions) > 5 {
		actions = actions[:5]
	}
	shown := []any{}
	for _, a := range actions {
		shown = append(shown, a.o)
	}
	return pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "as_of", V: report.AsOf}, {K: "counted", V: counted}, {K: "actions", V: shown}, {K: "hidden", V: hidden}}
}
