//go:build windows

package main

// av_next_windows.go: `tokopt next [--json] [--all]` and `tokopt next decline|restore
// ID` (next_actions.main / _foreground_result / _cached_summary / _cached_plan /
// _report / _result / _start_refresh), and the background worker the foreground
// starts, `tokopt next --refresh-cache` (_refresh_worker / _refresh).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	avNextReport          = "next_report.json"
	avNextLock            = "next_refresh.lock"
	avNextPidMarker       = "next_refresh_pid.json"
	avNextHandoffSeconds  = 30
	avNextPlanName        = "next_apply_plan.json"
	avNextMaxSummaryBytes = 4 * 1024 * 1024
	avNextMtimeSkew       = 1.0
)

var avNextIDs = []string{"apply_safe", "cold_fresh", "skill_list", "writes", "stale_reads", "routing"}

func runNext(args []string) int { return avRun(args, avNext) }

// ---- small Python pieces ---------------------------------------------------------------------

// avNextRead is next_actions._read(path): a dict, or {} on any read or parse error.
func avNextRead(path string) pyx.JsonObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return pyx.JsonObj{}
	}
	v, err := pyx.JsonLoads(ssPyText(data))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("next file JSON this port does not judge")
	}
	if o, ok := v.(pyx.JsonObj); err == nil && ok {
		return o
	}
	return pyx.JsonObj{}
}

// avNextWrite is next_actions._write(path, value): mkstemp beside it, json.dump, os.replace.
func avNextWrite(path string, value pyx.JsonObj) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	return platform.WriteStringAtomic(path, pyx.JsonDumps(value, true, false), 0o600)
}

// avOSErrClass is type(err).__name__ for an OSError as far as this port tells them apart.
func avOSErrClass(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "FileNotFoundError"
	case errors.Is(err, fs.ErrPermission):
		return "PermissionError"
	case errors.Is(err, fs.ErrExist):
		return "FileExistsError"
	}
	return "OSError"
}

// avNumber is next_actions._number(value): a finite float, or ok=false for None.
func avNumber(v any) (float64, bool) {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// avEqInt is `v == n` for a decoded JSON value.
func avEqInt(v any, n int64) bool {
	switch v.(type) {
	case bool, int, int64, float64, json.Number:
		f, st := pyx.FloatAny(v)
		return st == pyx.FloatOK && f == float64(n)
	}
	return false
}

// avPyTime is time.time().
func avPyTime() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// avStMtime is os.stat(path).st_mtime.
func avStMtime(st os.FileInfo) float64 {
	t := st.ModTime()
	return float64(t.Unix()) + float64(t.Nanosecond())*1e-9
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

// ---- cached summary / plan -----------------------------------------------------------------

// avNextCachedSummary is _cached_summary(facade): (summary, as_of or nil).
func avNextCachedSummary(x *avCtx) (pyx.JsonObj, any) {
	type fresh struct {
		stamp   float64
		summary pyx.JsonObj
	}
	var found []fresh
	now := avPyTime()
	if st, err := os.Stat(x.db.DashboardPath); err == nil {
		stamp := avStMtime(st)
		if st.Size() <= avNextMaxSummaryBytes && -avNextMtimeSkew <= now-stamp && now-stamp < 86400 {
			if data, err := os.ReadFile(x.db.DashboardPath); err == nil && utf8.Valid(data) {
				html := ssPyText(data)
				const marker = "window.__TOKEN_DATA__ = "
				if i := strings.Index(html, marker); i >= 0 {
					p := &pyx.JsonParser{S: []rune(html[i+len(marker):])}
					v, err := p.Value()
					if err == pyx.ErrPyJSONUnsure {
						pyx.PtQFail("dashboard data this port does not judge")
					}
					if d, ok := v.(pyx.JsonObj); err == nil && ok {
						if s, ok := pyx.PtQGet(d, "savings", nil).(pyx.JsonObj); ok && avEqInt(pyx.PtQGet(s, "period_days", nil), 30) {
							found = append(found, fresh{stamp, s})
						}
					}
				}
			}
		}
	}
	paths := []string{filepath.Join(x.c.Snap, "status-bar", "global.json")}
	for _, name := range []string{"dashboard.json", "dashboard_data.json", "savings_summary.json"} {
		paths = append(paths, filepath.Join(x.c.Snap, name))
	}
	for _, path := range paths {
		st, err := os.Stat(path)
		if err != nil || st.Size() > avNextMaxSummaryBytes {
			continue
		}
		data := avNextRead(path)
		stampV, has := pyx.JsonObjGet(data, "computed_at")
		skew := 0.0
		if !has {
			stampV, skew = avStMtime(st), avNextMtimeSkew
		}
		if s, ok := stampV.(string); ok {
			ep, state := quality.IsoEpoch(x.c.Env, strings.ReplaceAll(s, "Z", "+00:00"), false)
			switch state {
			case quality.PtQISOOK:
				stampV = ep
			case quality.PtQISOInvalid:
				continue
			default:
				pyx.PtQFail("summary stamp this port does not judge")
			}
		}
		stamp, state := pyx.FloatAny(stampV)
		if state != pyx.FloatOK {
			continue
		}
		age := now - stamp
		sv, has := pyx.JsonObjGet(data, "savings")
		if !has {
			sv = data
		}
		summary, isObj := sv.(pyx.JsonObj)
		if !(-skew <= age && age < 86400) || !isObj || !avEqInt(pyx.PtQGet(summary, "period_days", nil), 30) {
			continue
		}
		for _, k := range []string{"output_waste", "stale_reads_reclaimable", "model_routing"} {
			if _, in := pyx.JsonObjGet(summary, k); in {
				found = append(found, fresh{stamp, summary})
				break
			}
		}
	}
	if len(found) == 0 {
		return pyx.JsonObj{}, nil
	}
	best := found[0]
	for _, f := range found[1:] {
		if f.stamp > best.stamp {
			best = f
		}
	}
	return best.summary, dbSvEstFromTimestampISO(best.stamp, time.UTC) + "+00:00"
}

// avNextCachedPlan is _cached_plan(path, now): (plan, stamp.isoformat()) or (nil, nil).
func avNextCachedPlan(x *avCtx, path string, now time.Time) (pyx.JsonObj, any) {
	cached := avNextRead(path)
	v, has := pyx.JsonObjGet(cached, "computed_at")
	s, isStr := v.(string)
	if !has || !isStr {
		return nil, nil // KeyError / TypeError
	}
	var stamp time.Time
	switch {
	case avISOAwareRe().MatchString(s):
		t, ok := avParseAware(s)
		if !ok {
			pyx.PtQFail("plan stamp this port does not judge")
		}
		stamp = t
	case avISONaiveRe().MatchString(s):
		return nil, nil // aware now minus a naive stamp: TypeError
	default:
		if _, st := quality.IsoEpoch(x.c.Env, s, false); st == quality.PtQISOInvalid {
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

// ---- report / result -----------------------------------------------------------------------

type avNextCand struct{ id, label, value, bound, basis, how any }

type avNextReportT struct {
	asOf         any
	cands        []avNextCand
	overlap      []any
	hasPlanItems bool
	items        []pyx.JsonObj // the safe plan's items, for the itemized list
}

// avNextPlanItems is the plan's item list without the items a malformed kind
// would break; the rest of the plan still shows.
func avNextPlanItems(v any) []pyx.JsonObj {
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

func avDictOr(v any) pyx.JsonObj {
	if o, ok := v.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}

// avNextBuildReport is _report(summary, as_of, plan, pool).
func avNextBuildReport(summary pyx.JsonObj, asOf any, plan pyx.JsonObj, poolV any) avNextReportT {
	if plan == nil {
		plan = pyx.JsonObj{}
	}
	items := avNextPlanItems(pyx.PtQGet(plan, "items", nil))
	kinds := map[string]bool{}
	for _, it := range items {
		kind, _ := pyx.PtQGet(it, "kind", nil).(string)
		if kind == "" {
			kind = strings.SplitN(pyx.PtQStr(pyx.PtQGet(it, "id", "")), ":", 2)[0]
		}
		kinds[kind] = true
	}
	pool := avDictOr(poolV)
	listing := pyx.JsonObj{}
	if l := pyx.PtQGet(summary, "skill_listing_budget", nil); pyx.PtQTruthy(l) {
		listing = avDictOr(l)
	}
	part := func(key string) pyx.JsonObj { return avDictOr(pyx.PtQGet(summary, key, nil)) }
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
	cands := []avNextCand{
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
	return avNextReportT{asOf: asOf, cands: cands, overlap: overlap, hasPlanItems: count > 0, items: items}
}

// avNextFileReport reads a complete next_report.json the way _result indexes it;
// any shape Python would trip over hands off.
func avNextFileReport(report pyx.JsonObj) avNextReportT {
	var r avNextReportT
	list, _ := pyx.PtQGet(report, "candidates", nil).([]any)
	for _, v := range list {
		c, ok := v.([]any)
		if !ok || len(c) != 6 {
			pyx.PtQFail("next report candidate that does not unpack into six")
		}
		r.cands = append(r.cands, avNextCand{c[0], c[1], c[2], c[3], c[4], c[5]})
	}
	ov, has := pyx.JsonObjGet(report, "overlap")
	ol, isList := ov.([]any)
	hp, has2 := pyx.JsonObjGet(report, "has_plan_items")
	asOf, has3 := pyx.JsonObjGet(report, "as_of")
	if !has || !isList || !has2 || !has3 {
		pyx.PtQFail("next report without the keys _result reads")
	}
	r.overlap, r.hasPlanItems, r.asOf = ol, pyx.PtQTruthy(hp), asOf
	r.items = avNextPlanItems(pyx.PtQGet(report, "items", nil))
	return r
}

// avNextResult is _result(facade, report, show_all).
func avNextResult(x *avCtx, report avNextReportT, showAll bool) pyx.JsonObj {
	var counted any
	avCatch(func() { counted = dbSvCloseHeadline(x.db, true) })
	declined := avNextRead(filepath.Join(x.c.Snap, "next_declined.json"))
	_, disabled := ssReadMarker(x.c.Snap, "routing_removed_at")
	disabled = disabled || ssRoutingEnvDisabled()
	type action struct {
		o     pyx.JsonObj
		firm  bool
		value float64
	}
	var actions []action
	hidden := []any{}
	for _, c := range report.cands {
		number, isNum := avNumber(c.value)
		unpricedPlan := ledger.SsPyEq(c.id, "apply_safe") && report.hasPlanItems
		var inDeclined bool
		switch id := c.id.(type) {
		case string:
			_, inDeclined = pyx.JsonObjGet(declined, id)
		case []any, pyx.JsonObj:
			pyx.PtQFail("next candidate id that is not hashable")
		}
		inOverlap := false
		for _, o := range report.overlap {
			if ledger.SsPyEq(c.id, o) {
				inOverlap = true
			}
		}
		reason := ""
		switch {
		case ledger.SsPyEq(c.id, "routing") && disabled:
			reason = "routing-off"
		case inDeclined:
			reason = "declined"
		case inOverlap:
			reason = "overlap"
		case (!isNum || number <= 0) && !unpricedPlan:
			reason = "not-positive"
		}
		if reason != "" {
			hidden = append(hidden, pyx.JsonObj{{K: "id", V: c.id}, {K: "why", V: reason}})
			continue
		}
		var net any
		value := 0.0
		if isNum && number > 0 {
			net, value = number, number
		}
		actions = append(actions, action{
			o:    pyx.JsonObj{{K: "id", V: c.id}, {K: "label", V: c.label}, {K: "net_usd_month", V: net}, {K: "bound", V: c.bound}, {K: "basis", V: c.basis}, {K: "how", V: c.how}},
			firm: ledger.SsPyEq(c.bound, "firm"), value: value,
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
	return pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "as_of", V: report.asOf}, {K: "counted", V: counted}, {K: "actions", V: shown}, {K: "hidden", V: hidden}}
}

// ---- refresh spawn -------------------------------------------------------------------------

// avPidInt is int(pid) as _pid_is_running / process_start take it: ok=false for
// the TypeError / ValueError they swallow.
func avPidInt(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case int64:
		return x, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				pyx.PtQFail("pid outside int64")
			}
			return n, true
		}
		return avPidInt(pyx.FloatOf(x))
	case float64:
		if math.IsNaN(x) {
			return 0, false
		}
		if math.IsInf(x, 0) || math.Abs(x) >= 1<<62 {
			pyx.PtQFail("int() of a float this port does not judge")
		}
		return int64(x), true
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of a str this port does not judge")
		}
		return n, valid
	}
	return 0, false
}

// avProcessStart is process_identity.process_start(pid) on Windows: the creation
// FILETIME as a decimal string while the process runs, else nil.
func avProcessStart(pid int64) any {
	if !(0 < pid && pid < 1<<31) {
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return nil
	}
	if ev, _ := windows.WaitForSingleObject(h, 0); ev != uint32(windows.WAIT_TIMEOUT) {
		return nil
	}
	return strconv.FormatUint(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime), 10)
}

// avSpawnDetachedPid is spawn_detached(argv, stdio=DEVNULL): the child's pid and
// process start, ok=false when neither CreateProcess worked.
func avSpawnDetachedPid(argv []string) (int64, any, bool) {
	flags := uint32(quality.PtQDetachedProcess | quality.PtQNewProcessGroup | quality.PtQBreakawayFromJob | quality.PtQCreateNoWindow)
	for _, fl := range []uint32{flags, flags &^ quality.PtQBreakawayFromJob} {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: fl}
		if cmd.Start() != nil {
			continue
		}
		pid := int64(cmd.Process.Pid)
		start := avProcessStart(pid)
		_ = cmd.Process.Release()
		return pid, start, true
	}
	return 0, nil, false
}

// avNextStartRefresh is _start_refresh(facade) on Windows, with this binary as
// the worker; its OSErrors are swallowed.
func avNextStartRefresh(x *avCtx) {
	self, err := os.Executable()
	// Under `go test` the executable is the test binary: starting it would run
	// the whole suite again in the background.
	if name := strings.ToLower(filepath.Base(self)); err != nil || strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		return
	}
	argv := []string{self, "next", "--refresh-cache", "--plugin-root", x.c.Plan.Root}
	dir := x.c.Snap
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	held, release := checkpoint.PrrExclusive(filepath.Join(dir, avNextLock), 0)
	if !held {
		return
	}
	defer release()
	marker := filepath.Join(dir, avNextPidMarker)
	pending := avNextRead(marker)
	pidV := pyx.PtQGet(pending, "pid", nil)
	spawnedAt, hasAt := avNumber(pyx.PtQGet(pending, "spawned_at", nil))
	now := avPyTime()
	start := pyx.PtQGet(pending, "start", nil)
	inHandoff := false
	if hasAt && 0 <= now-spawnedAt && now-spawnedAt < avNextHandoffSeconds && pyx.PtQTruthy(pidV) && pyx.PtQTruthy(start) {
		if pid, ok := avPidInt(pidV); ok && pid > 0 && !checkpoint.PrrOwnerIsGone(pid) {
			inHandoff = ledger.SsPyEq(avProcessStart(pid), start)
		}
	}
	if inHandoff {
		return
	}
	if pid, childStart, ok := avSpawnDetachedPid(argv); ok {
		_ = avNextWrite(marker, pyx.JsonObj{{K: "pid", V: pid}, {K: "start", V: childStart}, {K: "spawned_at", V: now}})
	}
}

// ---- refresh worker ------------------------------------------------------------------------

// avNextRefreshWorker is _refresh_worker: one worker at a time, under the lock.
// Its stdio is the null device and the counted closes it writes come first, so
// every failure is exit 1, never a hand-off.
func avNextRefreshWorker(x *avCtx) (code int) {
	defer func() {
		if r := recover(); r != nil {
			why := pyx.AvWhy
			if why == "" {
				why = fmt.Sprint("internal error: ", r)
			}
			x.c.Warn("tokopt next --refresh-cache: " + why + "\n")
			code = 1
		}
	}()
	lock := filepath.Join(x.c.Snap, avNextLock)
	if os.MkdirAll(x.c.Snap, 0o777) != nil {
		return 1
	}
	held, release := checkpoint.PrrExclusive(lock, 0)
	if !held {
		return 0
	}
	defer release()
	marker := filepath.Join(x.c.Snap, avNextPidMarker)
	if avEqInt(pyx.PtQGet(avNextRead(marker), "pid", nil), int64(os.Getpid())) {
		_ = os.Remove(marker)
	}
	return avNextRefresh(x)
}

// avNextRefresh is _refresh(facade).
func avNextRefresh(x *avCtx) int {
	summary := avNextMerged(x.db)
	var headline any
	if avCatch(func() { headline = dbSvCloseHeadline(x.db, true) }) != "" || headline == nil {
		since := pyx.PtQGet(summary, "since_install", nil)
		if !pyx.PtQTruthy(since) {
			since = nil
			avCatch(func() { since = dbSvStorySinceInstall(x.db, false) })
		}
		sinceObj, _ := since.(pyx.JsonObj)
		allIn := avDictOr(pyx.PtQGet(sinceObj, "all_in", nil))
		if !pyx.PtQTruthy(pyx.PtQGet(allIn, "routing_pending", nil)) && !pyx.PtQTruthy(pyx.PtQGet(allIn, "remeasuring", nil)) {
			// A merged summary has no action_savings, so no window figure.
			avCatch(func() { dbSvCloseRefresh(x.db, sinceObj, pyx.PtQGet(allIn, "estimated_usd", nil), nil) })
		}
	}
	var plan pyx.JsonObj
	if avCatch(func() { plan = avBuildPlan(x) }) != "" || plan == nil {
		return 1
	}
	pool, ok := dbGapRfPool(x.db).(pyx.JsonObj)
	if !ok {
		return 1
	}
	report := avNextBuildReport(summary, dbGapRfISO(time.Now().UTC().Truncate(time.Microsecond)), plan, pool)
	cands := []any{}
	for _, c := range report.cands {
		cands = append(cands, []any{c.id, c.label, c.value, c.bound, c.basis, c.how})
	}
	if avNextWrite(filepath.Join(x.c.Snap, avNextReport), pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "as_of", V: report.asOf}, {K: "candidates", V: cands},
		{K: "overlap", V: append([]any{}, report.overlap...)}, {K: "has_plan_items", V: report.hasPlanItems}, {K: "items", V: avItemsAny(report.items)}}) != nil {
		return 1
	}
	return 0
}

// avNextMerged is _get_merged_savings(30), the parts the report and the counted
// closes read.
func avNextMerged(d *dbcore.DbCtx) pyx.JsonObj {
	var s pyx.JsonObj
	add := func(o pyx.JsonObj) {
		for _, kv := range o {
			s = quality.JsonObjSet(s, kv.K, kv.V)
		}
	}
	add(dbSvCoreMerged(d, 30, ""))
	res, err := d.Result("savings-structural")
	if err != nil {
		pyx.PtQFail("savings_structural_unit_failed")
	}
	listing, _ := dbcore.DbGet(res, "savings.skill_listing_budget")
	s = quality.JsonObjSet(s, "skill_listing_budget", listing)
	add(dbSvEstMerged(d, 30, ""))
	add(dbSvRouteMerged(d, 30, ""))
	return s
}

// ---- main ----------------------------------------------------------------------------------

func avNext(x *avCtx, args []string) int {
	c := x.c
	if len(args) > 0 && args[0] == "--refresh-cache" {
		return avNextRefreshWorker(x)
	}
	if len(args) > 0 && (args[0] == "decline" || args[0] == "restore") {
		known := false
		if len(args) == 2 {
			for _, id := range avNextIDs {
				known = known || args[1] == id
			}
		}
		if !known {
			c.Print(keepwarm.McCmdText(c.Plan.Root, "Unknown action. Run measure.py next --all."))
			return 2
		}
		path := filepath.Join(c.Snap, "next_declined.json")
		declined := avNextRead(path)
		if args[0] == "decline" {
			declined = quality.JsonObjSet(declined, args[1], time.Now().UTC().Format("2006-01-02"))
		} else {
			declined = settings.SsObjDel(declined, args[1])
		}
		if err := avNextWrite(path, declined); err != nil {
			c.Print("Token Optimizer: next failed (" + avOSErrClass(err) + ").")
			return 1
		}
		word := "Restored"
		if args[0] == "decline" {
			word = "Hidden"
		}
		c.Print(word + " " + args[1] + ".")
		return 0
	}
	asJSON, showAll := false, false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		case "--all":
			showAll = true
		default:
			c.Print(keepwarm.McCmdText(c.Plan.Root, "Usage: measure.py next [--json] [--all]"))
			return 2
		}
	}
	// _foreground_result
	file := avNextRead(filepath.Join(c.Snap, avNextReport))
	_, candList := pyx.PtQGet(file, "candidates", nil).([]any)
	// Reports stored before their item list was kept are rebuilt like a missing one.
	_, itemList := pyx.PtQGet(file, "items", nil).([]any)
	complete := avEqInt(pyx.PtQGet(file, "schema", nil), 1) && candList && itemList
	var report avNextReportT
	if complete {
		report = avNextFileReport(file)
	} else {
		summary, asOf := avNextCachedSummary(x)
		plan, planAsOf := avNextCachedPlan(x, filepath.Join(c.Snap, avNextPlanName), time.Now())
		if plan == nil {
			summary = settings.SsObjDel(summary, "skill_listing_budget")
			summary = settings.SsObjDel(summary, "cache_drop")
		}
		var stamp any
		for _, s := range []any{asOf, planAsOf} {
			if str, ok := s.(string); ok && str != "" {
				if cur, ok := stamp.(string); !ok || str < cur {
					stamp = str
				}
			}
		}
		report = avNextBuildReport(summary, stamp, plan, pyx.PtQGet(summary, "cache_drop", nil))
	}
	result := avNextResult(x, report, showAll)
	result = append(result, pyx.JsonKV{K: "preparing", V: !complete})
	hidden, _ := pyx.PtQGet(result, "hidden", nil).([]any)
	var changes *avChanges
	if avCatch(func() { ch := avChangeBuild(x, report, hidden, avPyTime()); changes = &ch }) != "" {
		changes = nil
	}
	var changesJSON any
	if changes != nil {
		changesJSON = changes.json()
	}
	result = append(result, pyx.JsonKV{K: "changes", V: changesJSON})
	if pyx.PtQTruthy(report.asOf) {
		result = append(result, pyx.JsonKV{K: "cached", V: true})
	}

	// The output depends on nothing the refresh writes: render it first, so a
	// shape this port does not judge hands off before the spawn.
	var lines []string
	if asJSON {
		lines = []string{quality.JsonDumpsIndent(result, true)}
	} else {
		var listed []string
		if changes != nil {
			listed = changes.render()
		}
		lines = avNextText(result, report.asOf, !complete, listed)
	}
	avNextStartRefresh(x)
	for _, l := range lines {
		c.Print(l)
	}
	return 0
}

// avNextText is the text branch of main; listed is the rendered itemized list,
// which replaces the action list when it has lines.
func avNextText(result pyx.JsonObj, asOf any, preparing bool, listed []string) []string {
	var out []string
	counted := pyx.PtQGet(result, "counted", nil)
	display := pyx.JsonObj{}
	if pyx.PtQTruthy(counted) {
		co, ok := counted.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("counted headline that is not a dict")
		}
		if d := pyx.PtQGet(co, "display", nil); pyx.PtQTruthy(d) {
			if display, ok = d.(pyx.JsonObj); !ok {
				pyx.PtQFail("counted display that is not a dict")
			}
		}
	}
	if short := pyx.PtQGet(display, "short", nil); pyx.PtQTruthy(short) {
		out = append(out, pyx.PtQStr(short))
	} else if preparing {
		out = append(out, "Your saved total is being calculated.")
	} else {
		out = append(out, "Saved since install is unavailable.")
	}
	if pyx.PtQTruthy(pyx.PtQGet(result, "cached", nil)) {
		out = append(out, "as of "+pyx.PtQStr(asOf))
	}
	if preparing {
		out = append(out, "The full list is being prepared. Run /token-optimizer:next again shortly.")
	}
	actions, _ := pyx.PtQGet(result, "actions", nil).([]any)
	if len(actions) == 0 && len(listed) == 0 && !preparing {
		out = append(out, "Nothing to do right now. You are set.")
	} else if len(listed) > 0 {
		out = append(out, listed...)
	} else if len(actions) > 0 {
		out = append(out, "Do next. Worth per month on your own last 30 days, after each action's own costs:")
		for n, v := range actions {
			a := v.(pyx.JsonObj)
			amount := "unpriced"
			if value, ok := pyx.PtQGet(a, "net_usd_month", nil).(float64); ok {
				if value < 10 && math.Mod(value, 1) != 0 {
					amount = "$" + avCommaFixed(value, 2) + "/mo"
				} else {
					amount = "$" + avCommaFixed(value, 0) + "/mo"
				}
			}
			upTo := ""
			if ledger.SsPyEq(pyx.PtQGet(a, "bound", nil), "upper") {
				upTo = "up to "
			}
			out = append(out, "  "+strconv.Itoa(n+1)+". "+pyx.PtQStr(pyx.PtQGet(a, "label", nil))+"    "+upTo+amount+"  "+pyx.PtQStr(pyx.PtQGet(a, "how", nil)))
		}
	}
	hidden, _ := pyx.PtQGet(result, "hidden", nil).([]any)
	for _, v := range hidden {
		h := v.(pyx.JsonObj)
		if ledger.SsPyEq(pyx.PtQGet(h, "id", nil), "routing") && pyx.PtQGet(h, "why", nil) == "routing-off" {
			out = append(out, keepwarm.McCmdText(platform.PtPluginRoot, "Hidden: model routing (you turned it off). Everything: measure.py next --all"))
			break
		}
	}
	return out
}
