package dashui

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type session struct {
	Topic, Meta, Cost, Path string
	Turns                   []item
}
type day struct {
	Key, Label, Count, Cost string
	Amount                  float64
	Sessions                []session
	Models                  map[string]float64
}
type column struct{ Key, Label, X, Y, Width, Height string }
type window struct {
	ID, Label, Cost, Hint, First, Last, Count string
	Columns                                   []column
	Models                                    []meter
}

func total(days []day) float64 {
	var x float64
	for _, d := range days {
		x += d.Amount
	}
	return x
}
func points(a []float64) string {
	if len(a) < 2 {
		return ""
	}
	hi := max(1., a[0])
	for _, v := range a {
		hi = max(hi, v)
	}
	var b strings.Builder
	for i, v := range a {
		fmt.Fprintf(&b, "%.2f,%.2f ", 100*float64(i)/float64(len(a)-1), 29-27*v/hi)
	}
	return b.String()
}
func turns(d obj, key string) (out []item) {
	a, _ := pyx.DictGetOr(sub(d, "session_turns"), key, nil).([]any)
	for _, v := range a {
		r, _ := v.(obj)
		var tools []string
		for _, t := range list(r, "tools_used") {
			tools = append(tools, fmt.Sprint(t))
		}
		out = append(out, item{join("#"+str(r, "turn_index"), str(r, "model"), strings.Join(tools, ", ")), join("Input "+qty(num(r, "input_tokens")), "output "+qty(num(r, "output_tokens")), "cache read "+qty(num(r, "cache_read")), "cache write "+qty(num(r, "cache_creation")), "gap "+f(num(r, "gap_since_prev_seconds", "gap_seconds"))+" s"), money(num(r, "cost_usd")), ""})
	}
	return
}
func (p *page) history(d obj, anchor time.Time) {
	t := sub(d, "trends")
	byDate := map[string]obj{}
	p.Loaded = int(min(100000, zero(num(t, "period_days"))))
	if p.Loaded <= 0 {
		p.Loaded = 30
	}
	for _, r := range rows(t, "daily") {
		key := str(r, "date")
		byDate[key] = r
		if day, e := time.Parse(time.DateOnly, key); e == nil {
			p.Loaded = max(p.Loaded, int(anchor.Sub(day).Hours()/24)+1)
		}
	}
	var scores []float64
	used := map[string]bool{}
	for i := 0; i < p.Loaded; i++ {
		dt := anchor.AddDate(0, 0, -i)
		key := dt.Format(time.DateOnly)
		r := byDate[key]
		cost := num(r, "total_cost_usd")
		if r == nil && len(byDate) > 0 {
			cost = 0
		}
		a := day{Key: key, Label: dt.Format("Jan 2, 2006"), Amount: cost, Count: or(str(r, "sessions"), "0"), Cost: money(cost), Models: map[string]float64{}}
		if v := num(r, "avg_quality_score"); v >= 0 && i < 30 {
			scores = append([]float64{v}, scores...)
		}
		for _, x := range rows(r, "session_details") {
			sid := str(x, "session_key")
			q := f(num(x, "quality_score"))
			if get(x, "quality_measured") == false {
				q = "—"
			}
			s := session{Topic: or(str(x, "topic", "slug", "project", "session_key"), "Session"), Cost: money(num(x, "cost_usd")), Path: str(x, "jsonl_path"), Meta: join(str(x, "model"), f(num(x, "duration_minutes"))+" min", "Cache hit rate "+pct(100*num(x, "cache_hit_rate")), "Quality "+q)}
			if !used[sid] {
				s.Turns = turns(d, sid)
				used[sid] = len(s.Turns) > 0
			}
			a.Sessions = append(a.Sessions, s)
			models := sub(x, "model_costs")
			if len(models) > 0 {
				for _, kv := range models {
					a.Models[kv.K] += zero(n(kv.V))
				}
			} else {
				name := str(x, "model")
				if num(x, "model_count") > 1 {
					name = "Multiple models"
				}
				a.Models[or(name, "Unknown model")] += zero(num(x, "cost_usd"))
			}
		}
		p.Days = append(p.Days, a)
	}
	p.QualityTrend = points(scores)
	for _, size := range []int{7, 14, 30, 90, 180, 0} {
		if size > p.Loaded {
			continue
		}
		id := strconv.Itoa(size)
		if size == 0 {
			id = "all"
			size = p.Loaded
		}
		days := p.Days[:size]
		sum := total(days)
		w := window{ID: id, Label: id + " d", First: days[size-1].Key, Last: days[0].Key, Cost: money(sum)}
		if id == "all" {
			w.Label = "All"
		}
		if size == 30 {
			if saved := num(d, "savings.savings_headline.usd_30d"); saved >= 0 {
				w.Hint = "Saved " + money(saved) + " of " + money(sum+saved)
			} else if saved < 0 {
				w.Hint = "Net cost " + money(-saved)
			}
		}
		models := map[string]float64{}
		peak := .01
		count := 0
		for _, r := range days {
			peak = max(peak, zero(r.Amount))
			count += int(zero(n(r.Count)))
			for k, v := range r.Models {
				models[k] += v
			}
		}
		w.Count = strconv.Itoa(count)
		for name, v := range models {
			if v > 0 && sum > 0 {
				m := bar(name, 100*v/sum, "")
				m.Value = money(v) + " · " + m.Value
				w.Models = append(w.Models, m)
			}
		}
		sort.Slice(w.Models, func(i, j int) bool {
			a, b := w.Models[i], w.Models[j]
			if models[a.Label] == models[b.Label] {
				return a.Label < b.Label
			}
			return models[a.Label] > models[b.Label]
		})
		offset := 0.
		for i, m := range w.Models {
			width := 100 * models[m.Label] / sum
			w.Models[i].Offset = fmt.Sprintf("%.4f%%", offset)
			w.Models[i].Width = fmt.Sprintf("%.4f", width)
			offset += width
		}
		step := 1000 / float64(size)
		for i := size - 1; i >= 0; i-- {
			r := days[i]
			h := max(1., zero(r.Amount)*150/peak)
			w.Columns = append(w.Columns, column{r.Key, r.Label + " · " + r.Cost, fmt.Sprintf("%.3f", float64(size-1-i)*step), f(155 - h), fmt.Sprintf("%.3f", step*.77), f(h)})
		}
		p.Windows = append(p.Windows, w)
	}
	hit := num(t, "lifetime.cache_read")
	den := hit + num(t, "lifetime.cache_write") + num(t, "lifetime.fresh_input")
	rate := math.NaN()
	if den > 0 {
		rate = 100 * hit / den
	}
	p.Lifetime = join(money(num(t, "lifetime.cost_usd")), f(num(t, "lifetime.sessions"))+" sessions", pct(rate)+" cache hit rate")
	if share := num(d, "coach.subagent_costs.pct_of_spend"); share >= 0 {
		p.AgentShare = pct(share) + " of recent spend"
	} else if sum := num(t, "total_cost_usd"); sum > 0 {
		p.AgentShare = pct(100*num(d, "coach.subagent_costs.agents_total_usd")/sum) + " of spend"
	}
	agents := rows(d, "coach.subagent_costs.agents")
	if len(agents) == 0 {
		agents = rows(d, "coach.subagent_costs.top_subagents")
	}
	for _, r := range agents {
		p.Agents = append(p.Agents, item{str(r, "description", "name"), join(str(r, "model"), str(r, "calls", "count")+" calls"), money(num(r, "cost_usd")), ""})
	}
	for _, r := range rows(d, "coach.costly_prompts") {
		p.Prompts = append(p.Prompts, item{str(r, "text", "topic"), join(str(r, "session_key", "session_id", "session"), str(r, "timestamp"), str(r, "model")), money(num(r, "cost_usd")), ""})
	}
	tokens := sub(d, "savings.token_headline")
	p.TokenTotal = qty(num(tokens, "total_tokens"))
	for i, k := range strings.Fields("context_removed_tokens output_not_generated_tokens reload_avoided_tokens") {
		p.Ledger = append(p.Ledger, item{[]string{"Context removed", "Output avoided", "Reloads avoided"}[i], "", qty(num(tokens, k)), ""})
	}
	var trend []float64
	for _, r := range rows(t, "first_call_context.months") {
		if x := num(r, "median"); !math.IsNaN(x) {
			trend = append(trend, x)
			p.Context = join(qty(x)+" tokens", str(r, "month"))
		}
	}
	p.Trend = points(trend)
}
