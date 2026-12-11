//go:build windows

package advice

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
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"golang.org/x/sys/windows"
)

const avNextReport = "next_report.json"

const avNextLock = "next_refresh.lock"

const avNextPidMarker = "next_refresh_pid.json"

const avNextHandoffSeconds = 30

const avNextMaxSummaryBytes = 4 * 1024 * 1024

const avNextMtimeSkew = 1.0

var avNextIDs = []string{"apply_safe", "cold_fresh", "skill_list", "writes", "stale_reads", "routing"}

func RunNext(args []string) int { return cmdmisc.AvRun(args, avNext) }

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

// avNextCachedSummary is _cached_summary(facade): (summary, as_of or nil).
func avNextCachedSummary(x *analytics.AvCtx) (pyx.JsonObj, any) {
	type fresh struct {
		stamp   float64
		summary pyx.JsonObj
	}
	var found []fresh
	now := avPyTime()
	if st, err := os.Stat(x.Db.DashboardPath); err == nil {
		stamp := avStMtime(st)
		if st.Size() <= avNextMaxSummaryBytes && -avNextMtimeSkew <= now-stamp && now-stamp < 86400 {
			if data, err := os.ReadFile(x.Db.DashboardPath); err == nil && utf8.Valid(data) {
				html := analytics.SsPyText(data)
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
	paths := []string{filepath.Join(x.C.Snap, "status-bar", "global.json")}
	for _, name := range []string{"dashboard.json", "dashboard_data.json", "savings_summary.json"} {
		paths = append(paths, filepath.Join(x.C.Snap, name))
	}
	for _, path := range paths {
		st, err := os.Stat(path)
		if err != nil || st.Size() > avNextMaxSummaryBytes {
			continue
		}
		data := analytics.AvNextRead(path)
		stampV, has := pyx.JsonObjGet(data, "computed_at")
		skew := 0.0
		if !has {
			stampV, skew = avStMtime(st), avNextMtimeSkew
		}
		if s, ok := stampV.(string); ok {
			ep, state := quality.IsoEpoch(x.C.Env, strings.ReplaceAll(s, "Z", "+00:00"), false)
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
	return best.summary, analytics.DbSvEstFromTimestampISO(best.stamp, time.UTC) + "+00:00"
}

// avNextFileReport reads a complete next_report.json the way _result indexes it;
// any shape Python would trip over hands off.
func avNextFileReport(report pyx.JsonObj) analytics.AvNextReportT {
	var r analytics.AvNextReportT
	list, _ := pyx.PtQGet(report, "candidates", nil).([]any)
	for _, v := range list {
		c, ok := v.([]any)
		if !ok || len(c) != 6 {
			pyx.PtQFail("next report candidate that does not unpack into six")
		}
		r.Cands = append(r.Cands, analytics.AvNextCand{Id: c[0], Label: c[1], Value: c[2], Bound: c[3], Basis: c[4], How: c[5]})
	}
	ov, has := pyx.JsonObjGet(report, "overlap")
	ol, isList := ov.([]any)
	hp, has2 := pyx.JsonObjGet(report, "has_plan_items")
	asOf, has3 := pyx.JsonObjGet(report, "as_of")
	if !has || !isList || !has2 || !has3 {
		pyx.PtQFail("next report without the keys _result reads")
	}
	r.Overlap, r.HasPlanItems, r.AsOf = ol, pyx.PtQTruthy(hp), asOf
	r.Items = analytics.AvNextPlanItems(pyx.PtQGet(report, "items", nil))
	return r
}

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
func avNextStartRefresh(x *analytics.AvCtx) {
	self, err := os.Executable()
	// Under `go test` the executable is the test binary: starting it would run
	// the whole suite again in the background.
	if name := strings.ToLower(filepath.Base(self)); err != nil || strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		return
	}
	argv := []string{self, "next", "--refresh-cache", "--plugin-root", x.C.Plan.Root}
	dir := x.C.Snap
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	held, release := platform.PrrExclusive(filepath.Join(dir, avNextLock), 0)
	if !held {
		return
	}
	defer release()
	marker := filepath.Join(dir, avNextPidMarker)
	pending := analytics.AvNextRead(marker)
	pidV := pyx.PtQGet(pending, "pid", nil)
	spawnedAt, hasAt := analytics.AvNumber(pyx.PtQGet(pending, "spawned_at", nil))
	now := avPyTime()
	start := pyx.PtQGet(pending, "start", nil)
	inHandoff := false
	if hasAt && 0 <= now-spawnedAt && now-spawnedAt < avNextHandoffSeconds && pyx.PtQTruthy(pidV) && pyx.PtQTruthy(start) {
		if pid, ok := avPidInt(pidV); ok && pid > 0 && !platform.PrrOwnerIsGone(pid) {
			inHandoff = ledger.SsPyEq(avProcessStart(pid), start)
		}
	}
	if inHandoff {
		return
	}
	if pid, childStart, ok := avSpawnDetachedPid(argv); ok {
		_ = analytics.AvNextWrite(marker, pyx.JsonObj{{K: "pid", V: pid}, {K: "start", V: childStart}, {K: "spawned_at", V: now}})
	}
}

// avNextRefreshWorker is _refresh_worker: one worker at a time, under the lock.
// Its stdio is the null device and the counted closes it writes come first, so
// every failure is exit 1, never a hand-off.
func avNextRefreshWorker(x *analytics.AvCtx) (code int) {
	defer func() {
		if r := recover(); r != nil {
			why := pyx.AvWhy
			if why == "" {
				why = fmt.Sprint("internal error: ", r)
			}
			x.C.Warn("tokopt next --refresh-cache: " + why + "\n")
			code = 1
		}
	}()
	lock := filepath.Join(x.C.Snap, avNextLock)
	if os.MkdirAll(x.C.Snap, 0o777) != nil {
		return 1
	}
	held, release := platform.PrrExclusive(lock, 0)
	if !held {
		return 0
	}
	defer release()
	marker := filepath.Join(x.C.Snap, avNextPidMarker)
	if avEqInt(pyx.PtQGet(analytics.AvNextRead(marker), "pid", nil), int64(os.Getpid())) {
		_ = os.Remove(marker)
	}
	return avNextRefresh(x)
}

// avNextRefresh is _refresh(facade).
func avNextRefresh(x *analytics.AvCtx) int {
	summary := avNextMerged(x.Db)
	var headline any
	if analytics.AvCatch(func() { headline = analytics.DbSvCloseHeadline(x.Db, true) }) != "" || headline == nil {
		since := pyx.PtQGet(summary, "since_install", nil)
		if !pyx.PtQTruthy(since) {
			since = nil
			analytics.AvCatch(func() { since = analytics.DbSvStorySinceInstall(x.Db, false) })
		}
		sinceObj, _ := since.(pyx.JsonObj)
		allIn := analytics.AvDictOr(pyx.PtQGet(sinceObj, "all_in", nil))
		if !pyx.PtQTruthy(pyx.PtQGet(allIn, "routing_pending", nil)) && !pyx.PtQTruthy(pyx.PtQGet(allIn, "remeasuring", nil)) {
			// A merged summary has no action_savings, so no window figure.
			analytics.AvCatch(func() { analytics.DbSvCloseRefresh(x.Db, sinceObj, pyx.PtQGet(allIn, "estimated_usd", nil), nil) })
		}
	}
	var plan pyx.JsonObj
	if analytics.AvCatch(func() { plan = analytics.AvBuildPlan(x) }) != "" || plan == nil {
		return 1
	}
	pool, ok := analytics.DbGapRfPool(x.Db).(pyx.JsonObj)
	if !ok {
		return 1
	}
	report := analytics.AvNextBuildReport(summary, analytics.DbGapRfISO(time.Now().UTC().Truncate(time.Microsecond)), plan, pool)
	cands := []any{}
	for _, c := range report.Cands {
		cands = append(cands, []any{c.Id, c.Label, c.Value, c.Bound, c.Basis, c.How})
	}
	if analytics.AvNextWrite(filepath.Join(x.C.Snap, avNextReport), pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "as_of", V: report.AsOf}, {K: "candidates", V: cands},
		{K: "overlap", V: append([]any{}, report.Overlap...)}, {K: "has_plan_items", V: report.HasPlanItems}, {K: "items", V: analytics.AvItemsAny(report.Items)}}) != nil {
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
	add(analytics.DbSvCoreMerged(d, 30, ""))
	res, err := d.Result("savings-structural")
	if err != nil {
		pyx.PtQFail("savings_structural_unit_failed")
	}
	listing, _ := dbcore.DbGet(res, "savings.skill_listing_budget")
	s = quality.JsonObjSet(s, "skill_listing_budget", listing)
	add(analytics.DbSvEstMerged(d, 30, ""))
	add(analytics.DbSvRouteMerged(d, 30, ""))
	return s
}

func avNext(x *analytics.AvCtx, args []string) int {
	c := x.C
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
		declined := analytics.AvNextRead(path)
		if args[0] == "decline" {
			declined = quality.JsonObjSet(declined, args[1], time.Now().UTC().Format("2006-01-02"))
		} else {
			declined = settings.SsObjDel(declined, args[1])
		}
		if err := analytics.AvNextWrite(path, declined); err != nil {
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
	file := analytics.AvNextRead(filepath.Join(c.Snap, avNextReport))
	_, candList := pyx.PtQGet(file, "candidates", nil).([]any)
	// Reports stored before their item list was kept are rebuilt like a missing one.
	_, itemList := pyx.PtQGet(file, "items", nil).([]any)
	complete := avEqInt(pyx.PtQGet(file, "schema", nil), 1) && candList && itemList
	var report analytics.AvNextReportT
	if complete {
		report = avNextFileReport(file)
	} else {
		summary, asOf := avNextCachedSummary(x)
		plan, planAsOf := analytics.AvNextCachedPlan(x, filepath.Join(c.Snap, analytics.AvNextPlanName), time.Now())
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
		report = analytics.AvNextBuildReport(summary, stamp, plan, pyx.PtQGet(summary, "cache_drop", nil))
	}
	result := analytics.AvNextResult(x, report, showAll)
	result = append(result, pyx.JsonKV{K: "preparing", V: !complete})
	hidden, _ := pyx.PtQGet(result, "hidden", nil).([]any)
	var changes *avChanges
	if analytics.AvCatch(func() { ch := avChangeBuild(x, report, hidden, avPyTime()); changes = &ch }) != "" {
		changes = nil
	}
	var changesJSON any
	if changes != nil {
		changesJSON = changes.json()
	}
	result = append(result, pyx.JsonKV{K: "changes", V: changesJSON})
	if pyx.PtQTruthy(report.AsOf) {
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
		lines = avNextText(result, report.AsOf, !complete, listed)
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
					amount = "$" + analytics.AvCommaFixed(value, 2) + "/mo"
				} else {
					amount = "$" + analytics.AvCommaFixed(value, 0) + "/mo"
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
