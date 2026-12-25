// Package dashui renders the local dashboard without a browser-side snapshot.
package dashui

import (
	"context"
	_ "embed"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

//go:generate go run github.com/a-h/templ/cmd/templ@v0.3.1118 generate

//go:embed dbassets/dashboard.css
var css string

//go:embed dbassets/dash.js
var script string

var icons = map[string]string{
	"home":     "M3 10l9-7 9 7v10h-6v-7H9v7H3Z",
	"spend":    "M4 20V9m8 11V4m8 16v-7",
	"fix":      "M14 6a5 5 0 0 0-6 6L3 17a3 3 0 0 0 4 4l6-6a6 6 0 0 0 7-7l-4 4-4-4 4-4Z",
	"settings": "M4 7h4m4 0h8M4 17h8m4 0h4M8 4h4v6H8zM12 14h4v6h-4z",
	"moon":     "M20 15A9 9 0 0 1 9 3a9 9 0 1 0 11 12Z",
	"sun":      "M17 12a5 5 0 1 1-10 0 5 5 0 1 1 10 0M12 2v2m0 16v2M2 12h2m16 0h2M5 5l1 1m12 12 1 1M5 19l1-1M18 6l1-1",
	"refresh":  "M20 4v6h-6M4 20v-6h6M20 10A8 8 0 0 0 5 7M4 14a8 8 0 0 0 15 3",
	"arrow":    "M4 12h16m-6-6 6 6-6 6", "next": "M9 5l7 7-7 7", "close": "M6 6l12 12M18 6 6 18",
	"clock":  "M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M12 7v5l4 2",
	"layers": "M3 6l9-4 9 4-9 4zM3 11l9 4 9-4M3 16l9 4 9-4",
	"save":   "M3 7l6 6 4-4 8 8m-6 0h6v-6", "cash": "M12 3v18M17 7c0-4-10-4-10 1s10 3 10 8c0 4-10 4-10 1",
	"folder": "M3 6h7l2 2h9v12H3Z", "copy": "M9 9h11v12H9ZM15 6V3H4v12h2",
	"check": "M4 12l5 5L20 6", "pulse": "M2 12h5l3-8 4 16 3-8h5", "bolt": "M14 2 4 14h7l-1 8 10-12h-7Z",
	"calendar": "M3 5h18v16H3zM7 3v4m10-4v4M3 10h18", "terminal": "M4 5l7 7-7 7m10 0h6",
	"info": "M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M12 11v5m0-9v.3",
}

type obj = pyx.Dict

func get(d obj, path string) any {
	var v any = d
	for _, k := range strings.Split(path, ".") {
		o, _ := v.(obj)
		v = pyx.DictGetOr(o, k, nil)
	}
	return v
}
func sub(d obj, k string) obj    { o, _ := get(d, k).(obj); return o }
func list(d obj, k string) []any { a, _ := get(d, k).([]any); return a }
func rows(d obj, k string) (out []obj) {
	for _, v := range list(d, k) {
		if o, ok := v.(obj); ok {
			out = append(out, o)
		}
	}
	return
}
func str(d obj, keys ...string) string {
	for _, k := range keys {
		if v := get(d, k); v != nil && fmt.Sprint(v) != "" {
			return fmt.Sprint(v)
		}
	}
	return ""
}
func n(v any) float64 {
	x, e := strconv.ParseFloat(fmt.Sprint(v), 64)
	if e != nil || math.IsInf(x, 0) {
		return math.NaN()
	}
	return x
}
func num(d obj, k ...string) float64 { return n(str(d, k...)) }
func zero(x float64) float64 {
	if math.IsNaN(x) {
		return 0
	}
	return x
}
func f(x float64) string {
	if math.IsNaN(x) {
		return "—"
	}
	return fmt.Sprintf("%.0f", x)
}
func pct(x float64) string {
	if math.IsNaN(x) {
		return "—"
	}
	return f(x) + "%"
}
func money(x float64) string {
	if math.IsNaN(x) {
		return "—"
	}
	if x > 0 && x < 0.01 {
		return "<$0.01"
	}
	if x <= -0.005 {
		return fmt.Sprintf("-$%.2f", -x)
	}
	return fmt.Sprintf("$%.2f", math.Abs(x))
}
func qty(x float64) string {
	if x >= 1e6 {
		return fmt.Sprintf("%.1f M", x/1e6)
	}
	if x >= 1000 {
		return fmt.Sprintf("%.1f k", x/1000)
	}
	return f(x)
}
func or(s, t string) string {
	if s != "" {
		return s
	}
	return t
}
func join(a ...string) string {
	var parts []string
	for _, s := range a {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}
func clamp(x float64) float64 { return min(100, max(0, zero(x))) }
func date(t time.Time) string {
	return t.Format("Jan 2")
}

type item struct{ Title, Detail, Value, Command string }
type meter struct{ Label, Value, Width, Key, Offset string }

func bar(label string, x float64, key string) meter {
	return meter{label, pct(x), f(clamp(x)), key, ""}
}

type tab struct{ ID, Icon, Label, Hint string }
type page struct {
	Version, Generated, Date, Fonts, Summary                          string
	Tabs                                                              []tab
	Stats                                                             []item
	Gain, Grade, Score, Arc, Color, Drag, Waste, Weekly, QualityTrend string
	Meters, Signals, Overhead                                         []meter
	Running, Agents, Prompts, Ledger, Unused, Hooks                   []item
	Stale                                                             bool
	Windows                                                           []window
	Days                                                              []day
	Loaded                                                            int
	Lifetime, AgentShare, TokenTotal, Context, Trend, Coverage        string
	Fixes                                                             []fix
	Controls, Resources                                               []control
	Warnings                                                          []string
}

func build(d obj) page {
	p := page{Version: str(d, "version"), Generated: str(d, "generated_at")}
	anchor, err := time.Parse("2006-01-02", strings.Split(p.Generated, "T")[0])
	if err != nil {
		anchor = time.Now().UTC()
	}
	p.Date = anchor.Format("2006-01-02")
	p.Generated = strings.ReplaceAll(strings.Split(p.Generated, ".")[0], "T", " ")
	p.history(d, anchor)
	s, q := sub(d, "savings"), sub(d, "quality")
	saved := num(s, "overall_headline.usd", "since_install.total_usd", "counted_headline.usd")
	gain := num(s, "capacity_gain.pct")
	if spent := num(s, "since_install.spend_usd"); spent > 0 && !math.IsNaN(saved) {
		gain = 100 * saved / spent
	}
	hours, extra := "No estimate available", "—"
	if !math.IsNaN(gain) {
		p.Gain = fmt.Sprintf("%.6f", gain)
		hours = "≈ " + f(168*gain/100) + " extra hours per week"
		extra = "+" + pct(gain)
		if gain < 0 { // a net loss: the plugin cost more than it saved
			hours = "≈ " + f(-168*gain/100) + " fewer hours per week"
			extra = "-" + pct(-gain)
		}
	}
	cost := func(i int) float64 {
		if i >= len(p.Days) {
			return math.NaN()
		}
		return p.Days[i].Amount
	}
	week := math.NaN()
	if len(p.Days) >= 7 {
		week = total(p.Days[:7])
	}
	p.Stats = []item{
		{"Total saved", money(num(s, "savings_headline.usd_30d")) + " in the last 30 days", money(saved), "save"},
		{"Spent today", "Yesterday " + money(cost(1)), money(cost(0)), "cash"},
		{"Last 7 days", "Daily average " + money(week/7), money(week), "calendar"},
		{"Estimated quota gain", hours, extra, "bolt"},
	}
	score := num(q, "resource_health", "score")
	p.Grade = str(q, "resource_health_grade", "grade")
	if get(q, "measured") == false {
		score = math.NaN()
		p.Grade = ""
	}
	p.Grade = or(p.Grade, "—")
	p.Score = f(score)
	p.Arc = f(clamp(score)*.75) + " 100"
	p.Color = "var(--jade)"
	if score < 70 {
		p.Color = "var(--brick)"
	} else if score < 80 {
		p.Color = "var(--clay)"
	}
	p.Drag = or(str(q, "top_drag.label"), "No issues detected")
	p.Waste = qty(num(q, "breakdown.total_estimated_waste_tokens")) + " tokens wasted (estimated)"
	p.Meters = []meter{bar("Context", num(q, "breakdown.context_fill_degradation.fill_pct", "model_fill_pct"), "context"), bar("Cache hit rate", 100*num(d, "cache_health.overall_cache_hit_rate"), "cache")}
	wins := rows(d, "runway.windows")
	if len(wins) == 0 {
		wins = rows(d, "runway.last_known_windows")
		if len(wins) > 0 {
			p.Weekly = "Last known reading. "
		}
	}
	for i, k := range []string{"five_hour", "seven_day"} {
		used := math.NaN()
		for _, w := range wins {
			if str(w, "key") == k {
				used = num(w, "used_pct")
			}
		}
		p.Meters = append(p.Meters, bar([]string{"5 hours", "Weekly"}[i], used, k))
		if i == 1 && used >= 0 && !math.IsNaN(gain) {
			p.Weekly += "This week · " + pct(used) + " used · without Token Optimizer ≈ " + pct(used*(1+gain/100))
		}
	}
	for i, k := range strings.Fields("context_fill_degradation stale_reads bloated_results duplicates decision_density agent_efficiency") {
		p.Signals = append(p.Signals, bar([]string{"Context", "Repeated reads", "Large results", "Duplicates", "Decision density", "Agent efficiency"}[i], num(q, "signals."+k+".score", "signals."+k), ""))
	}
	for _, r := range rows(d, "health.running_sessions") {
		cmd := ""
		flags := fmt.Sprint(list(r, "flags"))
		if (strings.Contains(flags, "STALE") || strings.Contains(flags, "ZOMBIE")) && !strings.Contains(flags, "DESKTOP") && !strings.Contains(flags, "UNVERIFIED") && !strings.Contains(flags, "ORPHAN") {
			p.Stale = true
			if pid, e := strconv.ParseUint(str(r, "pid"), 10, 32); e == nil && pid > 0 && str(r, "identity") == "" {
				cmd = fmt.Sprintf("Stop-Process -Id %d -Confirm", pid)
			}
		}
		p.Running = append(p.Running, item{"PID " + str(r, "pid"), join(str(r, "started"), str(r, "elapsed_human"), "Idle "+or(str(r, "idle_human"), "—")), join(str(r, "activity.status"), strings.Trim(flags, "[]")), cmd})
	}
	count := strconv.Itoa(len(p.Running)) + " open sessions"
	if len(p.Running) == 1 {
		count = "1 open session"
	}
	p.Tabs = []tab{{"today", "home", "Today", date(anchor) + " · " + count}, {"spend", "spend", "Spend", "Estimates use API rates and exclude unpriced tokens."}, {"fix", "fix", "What to fix", "Start with the changes that could save the most."}, {"settings", "settings", "Settings & Health", "Local settings and tracking coverage."}}
	p.actions(d)
	return p
}

// Shape names what a page on disk holds: SessionStart rebuilds a page of another
// shape. v2: the costliest prompts are redacted before they are cut.
const Shape = "estudio-templ-v2"

// SummaryMarker is consumed by tokopt next, independently of the UI.
const SummaryMarker = `<script type="application/json" id="tokopt-summary">`

func Render(d pyx.Dict, fonts string) (string, error) {
	p := build(d)
	p.Fonts = fonts
	p.Summary = strings.ReplaceAll(pyx.Dumps(pyx.Dict{
		{K: "ok", V: true}, {K: "version", V: p.Version}, {K: "shape", V: Shape},
		{K: "savings", V: sub(d, "savings")}, {K: "runway", V: get(d, "runway")},
		{K: "cache_health", V: pyx.Dict{{K: "overall_cache_hit_rate", V: get(d, "cache_health.overall_cache_hit_rate")}}},
	}, true, false), "<", `\u003c`)
	var b strings.Builder
	err := dashboard(p).Render(context.Background(), &b)
	return b.String(), err
}
