//go:build windows

package cmdmisc

// av_inject_windows.go: writing the managed instruction blocks (cli.py
// "inject-routing", "inject-coach", "setup-coach-injection";
// injection.inject_managed_block; pricing.generate_model_routing_block;
// audit.generate_coach_block). The removals are in mc_cleanup_windows.go.

import (
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// AvInject writes the block of command. `--uninstall` is the caller's (only
// inject-coach reaches here with it, and Python ignores it there).
func AvInject(command string, args []string) int {
	return AvRun(args, func(x *analytics.AvCtx, rest []string) int {
		section, gen, missing := "COACH", avCoachBlock, "No coaching data available yet."
		if command == "inject-routing" {
			section, gen, missing = "MODEL_ROUTING", avRoutingBlock, "No trends data available."
		}
		block := gen(x)
		if block == "" {
			x.C.Print("[Error] " + missing + " Run some sessions first.")
			return 1
		}
		target := avInstructionTarget(x.C, rest)
		dry := settings.ContainsStr(rest, "--dry-run") && command != "setup-coach-injection"
		action, diff := AvInjectBlock(target, section, block, dry)
		path := MtPathStr(target)
		if action == "kept" {
			x.C.Print("\n  KEPT " + section + " block in " + path + ": Token Optimizer " + diff + ", newer than this one, wrote it.")
			if !dry {
				sessionstart.RoutingRecordInjection(x.C.Snap)
			}
			return 0
		}
		if dry {
			x.C.Print("\n  [DRY RUN] Would " + action + " " + section + " block in " + path)
			x.C.Print("\n" + diff + "\n")
			return 0
		}
		x.C.Print("\n  " + strings.ToUpper(action) + " " + section + " block in " + path)
		if action != "unchanged" {
			x.C.Print("\n" + diff + "\n")
		}
		switch command {
		case "setup-coach-injection":
			x.C.Print("  Block will auto-remove after 48h if not refreshed.")
			x.C.Print(keepwarm.McCmdText(x.C.Plan.Root, "  Uninstall: measure.py setup-coach-injection --uninstall"))
		case "inject-routing":
			sessionstart.RoutingRecordInjection(x.C.Snap)
		}
		return 0
	})
}

// avInstructionTarget is _resolve_instruction_file(args).
func avInstructionTarget(c *settings.SsCtx, args []string) string {
	for i, a := range args {
		if a == "--file" && i+1 < len(args) {
			return args[i+1]
		}
	}
	candidates := mcInstructionFiles(c)
	for _, p := range candidates {
		if quality.PtQExists(p) {
			return p
		}
	}
	return candidates[0]
}

// AvInjectBlock is inject_managed_block(path, section, content, dry_run).
// A MODEL_ROUTING block written by a newer plugin version is left alone:
// action "kept", diff that version.
func AvInjectBlock(path, section, content string, dry bool) (action, diff string) {
	open, close := "<!-- TOKEN_OPTIMIZER:"+section+" -->", "<!-- /TOKEN_OPTIMIZER:"+section+" -->"
	writer := ""
	if section == "MODEL_ROUTING" {
		writer = sessionstart.RoutingWriter(platform.PluginRoot)
	}
	block := open + "\n" + content + "\n" + sessionstart.RoutingWriterLine(writer) +
		"<!-- updated " + time.Now().Format("2006-01-02T15:04") + " -->\n" + close
	if !quality.PtQExists(path) {
		if !dry && os.WriteFile(path, []byte(quality.PtQCRLF(block+"\n")), 0o666) != nil {
			pyx.Fail("instruction file that does not write")
		}
		return "inserted", "+++ " + block
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		pyx.Fail("instruction file that does not read")
	}
	original := analytics.SsPyText(data)
	var fresh string
	re := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(open) + `.*?` + regexp.QuoteMeta(close))
	if m := re.FindStringIndex(original); m != nil {
		old := original[m[0]:m[1]]
		if pyx.StripSpace(old) == pyx.StripSpace(block) {
			return "unchanged", ""
		}
		if section == "MODEL_ROUTING" {
			if theirs := sessionstart.RoutingKeepWriter(old, writer); theirs != "" {
				return "kept", theirs
			}
		}
		fresh = original[:m[0]] + block + original[m[1]:]
		action, diff = "replaced", "--- "+old+"\n+++ "+block
	} else {
		fresh = strings.TrimRight(original, "\n") + "\n\n" + block + "\n"
		action, diff = "inserted", "+++ "+block
	}
	if dry {
		return action, diff
	}
	if platform.WriteStringAtomic(path, quality.PtQCRLF(fresh), 0o666) != nil {
		pyx.Fail("instruction file that does not write")
	}
	return action, diff
}

// avRoutingBlock is generate_model_routing_block().
func avRoutingBlock(x *analytics.AvCtx) string {
	trends := analytics.DbCoachRecollectTrends(x.Db)
	if trends == nil {
		return dbcore.SsRoutingText(platform.PluginRoot)
	}
	return dbcore.PricingRoutingBlock(trends)
}

// avCoachBlock is generate_coach_block(); "" is None.
func avCoachBlock(x *analytics.AvCtx) string {
	trends := analytics.DbCoachRecollectTrends(x.Db)
	lines := []string{"## Session Coaching (by Token Optimizer)"}
	if pyx.PtQTruthy(trends) {
		t, ok := trends.(pyx.Dict)
		if !ok {
			pyx.Fail("trends that are not a dict")
		}
		if d := analytics.DbCoachGetNum(t, "avg_duration_minutes"); pyx.GT(d, pyx.I(20)) {
			lines = append(lines, "- Sessions average "+analytics.DbCoachFixed(d, 0)+" min. Use /compact proactively around the midpoint.")
		}
		if never := analytics.DbCoachList(pyx.DictGetOr(analytics.DbCoachDict(t, "skills"), "never_used", []any{}), "never_used"); len(never) > 5 {
			lines = append(lines, "- "+analytics.DbPlanItoa(int64(len(never)))+
				" skills not invoked (Skill call or slash command) in 30 days. Review for archiving.")
		}
		if v := pyx.DictGetOr(t, "daily", []any{}); pyx.PtQTruthy(v) {
			var rates []pyx.Num
			daily := analytics.DbCoachList(v, "daily")
			for _, dv := range daily[:min(7, len(daily))] {
				day, ok := dv.(pyx.Dict)
				if !ok {
					pyx.Fail("trends day that is not a dict")
				}
				for _, sv := range analytics.DbCoachList(pyx.DictGetOr(day, "session_details", []any{}), "session_details") {
					s, ok := sv.(pyx.Dict)
					if !ok {
						pyx.Fail("session detail that is not a dict")
					}
					if !pyx.PtQTruthy(pyx.DictGetOr(s, "continuation", nil)) {
						rates = append(rates, analytics.DbCoachGetNum(s, "cache_hit_rate"))
					}
				}
			}
			if len(rates) > 0 {
				if pct := pyx.Round0(pyx.MulN(analytics.DbCoachAvg(rates), pyx.I(100))); pct < 60 {
					lines = append(lines, "- Cache hit rate: "+analytics.DbPlanItoa(pct)+
						"%. Keep CLAUDE.md and enabled plugins stable during a session for better cache reuse.")
				}
			}
		}
	}
	if len(lines) < 2 {
		return ""
	}
	return strings.Join(lines, "\n")
}
