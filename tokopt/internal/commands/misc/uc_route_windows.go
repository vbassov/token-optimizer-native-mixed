//go:build windows

package cmdmisc

// uc_route_windows.go: `tokopt route --task "..." [--json]`, pricing._cmd_route
// over routing_advisor.recommend with the "claude" platform row (the only host
// of this fork).

import (
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	ucHardSignals = []string{"security", "auth", "authentication", "authorization", "oauth", "crypto",
		"credential", "credentials", "production", "migrate", "migration", "migrating",
		"schema change", "architecture", "redesign", "concurrent", "concurrency",
		"deadlock", "race condition", "payment", "payments", "billing", "irreversible",
		"data loss", "delete all", "drop table", "refactor across", "multi-file",
		"distributed", "rollout", "backfill"}
	ucEasySignals = []string{"typo", "rename", "one-liner", "one liner", "single file", "single-file",
		"format", "reformat", "lint", "list", "count", "summarize", "summary",
		"grep", "print", "echo", "comment", "docstring", "readme"}
	ucCodeSignals      = []string{"code", "function", "class", "bug", "refactor", "implement", "test", "compile", "api"}
	ucReasoningSignals = []string{"why", "analyze", "design", "trade-off", "tradeoff", "compare", "evaluate", "plan", "prove"}

	ucEfforts = []string{"minimal", "low", "medium", "high", "xhigh"}
)

// ucWordRune is Python's \w for str patterns.
func ucWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// ucHits counts the signals found as whole words (`\bsignal\b`; Go's \b is
// ASCII only, so the boundaries are checked by hand).
func ucHits(text string, signals []string) (n int) {
	for _, s := range signals {
		for from := 0; ; {
			i := strings.Index(text[from:], s)
			if i < 0 {
				break
			}
			start, end := from+i, from+i+len(s)
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			after, _ := utf8.DecodeRuneInString(text[end:])
			if (start == 0 || !ucWordRune(before)) && (end == len(text) || !ucWordRune(after)) {
				n++
				break
			}
			from = start + 1
		}
	}
	return n
}

// ucRoute is routing_advisor.recommend(task, "claude").
func ucRoute(task string) pyx.JsonObj {
	if r := []rune(task); len(r) > 8192 {
		task = string(r[:8192])
	}
	text := strings.ToLower(strings.ReplaceAll(task, "İ", "i̇")) // str.lower of U+0130

	hard, easy := ucHits(text, ucHardSignals), ucHits(text, ucEasySignals)
	length := utf8.RuneCountInString(text)
	steps := strings.Count(text, "\n") + strings.Count(text, ". ") + strings.Count(text, "; ")
	if length < 80 && hard == 0 {
		easy++
	}
	if length > 400 || steps >= 3 {
		hard++
	}
	sig, lead := "standard", max(easy-hard, hard-easy)
	if hard >= 1 && hard >= easy {
		sig, lead = "hard", hard-easy
	} else if easy >= 2 && hard == 0 {
		sig, lead = "easy", easy
	}
	conf := "low"
	if lead >= 2 {
		conf = "high"
	}

	cat := "simple"
	if r, c := ucHits(text, ucReasoningSignals), ucHits(text, ucCodeSignals); r != 0 || c != 0 {
		cat = "code"
		if r > c {
			cat = "reasoning"
		}
	}

	effective := sig
	if conf == "low" && sig == "easy" { // an uncertain "easy" is promoted
		effective = "standard"
	}
	tier, model, rank := "mid", "sonnet", 2
	switch effective {
	case "easy":
		tier, model, rank = "budget", "haiku", 1
	case "hard":
		tier, model, rank = "capable", "opus", 3
	}
	minTier, minEffort := tier, ucEfforts[rank]
	if effective != "easy" && cat != "simple" {
		rank = min(rank+1, len(ucEfforts)-1)
	}
	effort := ucEfforts[rank]
	return pyx.JsonObj{
		{K: "significance", V: sig}, {K: "confidence", V: conf}, {K: "category", V: cat}, {K: "tier", V: tier},
		{K: "model", V: model}, {K: "effort", V: effort}, {K: "effort_kind", V: "native"}, {K: "effort_knob", V: "effort level"},
		{K: "floor", V: pyx.JsonObj{{K: "min_tier", V: minTier}, {K: "min_effort", V: minEffort}}},
		{K: "why", V: sig + " task (" + conf + " confidence, " + cat + ") -> " + tier + " model at " + effort + " effort"},
	}
}

// ucRouteTask picks the task text out of the arguments as _cmd_route does.
func ucRouteTask(args []string) string {
	for i, a := range args {
		if a == "--task" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
	}
	for i := len(args) - 1; i >= 0; i-- {
		if rest, ok := strings.CutPrefix(args[i], "--task="); ok {
			return rest
		}
	}
	var words []string
	for _, a := range args {
		if a != "--json" {
			words = append(words, a)
		}
	}
	return strings.Join(words, " ")
}

func RunRoute(args []string) int {
	rec := ucRoute(ucRouteTask(args))
	out := checkpoint.PtTextStdout(os.Stdout)
	if settings.ContainsStr(args, "--json") {
		_, _ = io.WriteString(out, pyx.JsonDumps(rec, true, false)+"\n")
		return 0
	}
	get := func(k string) string { v, _ := pyx.JsonObjGet(rec, k); s, _ := v.(string); return s }
	_, _ = io.WriteString(out, "  model:  "+get("model")+"\n  effort: "+get("effort")+"  ("+get("effort_knob")+
		")\n  why:    "+get("why")+"\n")
	return 0
}
