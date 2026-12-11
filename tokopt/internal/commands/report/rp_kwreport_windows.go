//go:build windows

package report

// rp_kwreport_windows.go: `keepwarm-report [--json]` (cli.py branch;
// cache_policy.keepwarm_report, keepwarm_gate, _keepwarm_tripwire_health,
// keepwarm_scheduler_status (the macOS branch Windows takes),
// keepwarm_economics.verified_summary / manual_count / gate_reason,
// lifecycle._is_v5_feature_enabled("keepwarm")). Read-only.
//
// Hand-offs: what keepwarm_report would raise past its own fail-open reads
// (the CLI then prints the exception text): a trends.db that exists but does
// not open or query, a ledger value float() rejects, an unhashable session id
// or pause key, a promotion or tripwire sidecar that is JSON but not an
// object; a tick stamp the scheduler status cannot read; a session id in the
// top list that is not a str, a tripwire ratio that is not a number.
// A missing trends.db is ported: Python prints "unable to open database file".

import (
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// rpKWDBMissing is str(sqlite3.OperationalError) for a trends.db that does not exist.
const rpKWDBMissing = "unable to open database file"

// rpKWVerifiedKeys is the pause_key query of keepwarm_economics.verified_summary: the
// hash keys, or errMsg when Python raises a message this port reproduces.
func rpKWVerifiedKeys(c *dbcore.DbCtx) (keys map[string]bool, errMsg string) {
	if _, err := os.Stat(c.TrendsDB); err != nil && os.IsNotExist(err) {
		return nil, rpKWDBMissing
	}
	db, ok := platform.SqlConnectRO(c.TrendsDB, 150*time.Millisecond)
	if !ok {
		pyx.PtQFail("trends.db that does not open read-only")
	}
	defer db.Close()
	res, err := db.Query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	if err != nil {
		pyx.PtQFail("savings_events query error")
	}
	keys = map[string]bool{}
	for _, r := range res {
		keys[keepwarm.DbCacheHashKey(r[0])] = true
	}
	return keys, ""
}

// rpKWVerifiedRows is the ledger filter of verified_summary.
func rpKWVerifiedRows(rows []pyx.JsonObj, keys map[string]bool) []pyx.JsonObj {
	var kept []pyx.JsonObj
	for _, row := range rows {
		if rpKWStatus(row) != "realized" || keys[keepwarm.DbCacheHashKey(pyx.PtQGet(row, "pause_key", nil))] {
			kept = append(kept, row)
		}
	}
	return kept
}

// rpKWFeatureEnabled is lifecycle._is_v5_feature_enabled("keepwarm").
func rpKWFeatureEnabled(e *store.ColEnv) bool {
	if v, set := quality.ResolveFeatureEnv(e.Env, "TOKEN_OPTIMIZER_KEEPWARM"); set {
		if r, ok := quality.PtQInterpretFlag(v); ok {
			return r
		}
	}
	cfg := quality.ReadConfigFlag(e.Env, "v5_keepwarm", nil)
	if cfg == nil {
		if s, ok := quality.ReadConfigFlag(e.Env, "keepwarm_consent", "unasked").(string); ok && s == "declined" {
			return false
		}
	}
	if cfg != nil {
		if r, ok := quality.PtQInterpretFlag(cfg); ok {
			return r
		}
	}
	return true
}

// rpKWGate is cache_policy.keepwarm_gate(): always (False, reason).
func rpKWGate(c *dbcore.DbCtx, kw *keepwarm.DkModCtx, rows []pyx.JsonObj, keys map[string]bool, keysErr string, now float64) string {
	if v, _ := kw.Env("TOKEN_OPTIMIZER_KEEPWARM_PING"); v != "" {
		return "ping-process"
	}
	if kw.KwLLMPingDisabled() {
		return "kill-switch"
	}
	if !rpKWFeatureEnabled(kw.E) {
		return "settings-disabled"
	}
	if kw.KwConsent() == "declined" {
		return "consent-declined"
	}
	if kw.KwTripwireMode() == "off" {
		return "tripwire-off"
	}
	// keepwarm_economics.gate_reason
	if keysErr != "" {
		return "accounting-unavailable"
	}
	reason := "live-resume-unverified"
	if keepwarm.DbCacheTry(func() {
		s := rpKWSpendSummary(c, rpKWVerifiedRows(rows, keys), int64(30), now)
		if collect.ColPyInt(rpIdx(s, "pings")) != 0 && rpNum(rpIdx(s, "net_usd")).Float() < 0 {
			reason = "negative-net"
		}
	}) {
		return "accounting-unavailable"
	}
	return reason
}

// rpKWTripwireHealth is cache_policy._keepwarm_tripwire_health(rows).
func rpKWTripwireHealth(rows []pyx.JsonObj) pyx.JsonObj {
	var total, errored int64
	type sess struct {
		key string
		n   int64
	}
	var order []*sess
	per := map[string]*sess{}
	resolved := map[string]bool{}
	for _, r := range rows {
		st := rpKWStatus(r)
		sid := pyx.PtQGet(r, "session_id", nil)
		if !pyx.PtQTruthy(sid) {
			sid = "unknown"
		}
		switch st {
		case "ok":
			total++
			k := keepwarm.DbCacheHashKey(sid)
			s, ok := per[k]
			if !ok {
				s = &sess{key: k}
				per[k] = s
				order = append(order, s)
			}
			s.n++
		case "error", "timeout":
			errored++
		case "realized", "loss":
			resolved[keepwarm.DbCacheHashKey(sid)] = true
		}
	}
	var never int64
	for _, s := range order {
		if !resolved[s.key] {
			never += s.n
		}
	}
	frac := 0.0
	if total > 0 {
		frac = float64(never) / float64(total)
	}
	return pyx.JsonObj{
		{K: "pings_on_never_resumed", V: never},
		{K: "total_pings", V: total},
		{K: "errored_pings", V: errored},
		{K: "fraction", V: pyx.RoundN(pyx.Fl(frac), 4).F},
		{K: "alarm", V: frac > 0.5},
	}
}

// rpKWSchedulerStatus is keepwarm_scheduler_status() on Windows (the launchd branch).
func rpKWSchedulerStatus(kw *keepwarm.DkModCtx) pyx.JsonObj {
	home, _ := platform.UserHome()
	if home == "" {
		pyx.PtQFail("home directory unknown")
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", cmdmisc.McKwLabel+".plist")
	markerFile := platform.PtQReadJSON(filepath.Join(kw.Snap, cmdmisc.McKwMarker), false)
	_, markerDict := markerFile.V.(pyx.JsonObj)
	hasMarker := markerFile.State == platform.JsonFileOK && markerDict
	hasPlist := quality.PtQExists(plist)
	reason := kw.KwHeadlessDisabled() // keepwarm_safety.scheduler_gate
	if reason == "" && kw.KwTripwireMode() == "off" {
		reason = "tripwire-off"
	}
	status := pyx.JsonObj{{K: "installed", V: hasPlist && hasMarker}, {K: "plist_path", V: plist}, {K: "label", V: cmdmisc.McKwLabel},
		{K: "plist_exists", V: hasPlist}, {K: "marker_exists", V: hasMarker},
		{K: "last_tick_ok", V: cmdmisc.McKwLastTickOK(kw.Snap)}, {K: "last_tick_age", V: cmdmisc.McKwLastTickAge(kw.Snap)},
		{K: "consent", V: kw.KwConsent()}, {K: "billing_mode", V: kw.KwBillingMode()}, {K: "gate_allowed", V: reason == ""}}
	if reason != "" {
		status = append(status, pyx.JsonKV{K: "reason", V: reason})
	}
	return status
}

// rpKWSidecarGet is json.loads(path.read_text()).get(key) under
// `except (JSONDecodeError, OSError, ValueError)`: (value, true), or (nil, false)
// where the except branch runs. JSON that is not an object raises AttributeError.
func rpKWSidecarGet(path, key string) (any, bool) {
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return nil, false
	}
	d, ok := f.V.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("keep-warm sidecar that is not a JSON object")
	}
	return pyx.PtQGet(d, key, nil), true
}

// rpKWReport is cache_policy.keepwarm_report(): the report, or errMsg where it raises a
// message this port reproduces.
func rpKWReport(c *dbcore.DbCtx, kw *keepwarm.DkModCtx, now float64) (rep pyx.JsonObj, errMsg string) {
	billing := kw.KwBillingMode()
	consent := kw.KwConsent()
	limitsLab := pyx.PtQTruthy(quality.ReadConfigFlag(kw.E.Env, "keepwarm_limits_lab", false))
	rows := keepwarm.DbCacheLedgerRows(c)
	keys, keysErr := rpKWVerifiedKeys(c)
	gateReason := rpKWGate(c, kw, rows, keys, keysErr, now)
	twMode := kw.KwTripwireMode()
	sustain := false
	if v, ok := rpKWSidecarGet(filepath.Join(c.SnapshotDir, "keepwarm_promotion.json"), "sustain_allowed"); ok {
		sustain = pyx.PtQTruthy(v)
	}
	// keepwarm_gate always refuses (gate_allowed False), so "sustain" and
	// "probe-only" are unreachable.
	mode := "off"
	if limitsLab {
		mode = "limits-lab"
	}

	if keysErr != "" {
		return nil, keysErr
	}
	vrows := rpKWVerifiedRows(rows, keys)
	s7 := rpKWSpendSummary(c, vrows, int64(7), now)
	s30 := rpKWSpendSummary(c, vrows, int64(30), now) // measure.py binds keepwarm_report(days=30)
	s30 = append(s30, pyx.JsonKV{K: "manual_pings", V: analytics.DbSvEstKeepwarmManual(rows, now-30*86400)})
	health := rpKWTripwireHealth(rows)
	twRatio, _ := rpKWSidecarGet(filepath.Join(c.SnapshotDir, "keepwarm_tripwire.json"), "ratio_7d")
	sched := rpKWSchedulerStatus(kw)
	hasPings := collect.ColPyInt(rpIdx(s30, "pings")) > 0 || collect.ColPyInt(rpIdx(s30, "realized_count")) > 0

	var quota any
	samples := rpKWMeterSamples(c)
	allDicts := true
	for _, s := range samples {
		if _, ok := s.(pyx.JsonObj); !ok {
			allDicts = false // AttributeError inside the summary: quota_value None
		}
	}
	if allDicts {
		quota = rpKWQuotaValueFrom(c, 7, now, s7, samples)
	}
	var empty any
	if !hasPings {
		empty = "Keep-warm: paused while we prove it is safe and saves you money"
	}
	return pyx.JsonObj{
		{K: "mode", V: mode},
		{K: "billing", V: billing},
		{K: "consent", V: consent},
		{K: "limits_lab", V: limitsLab},
		{K: "gate_allowed", V: false},
		{K: "gate_reason", V: gateReason},
		{K: "sustain_allowed", V: sustain},
		{K: "tripwire_mode", V: twMode},
		{K: "tripwire_ratio_7d", V: twRatio},
		{K: "scheduler", V: sched},
		{K: "last_tick_ok", V: pyx.PtQGet(sched, "last_tick_ok", nil)},
		{K: "last_tick_age", V: pyx.PtQGet(sched, "last_tick_age", nil)},
		{K: "window_7d", V: s7},
		{K: "window_30d", V: s30},
		{K: "health", V: health},
		{K: "quota_value", V: quota},
		{K: "top_sessions", V: rpIdx(s30, "top_sessions")},
		{K: "has_pings", V: hasPings},
		{K: "empty_state", V: empty},
	}, ""
}

// rpPyFloorDivF is float a // b (b > 0).
func rpPyFloorDivF(a, b float64) float64 {
	mod := math.Mod(a, b)
	div := (a - mod) / b
	if mod != 0 && (b < 0) != (mod < 0) {
		div -= 1.0
	}
	if div != 0 {
		fl := math.Floor(div)
		if div-fl > 0.5 {
			fl += 1.0
		}
		return fl
	}
	return math.Copysign(0, a/b)
}

func RunKeepwarmReport(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := settings.ContainsStr(args, "--json")
		c := rpDbCtx()
		defer c.Close()
		ce, ok := keepwarm.NewColEnvLive(time.Now())
		if !ok {
			pyx.PtQFail("remote host or unresolvable claude dir")
		}
		kw := &keepwarm.DkModCtx{E: ce, Snap: ce.SnapDir}
		var rep pyx.JsonObj
		var errMsg string
		func() {
			defer dbcore.DbGuard(dbcore.DbCacheGuard)
			rep, errMsg = rpKWReport(c, kw, dbcore.DbEpoch(time.Now()))
		}()
		if errMsg != "" {
			if asJSON {
				o.P(pyx.JsonDumps(pyx.JsonObj{{K: "error", V: errMsg}}, true, false))
			} else {
				o.P("[Token Optimizer] keep-warm report failed: " + errMsg)
			}
			return 1
		}
		if asJSON {
			o.P(pyx.JsonDumps(rep, true, false))
			return 0
		}
		o.P("[Token Optimizer] keep-warm report:")
		o.P("  mode: " + rpStr(rpIdx(rep, "mode")) + "  (billing=" + rpStr(rpIdx(rep, "billing")) +
			", consent=" + rpStr(rpIdx(rep, "consent")) + ", gate=" + rpStr(rpIdx(rep, "gate_reason")) + ")")
		sched := rpIdx(rep, "scheduler")
		line := "  scheduler: not installed"
		if pyx.PtQTruthy(cmdmisc.RpGet(sched, "installed", nil)) {
			line = "  scheduler: installed"
		}
		if lbl := cmdmisc.RpGet(sched, "label", nil); pyx.PtQTruthy(lbl) {
			line += " (" + rpStr(lbl) + ")"
		}
		o.P(line)
		ratio := "  ratio_7d=n/a"
		if r := cmdmisc.RpGet(rep, "tripwire_ratio_7d", nil); r != nil {
			if _, isStr := r.(string); isStr {
				pyx.PtQFail("tripwire ratio that is not a number")
			}
			if _, isNum := pyx.PtQNumOf(r); !isNum {
				pyx.PtQFail("tripwire ratio that is not a number")
			}
			ratio = "  ratio_7d=" + rpF(r, ".2f")
		}
		o.P("  tripwire: " + rpStr(rpIdx(rep, "tripwire_mode")) + ratio)
		if !pyx.PtQTruthy(rpIdx(rep, "has_pings")) {
			o.P("  " + rpStr(rpIdx(rep, "empty_state")))
			return 0
		}
		for _, lw := range []struct {
			label string
			w     any
		}{{"7d", rpIdx(rep, "window_7d")}, {"30d", rpIdx(rep, "window_30d")}} {
			w := lw.w
			pings := collect.ColPyInt(rpIdx(w, "pings"))
			o.P("  " + lw.label + ": " + rpStr(pings) + " pings (" + rpStr(cmdmisc.RpGet(w, "ok_count", int64(0))) + " ok, " +
				rpStr(cmdmisc.RpGet(w, "error_count", int64(0))) + " error, " + rpStr(cmdmisc.RpGet(w, "timeout_count", int64(0))) +
				" timeout), spend $" + rpF(rpIdx(w, "spend_usd"), ".2f") + ", realized $" + rpF(rpIdx(w, "realized_usd"), ".2f") +
				", NET " + cmdmisc.McRecsUSD(rpNum(rpIdx(w, "net_usd")).Float(), false) + " (" + rpStr(rpIdx(w, "realized_count")) +
				" realized / " + rpStr(rpIdx(w, "loss_count")) + " loss)")
			if orphans := cmdmisc.RpGet(w, "orphan_firing_count", int64(0)); pyx.PtQTruthy(orphans) {
				o.P("      WARN: " + rpStr(orphans) + " orphaned firing rows ($" + rpF(cmdmisc.RpGet(w, "orphan_firing_usd", 0.0), ".2f") +
					" spent, never resolved -- outcome booking may be broken)")
			}
			errs := collect.ColPyInt(cmdmisc.RpGet(w, "error_count", int64(0))) + collect.ColPyInt(cmdmisc.RpGet(w, "timeout_count", int64(0)))
			if pings > 0 && float64(errs) > float64(pings)*0.5 {
				o.P("      ALARM: " + rpStr(errs) + "/" + rpStr(pings) + " pings failed -- every ping may be erroring (check model/auth/cwd)")
			}
		}
		h := rpIdx(rep, "health")
		alarm := ""
		if pyx.PtQTruthy(rpIdx(h, "alarm")) {
			alarm = "  ALARM"
		}
		o.P("  health: pings-on-never-resumed " + rpStr(rpIdx(h, "pings_on_never_resumed")) + "/" + rpStr(rpIdx(h, "total_pings")) +
			" (" + rpF(rpNum(rpIdx(h, "fraction")).Float()*100, ".0f") + "%" + alarm + ")")
		if age := cmdmisc.RpGet(rep, "last_tick_age", nil); age != nil {
			mins := int64(rpPyFloorDivF(rpNum(age).Float(), 60))
			okStr := "ISSUE"
			if pyx.PtQTruthy(cmdmisc.RpGet(rep, "last_tick_ok", nil)) {
				okStr = "ok"
			}
			o.P("  last tick: " + rpStr(mins) + "m ago (" + okStr + ")")
		}
		if tops := rpListAny(cmdmisc.RpGet(rep, "top_sessions", nil)); len(tops) > 0 {
			o.P("  top sessions by realized:")
			for _, t := range tops {
				sid, isStr := rpIdx(t, "session_id").(string)
				if !isStr {
					pyx.PtQFail("top session id that is not a str")
				}
				o.P("    " + rpF(pyx.RuneHead(sid, 24), "<24") + "  realized $" + rpF(rpIdx(t, "realized_usd"), ".2f") +
					"  spend $" + rpF(rpIdx(t, "spend_usd"), ".2f") + "  (" + rpStr(rpIdx(t, "pings")) + " pings)")
			}
		}
		if qv := cmdmisc.RpGet(rep, "quota_value", nil); pyx.PtQTruthy(qv) && !rpEq(cmdmisc.RpGet(rep, "billing", nil), "api") {
			m := cmdmisc.RpGet(qv, "meters", nil)
			if !pyx.PtQTruthy(m) {
				m = pyx.JsonObj{}
			}
			fh, sd := cmdmisc.RpGet(m, "five_hour_pct", nil), cmdmisc.RpGet(m, "seven_day_pct", nil)
			meter := "unavailable"
			_, fhNum := rpKWPyNumber(fh)
			_, sdNum := rpKWPyNumber(sd)
			if fhNum && sdNum {
				meter = "5h=" + rpF(fh, ".0f") + "% 7d=" + rpF(sd, ".0f") + "%"
			}
			o.P("  quota (subscription): " + rpStr(cmdmisc.RpGet(qv, "verdict", nil)) + " [" + rpStr(cmdmisc.RpGet(qv, "confidence", nil)) +
				"]  meters: " + meter)
			o.P("    " + rpStr(cmdmisc.RpGet(qv, "recommendation", nil)))
		}
		return 0
	})
}
