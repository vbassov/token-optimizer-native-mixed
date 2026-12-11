//go:build windows

package main

// av_lanes_cli_windows.go: the two plan lanes that are also commands
// (poc_commands): `cold-guard status|pool [--json]`, `cold-guard set MODE`
// (cold_guard.main) and `autocompact-advice [--json]` (autocompact_advice.main).

import (
	"os"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	avColdUsage   = "usage: tokopt cold-guard status [--json] | pool [--json] | set {off,warn,ask}\n"
	avColdLabel   = "Cold-session guard"
	avColdEnvMode = "TOKEN_OPTIMIZER_COLD_GUARD"
)

// avColdMode is cold_guard._mode(facade): the environment, then the setting.
func avColdMode(x *avCtx) string {
	if v := os.Getenv(avColdEnvMode); avIsColdMode(v) {
		return v
	}
	return avColdConfigured(x)
}

// avLane runs a lane command as poc_commands.run does: an exception becomes one
// line and exit 1.
func avLane(x *avCtx, name string, fn func() int) (code int) {
	if class := avCatch(func() { code = fn() }); class != "" {
		x.c.Print("Token Optimizer: " + name + " failed (" + class + ").")
		return 1
	}
	return code
}

func runColdGuard(args []string) int {
	return avRun(args, func(x *avCtx, rest []string) int {
		usage := func() int {
			x.c.Warn(avColdUsage)
			return 2
		}
		if len(rest) == 0 {
			return usage()
		}
		command, rest := rest[0], rest[1:]
		switch command {
		case "set":
			if len(rest) != 1 || !avIsColdMode(rest[0]) {
				return usage()
			}
			return avLane(x, "cold-guard", func() int {
				avColdSetMode(x, rest[0])
				line := avColdLabel + " set to " + rest[0] + "."
				if effective := avColdMode(x); effective != rest[0] {
					line += " The environment overrides it to " + effective + "."
				}
				x.c.Print(line)
				return 0
			})
		case "status", "pool":
			asJSON := false
			for _, a := range rest {
				if a != "--json" {
					return usage()
				}
				asJSON = true
			}
			return avLane(x, "cold-guard", func() int {
				avColdReport(x, command == "status", asJSON)
				return 0
			})
		}
		return usage()
	})
}

// avColdReport is cold_guard.main for status and pool.
func avColdReport(x *avCtx, status, asJSON bool) {
	dbSvEstColdResolve(x.db)
	drops := dbSvCoreCacheDropSavings(x.db, 30)
	events := avIntOr0(pyx.PtQGet(drops, "est_drops", nil))
	dollars := 0.0
	if v := pyx.PtQGet(drops, "cost_saved_usd", nil); pyx.PtQTruthy(v) {
		dollars = avFloatOf(v)
	}
	result := pyx.JsonObj{{K: "days", V: int64(30)}, {K: "events", V: events}, {K: "cost_saved_usd", V: dollars}}
	if status {
		choices := []string{"continue", "compact", "fresh", "unknown"}
		counts := map[string]int64{}
		for _, marker := range dbSvEstColdMarkers(x.db) {
			for _, block := range dbSvEstColdBlocks(marker) {
				if choice, ok := pyx.PtQGet(block.o, "choice", nil).(string); ok {
					counts[choice]++
				}
			}
		}
		tally, line := pyx.JsonObj{}, ""
		for i, choice := range choices {
			tally = append(tally, pyx.JsonKV{K: choice, V: counts[choice]})
			if i > 0 {
				line += ", "
			}
			line += choice + " " + pyx.Itoa64(counts[choice])
		}
		mode := avColdMode(x)
		result = pyx.JsonObj{{K: "mode", V: mode}, {K: "pool", V: result}, {K: "counts", V: tally}}
		if !asJSON {
			x.c.Print(avColdLabel + " mode: " + mode)
			x.c.Print("Choices: " + line)
		}
	}
	if asJSON {
		x.c.Print(quality.JsonDumpsIndent(result, true))
		return
	}
	x.c.Print("Last 30 days: " + ledger.DbDetectComma(events) + " cold resumes, $" + avCommaFixed(dollars, 2) +
		" of cache rewrites at API rates.")
}

func runAutocompactAdvice(args []string) int {
	return avRun(args, func(x *avCtx, rest []string) int {
		asJSON := false
		for _, a := range rest {
			if a != "--json" {
				x.c.Print("Usage: " + keepwarm.McCmdText(x.c.Plan.Root, "measure.py autocompact-advice [--json]"))
				return 2
			}
			asJSON = true
		}
		return avLane(x, "autocompact-advice", func() int {
			advice := avRecommend(x)
			switch {
			case asJSON && advice == nil:
				x.c.Print("null")
			case asJSON:
				x.c.Print(pyx.JsonDumps(advice, true, false))
			case advice == nil:
				x.c.Print("No compact-window recommendation is available.")
			case pyx.PtQTruthy(pyx.PtQGet(advice, "blocked", nil)):
				x.c.Print(pyx.PtQStr(pyx.PtQGet(advice, "text", nil)))
			default:
				location := "top-level setting"
				if pyx.PtQTruthy(pyx.PtQGet(advice, "per_model", nil)) {
					location = "model-specific setting"
				}
				x.c.Print("Recommended window: " + ledger.DbDetectComma(avIntOr0(pyx.PtQGet(advice, "target", nil))) + " (" + location +
					", estimated net $" + dbDetectFixed(avFloatOf(pyx.PtQGet(advice, "net_usd_month", nil)), 2) + "/month).")
				x.c.Print(pyx.PtQStr(pyx.PtQGet(advice, "text", nil)))
			}
			return 0
		})
	})
}
