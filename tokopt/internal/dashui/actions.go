package dashui

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type fix struct {
	item
	Dollars, Tokens float64
}
type control struct {
	Name, Kind, Label, Description, Hint string
	Enabled, Locked                      bool
}

var tokenEstimate = regexp.MustCompile(`(?i)~?([0-9,]+)\s*tokens`)
var task = regexp.MustCompile(`(?m)^-\s+\[ \]\s+(.+)((?:\n[ \t]+[^\n]*)*)`)

func (p *page) add(title, detail, command string, cost, tokens float64) {
	cost, tokens = zero(cost), zero(tokens)
	if title == "" || cost < 0 || cost > 0 && cost < .01 || cost == 0 && tokens > 0 && tokens < 100 {
		return
	}
	value := "Por evaluar"
	if cost > 0 {
		value = money(cost)
	} else if tokens > 0 {
		value = qty(tokens) + " tokens"
	}
	p.Fixes = append(p.Fixes, fix{item{title, detail, value, command}, cost, tokens})
}
func (p *page) actions(d obj) {
	s := sub(d, "savings")
	if x := num(s, "model_routing.potential_cost_usd"); x > 0 {
		p.add("Revisar la elección de modelo", "Evalúa tareas compatibles con "+or(str(s, "model_routing.target_model"), "un modelo más ligero"), "", x, 0)
	}
	if x := num(s, "stale_reads_reclaimable.tokens"); x > 0 {
		p.add("Reutilizar lecturas recientes", "Comprueba los cambios antes de volver a leer archivos.", "", num(s, "stale_reads_reclaimable.cost_usd"), x)
	}
	if x := num(d, "cache_health.avoidable_behavioral_usd"); x > 0 {
		p.add("Revisar reconstrucciones de caché", "Agrupa las tareas relacionadas.", "", x, 0)
	}
	if x := num(s, "output_waste.avoidable_writes"); x > 0 {
		p.add("Evitar escrituras completas", "Usa ediciones puntuales en "+f(x)+" escrituras.", "", num(s, "output_waste.cost_saved_usd"), num(s, "output_waste.tokens_saved"))
	}
	for _, r := range rows(d, "coach.usage_recommendations.items") {
		if get(r, "enough_data") != false && str(r, "direction") != "keep" {
			p.add(str(r, "headline"), join(str(r, "reason"), str(r, "tradeoff")), str(r, "command"), num(r, "numbers.net_usd"), 0)
		}
	}
	for _, r := range rows(d, "coach.patterns_bad") {
		p.add(str(r, "name"), join(str(r, "detail"), str(r, "fix")), "", num(r, "cost_usd"), num(r, "tokens"))
	}
	plan, _, _ := strings.Cut(str(d, "plan"), "## Projected")
	for _, m := range task.FindAllStringSubmatch(plan, -1) {
		title, desc, _ := strings.Cut(strings.ReplaceAll(m[1], "**", ""), ":")
		desc = strings.TrimSpace(desc + " " + strings.TrimSpace(m[2]))
		var tokens float64
		for _, match := range tokenEstimate.FindAllStringSubmatch(m[0], -1) {
			tokens = max(tokens, zero(n(strings.ReplaceAll(match[1], ",", ""))))
		}
		p.add(title, desc, "", 0, tokens)
	}
	sort.SliceStable(p.Fixes, func(i, j int) bool {
		a, b := p.Fixes[i], p.Fixes[j]
		if a.Dollars == b.Dollars {
			return a.Tokens > b.Tokens
		}
		return a.Dollars > b.Dollars
	})
	total := num(d, "snapshot.totals.estimated_total")
	for _, kv := range sub(d, "snapshot.components") {
		r, _ := kv.V.(obj)
		if x := num(r, "tokens"); x > 0 && total > 0 {
			m := bar(strings.ReplaceAll(kv.K, "_", " "), 100*x/total, "")
			m.Value = qty(x) + " tokens"
			p.Overhead = append(p.Overhead, m)
		}
	}
	for _, kv := range sub(d, "manage.v5_features") {
		r, _ := kv.V.(obj)
		p.Controls = append(p.Controls, control{kv.K, "feature", or(str(r, "label"), kv.K), join(str(r, "what"), str(r, "risk")), str(r, "source"), get(r, "enabled") == true, str(r, "source") == "env"})
	}
	last := map[string]string{}
	for _, day := range rows(d, "trends.daily") {
		for _, kv := range sub(day, "skills_used") {
			if n(kv.V) > 0 {
				last[kv.K] = max(last[kv.K], str(day, "date"))
			}
		}
	}
	seen := map[string]bool{}
	skills := map[string]string{}
	for i, path := range strings.Fields("skills.active skills.archived mcp_servers.active mcp_servers.disabled") {
		for _, r := range rows(d, "manage."+path) {
			name := str(r, "name")
			c := control{Name: name, Label: name, Kind: "MCP", Hint: "settings.json", Enabled: i%2 == 0}
			if i < 2 {
				c.Kind = "Skill"
				alias := str(r, "skill_name", "name")
				skills[name] = qty(num(r, "tokens"))
				skills[alias] = skills[name]
				c.Hint = join(skills[name]+" tokens", "Último uso "+or(max(last[name], last[alias]), "sin registrar"))
				c.Description = str(r, "description")
			} else {
				seen[name] = true
			}
			p.Resources = append(p.Resources, c)
		}
	}
	for _, v := range list(d, "trends.skills.never_used") {
		name := fmt.Sprint(v)
		p.Unused = append(p.Unused, item{name, "", or(skills[name], "—") + " tokens", ""})
	}
	mcp := sub(d, "snapshot.components.mcp_tools")
	for _, v := range list(mcp, "server_names") {
		name := fmt.Sprint(v)
		if seen[name] {
			continue
		}
		var origins []string
		for _, k := range []string{"server_sources", "server_scopes"} {
			if val := pyx.DictGetOr(sub(mcp, k), name, nil); val != nil {
				origins = append(origins, strings.Trim(fmt.Sprint(val), "[]"))
			}
		}
		p.Resources = append(p.Resources, control{Name: name, Label: name, Kind: "MCP", Hint: join(origins...), Locked: true, Enabled: true})
	}
	for _, kv := range sub(d, "hooks") {
		r, _ := kv.V.(obj)
		if len(r) == 0 {
			continue
		}
		status, cmd := "Instalar", str(r, "install_cmd")
		if get(r, "installed") == true {
			status, cmd = "Desinstalar", str(r, "uninstall_cmd")
		} else if get(r, "partial") == true {
			status = "Completar instalación"
		}
		p.Hooks = append(p.Hooks, item{or(str(r, "label"), kv.K), str(r, "description", "detail"), status, cmd})
	}
	if str(d, "archive_replacement_check.status") == "warning" {
		p.Warnings = append(p.Warnings, or(str(d, "archive_replacement_check.message"), "Archivo de herramientas sin aplicar"))
	}
	for _, r := range rows(d, "feature_health.features") {
		if get(r, "warning") == true {
			p.Warnings = append(p.Warnings, join(str(r, "label", "feature"), or(str(r, "message"), "Sin actividad reciente")))
		}
	}
	if x := num(s, "hook_skips.total", "hook_skips.count", "hook_skips"); x > 0 {
		p.Warnings = append(p.Warnings, "Hooks fuera de tiempo · "+f(x))
	}
	coverage := num(d, "trends.cost_coverage_pct")
	p.Coverage = "Cobertura de precios " + pct(coverage)
	if coverage < 100 {
		p.Warnings = append(p.Warnings, "Hay tokens sin precio. El gasto puede estar infravalorado.")
	}
}
