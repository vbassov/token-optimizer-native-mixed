//go:build windows

package main

// rp_keepwarm_windows.go: `keepwarm-quota-value` (cli.py branch;
// cache_policy.keepwarm_quota_value_summary, keepwarm_spend_summary,
// _keepwarm_load_meter_samples, _keepwarm_measured_ping_meter,
// _keepwarm_median). Read-only.
//
// Hand-offs: anything the summary would raise (the CLI then prints the
// exception text): a ledger value float() rejects, an unhashable session id,
// a meter sample that is not a JSON object.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// rpKWStatus is row.get("status") when it is one of the ledger's words ("" otherwise).
func rpKWStatus(r jsonObj) string {
	s, _ := dbCacheStatus(r).(string)
	return s
}

// rpKWSpendSummary is cache_policy.keepwarm_spend_summary(days, now, rows); days is
// an int64 or nil (None: every row).
func rpKWSpendSummary(c *dbCtx, rows []jsonObj, days any, now float64) jsonObj {
	cutoff := math.Inf(-1)
	if d, ok := days.(int64); ok {
		cutoff = now - float64(d)*86400.0
	}
	tsOf := func(r jsonObj) float64 {
		f, ok := dbCacheFloatOr0(ptQGet(r, "ts", int64(0)))
		if !ok {
			return 0.0
		}
		return f
	}
	sidOf := func(r jsonObj) any {
		if v := ptQGet(r, "session_id", nil); ptQTruthy(v) {
			return v
		}
		return "unknown"
	}
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch rpKWStatus(r) {
		case "ok", "error", "timeout", "cancelled":
			k := dbCacheTupleKey(sidOf(r), ptQGet(r, "action_id", nil))
			outcomes[k] = append(outcomes[k], tsOf(r))
		}
	}
	type sess struct {
		sid             any
		realized, spend float64
		pings           int64
	}
	var order []*sess
	per := map[string]*sess{}
	session := func(sid any) *sess {
		k := dbCacheHashKey(sid)
		if s, ok := per[k]; ok {
			return s
		}
		s := &sess{sid: sid}
		per[k] = s
		order = append(order, s)
		return s
	}
	spend, realized, orphanUSD := 0.0, 0.0, 0.0
	var pings, okN, errN, toN, realizedN, lossN, orphanN int64
	seenR, seenL := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		ts := tsOf(r)
		if ts < cutoff {
			continue
		}
		st := rpKWStatus(r)
		sid := sidOf(r)
		switch st {
		case "ok", "error", "timeout":
			cost := dbCacheMustFloatOr0(ptQGet(r, "cost_usd", 0.0))
			if cost <= 0 && ptQTruthy(ptQGet(r, "prefix_proxy", nil)) {
				cost = dbCachePingCostEst(c, ptQGet(r, "prefix_proxy", nil), ptQGet(r, "model", nil))
			}
			spend += cost
			pings++
			if p, ok := ptQGet(r, "proof", nil).(bool); ok && !p {
				lossN++
			}
			switch st {
			case "ok":
				okN++
			case "error":
				errN++
			default:
				toN++
			}
			s := session(sid)
			s.spend += cost
			s.pings++
		case "firing":
			k := dbCacheTupleKey(sid, ptQGet(r, "action_id", nil))
			sib := outcomes[k]
			claimed := false
			for i, at := range sib {
				if at >= ts-0.001 {
					outcomes[k] = append(sib[:i:i], sib[i+1:]...)
					claimed = true
					break
				}
			}
			if !claimed {
				est := dbCacheMustFloatOr0(ptQGet(r, "est_cost_usd", 0.0))
				spend += est
				pings++
				errN++
				orphanN++
				orphanUSD += est
				s := session(sid)
				s.spend += est
				s.pings++
			}
		case "realized", "loss":
			seen := seenR
			if st == "loss" {
				seen = seenL
			}
			if key := ptQGet(r, "pause_key", nil); key != nil {
				h := dbCacheHashKey(key)
				if seen[h] {
					continue
				}
				seen[h] = true
			}
			if st == "realized" {
				v := dbCacheMustFloatOr0(ptQGet(r, "realized_usd", 0.0))
				realized += v
				realizedN++
				session(sid).realized += v
			} else {
				lossN++
			}
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].realized > order[j].realized })
	if len(order) > 5 {
		order = order[:5]
	}
	top := []any{}
	for _, s := range order {
		top = append(top, jsonObj{{"session_id", s.sid}, {"realized_usd", s.realized}, {"spend_usd", s.spend}, {"pings", s.pings}})
	}
	r6 := func(f float64) float64 {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			ptQFail("keep-warm spend that is not finite")
		}
		return pyRoundN(pyFl(f), 6).f
	}
	return jsonObj{
		{"spend_usd", r6(spend)},
		{"realized_usd", r6(realized)},
		{"net_usd", r6(realized - spend)},
		{"pings", pings},
		{"ok_count", okN},
		{"error_count", errN},
		{"timeout_count", toN},
		{"realized_count", realizedN},
		{"loss_count", lossN},
		{"orphan_firing_count", orphanN},
		{"orphan_firing_usd", r6(orphanUSD)},
		{"top_sessions", top},
		{"period_days", days},
	}
}

// rpPySplitlines is str.splitlines() of text already read with universal newlines.
func rpPySplitlines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '\n', '\r', '\v', '\f', 0x1C, 0x1D, 0x1E, 0x85, 0x2028, 0x2029:
			return true
		}
		return false
	})
}

// rpKWMeterSamples is _keepwarm_load_meter_samples(): every line json.loads accepts.
func rpKWMeterSamples(c *dbCtx) []any {
	b, err := os.ReadFile(filepath.Join(c.SnapshotDir, "keepwarm_meter_samples.jsonl"))
	if err != nil || !utf8.Valid(b) {
		return nil
	}
	var rows []any
	for _, line := range rpPySplitlines(dbCacheUniversalNewlines(string(b))) {
		line = rpPyStrip(line)
		if line == "" {
			continue
		}
		v, err := jsonLoads(line)
		if err == errPyJSONUnsure {
			ptQFail("meter sample JSON this port cannot judge")
		}
		if err == nil {
			rows = append(rows, v)
		}
	}
	return rows
}

// rpKWPyNumber reports isinstance(v, (int, float)) and returns float(v).
func rpKWPyNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string, nil:
		return 0, false
	}
	n, ok := ptQNumOf(v)
	if !ok {
		return 0, false
	}
	return n.float(), true
}

// rpKWMeasuredPingMeter is _keepwarm_measured_ping_meter(samples, window).
func rpKWMeasuredPingMeter(samples []any, window string) jsonObj {
	var deltas []float64
	for _, s := range samples {
		d, ok := s.(jsonObj)
		if !ok {
			ptQFail("meter sample that is not a dict") // AttributeError
		}
		if st, _ := ptQGet(d, "status", nil).(string); st != "ok" {
			continue
		}
		b, okB := rpKWPyNumber(ptQGet(d, window+"_before", nil))
		a, okA := rpKWPyNumber(ptQGet(d, window+"_after", nil))
		if !okB || !okA {
			continue
		}
		if x := a - b; !(x < 0) {
			deltas = append(deltas, x)
		}
	}
	var vals []float64
	for _, v := range deltas {
		if v == v {
			vals = append(vals, v)
		}
	}
	sort.Float64s(vals)
	var median any
	if n := len(vals); n > 0 {
		if n%2 == 1 {
			median = vals[n/2]
		} else {
			median = (vals[n/2-1] + vals[n/2]) / 2.0
		}
	}
	return jsonObj{{"n", int64(len(deltas))}, {"median_pct", median}}
}

// rpKWQuotaValue is keepwarm_quota_value_summary(days) with every input read here.
func rpKWQuotaValue(c *dbCtx, days int64, now float64) jsonObj {
	rows := dbCacheLedgerRows(c)
	ds := rpKWSpendSummary(c, rows, days, now)
	return rpKWQuotaValueFrom(c, days, now, ds, rpKWMeterSamples(c))
}

// rpKWQuotaValueFrom is keepwarm_quota_value_summary(days, now, dollar_summary=ds,
// meter_samples=samples); the meters are read here.
func rpKWQuotaValueFrom(c *dbCtx, days int64, now float64, ds jsonObj, samples []any) jsonObj {
	m := dbRunwayReadMeters(c, now)

	spend := rpNum(rpIdx(ds, "spend_usd")).float()
	realized := rpNum(rpIdx(ds, "realized_usd")).float()
	okPings := colPyInt(rpIdx(ds, "ok_count"))
	realizedN := colPyInt(rpIdx(ds, "realized_count"))
	var ratio any
	ratioF := 0.0
	if spend > 0 {
		ratioF = realized / spend
		ratio = ratioF
	}
	sd := rpKWMeasuredPingMeter(samples, "sd")
	fh := rpKWMeasuredPingMeter(samples, "fh")
	confidence, verdict := "insufficient-data", "insufficient-data"
	if okPings > 0 || realizedN > 0 {
		confidence = "modeled"
		if colPyInt(rpIdx(sd, "n")) >= 5 {
			confidence = "measured-spend"
		}
		switch {
		case ratio == nil:
			verdict = "quota-neutral"
			if realized > 0 {
				verdict = "quota-positive"
			}
		case ratioF > 1.0:
			verdict = "quota-positive"
		case ratioF < 1.0:
			verdict = "quota-negative"
		default:
			verdict = "quota-neutral"
		}
	}
	rec := "The saved side is modeled using API rates; observed meter movement may include other activity."
	if verdict == "insufficient-data" {
		rec = "Keep-warm quota impact is not yet measurable."
	}
	if ratio != nil {
		ratio = pyRoundN(pyFl(ratioF), 4).f
	}
	r6 := func(f float64) float64 { return pyRoundN(pyFl(f), 6).f }
	return jsonObj{
		{"currency", "rate-limit-quota"},
		{"period_days", days},
		{"meters", jsonObj{{"available", m.available}, {"five_hour_pct", m.fh}, {"seven_day_pct", m.sd},
			{"stale", m.stale}, {"age_s", m.age}}},
		{"modeled", jsonObj{{"spend_usd", r6(spend)}, {"realized_usd", r6(realized)}, {"ratio", ratio},
			{"net_usd", r6(realized - spend)}, {"ok_pings", okPings}, {"realized_count", realizedN}}},
		{"measured", jsonObj{{"seven_day", sd}, {"five_hour", fh}}},
		{"confidence", confidence},
		{"verdict", verdict},
		{"recommendation", rec},
		{"gate_changed", false},
	}
}

func runKeepwarmQuotaValue(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := containsStr(args, "--json")
		c := rpDbCtx()
		defer c.close()
		var qv jsonObj
		func() {
			defer dbGuard(dbCacheGuard)
			qv = rpKWQuotaValue(c, 7, dbEpoch(time.Now()))
		}()
		if asJSON {
			o.P(jsonDumps(qv, true, false))
			return 0
		}
		mt := rpIdx(qv, "meters")
		md := rpIdx(qv, "modeled")
		meas := rpIdx(rpIdx(qv, "measured"), "seven_day")
		meter := "unavailable"
		fh, sd := rpIdx(mt, "five_hour_pct"), rpIdx(mt, "seven_day_pct")
		if fh != nil && sd != nil {
			meter = "5h=" + rpF(fh, ".0f") + "%  7d=" + rpF(sd, ".0f") + "%"
			if ptQTruthy(rpIdx(mt, "stale")) {
				meter += "  (STALE)"
			}
		}
		o.P("[Token Optimizer] keep-warm subscription quota-value (7d):")
		o.P("  currency: rate-limit quota (the right currency on subscription)")
		o.P("  meters: " + meter)
		o.P("  verdict: " + rpStr(rpIdx(qv, "verdict")) + "  (confidence: " + rpStr(rpIdx(qv, "confidence")) + ")")
		ratio := "n/a"
		if r := rpIdx(md, "ratio"); r != nil {
			ratio = rpF(r, ".1f") + "x"
		}
		o.P("  modeled: " + rpStr(rpIdx(md, "ok_pings")) + " ok pings, " + rpStr(rpIdx(md, "realized_count")) +
			" realized; saved/spent ratio (dollar-proxy) " + ratio)
		if med := rpIdx(meas, "median_pct"); med != nil {
			o.P("  measured: per-ping 7d-meter ~" + rpF(med, ".3f") + " pct-pts (n=" + rpStr(rpIdx(meas, "n")) + ")")
		} else {
			o.P("  measured: no completed-ping meter samples yet (n=" + rpStr(rpIdx(meas, "n")) + ")")
		}
		o.P("  gate changed: " + rpStr(rpIdx(qv, "gate_changed")) + "  (subscription stays hard-off)")
		o.P("  -> " + rpStr(rpIdx(qv, "recommendation")))
		return 0
	})
}
