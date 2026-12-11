//go:build windows

package advice

// av_lanes_cli_windows.go: the two plan lanes that are also commands
// (poc_commands): `cold-guard status|pool [--json]`, `cold-guard set MODE`
// (cold_guard.main) and `autocompact-advice [--json]` (autocompact_advice.main).

import (
	"os"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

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
func avColdMode(x *analytics.AvCtx) string {
	if v := os.Getenv(avColdEnvMode); analytics.AvIsColdMode(v) {
		return v
	}
	return analytics.AvColdConfigured(x)
}

// avLane runs a lane command as poc_commands.run does: an exception becomes one
// line and exit 1.
func avLane(x *analytics.AvCtx, name string, fn func() int) (code int) {
	if class := analytics.AvCatch(func() { code = fn() }); class != "" {
		x.C.Print("Token Optimizer: " + name + " failed (" + class + ").")
		return 1
	}
	return code
}

func RunColdGuard(args []string) int {
	return cmdmisc.AvRun(args, func(x *analytics.AvCtx, rest []string) int {
		usage := func() int {
			x.C.Warn(avColdUsage)
			return 2
		}
		if len(rest) == 0 {
			return usage()
		}
		command, rest := rest[0], rest[1:]
		switch command {
		case "set":
			if len(rest) != 1 || !analytics.AvIsColdMode(rest[0]) {
				return usage()
			}
			return avLane(x, "cold-guard", func() int {
				avColdSetMode(x, rest[0])
				line := avColdLabel + " set to " + rest[0] + "."
				if effective := avColdMode(x); effective != rest[0] {
					line += " The environment overrides it to " + effective + "."
				}
				x.C.Print(line)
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
func avColdReport(x *analytics.AvCtx, status, asJSON bool) {
	analytics.DbSvEstColdResolve(x.Db)
	drops := analytics.DbSvCoreCacheDropSavings(x.Db, 30)
	events := analytics.AvIntOr0(pyx.DictGetOr(drops, "est_drops", nil))
	dollars := 0.0
	if v := pyx.DictGetOr(drops, "cost_saved_usd", nil); pyx.PtQTruthy(v) {
		dollars = analytics.AvFloatOf(v)
	}
	result := pyx.Dict{{K: "days", V: int64(30)}, {K: "events", V: events}, {K: "cost_saved_usd", V: dollars}}
	if status {
		choices := []string{"continue", "compact", "fresh", "unknown"}
		counts := map[string]int64{}
		for _, marker := range analytics.DbSvEstColdMarkers(x.Db) {
			for _, block := range analytics.DbSvEstColdBlocks(marker) {
				if choice, ok := pyx.DictGetOr(block.O, "choice", nil).(string); ok {
					counts[choice]++
				}
			}
		}
		tally, line := pyx.Dict{}, ""
		for i, choice := range choices {
			tally = append(tally, pyx.DictItem{K: choice, V: counts[choice]})
			if i > 0 {
				line += ", "
			}
			line += choice + " " + pyx.Itoa64(counts[choice])
		}
		mode := avColdMode(x)
		result = pyx.Dict{{K: "mode", V: mode}, {K: "pool", V: result}, {K: "counts", V: tally}}
		if !asJSON {
			x.C.Print(avColdLabel + " mode: " + mode)
			x.C.Print("Choices: " + line)
		}
	}
	if asJSON {
		x.C.Print(quality.JsonDumpsIndent(result, true))
		return
	}
	x.C.Print("Last 30 days: " + ledger.DbDetectComma(events) + " cold resumes, $" + analytics.AvCommaFixed(dollars, 2) +
		" of cache rewrites at API rates.")
}

func RunAutocompactAdvice(args []string) int {
	return cmdmisc.AvRun(args, func(x *analytics.AvCtx, rest []string) int {
		asJSON := false
		for _, a := range rest {
			if a != "--json" {
				x.C.Print("Usage: " + keepwarm.McCmdText(x.C.Plan.Root, "measure.py autocompact-advice [--json]"))
				return 2
			}
			asJSON = true
		}
		return avLane(x, "autocompact-advice", func() int {
			advice := analytics.AvRecommend(x)
			switch {
			case asJSON && advice == nil:
				x.C.Print("null")
			case asJSON:
				x.C.Print(pyx.Dumps(advice, true, false))
			case advice == nil:
				x.C.Print("No compact-window recommendation is available.")
			case pyx.PtQTruthy(pyx.DictGetOr(advice, "blocked", nil)):
				x.C.Print(pyx.Str(pyx.DictGetOr(advice, "text", nil)))
			default:
				location := "top-level setting"
				if pyx.PtQTruthy(pyx.DictGetOr(advice, "per_model", nil)) {
					location = "model-specific setting"
				}
				x.C.Print("Recommended window: " + ledger.DbDetectComma(analytics.AvIntOr0(pyx.DictGetOr(advice, "target", nil))) + " (" + location +
					", estimated net $" + analytics.DbDetectFixed(analytics.AvFloatOf(pyx.DictGetOr(advice, "net_usd_month", nil)), 2) + "/month).")
				x.C.Print(pyx.Str(pyx.DictGetOr(advice, "text", nil)))
			}
			return 0
		})
	})
}
