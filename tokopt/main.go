// tokopt: native fast paths for the Token Optimizer dashboard.
//
//  1. Projections (default command). Several Python readers re-read every raw
//     transcript on each run although each one only looks at a few fields of a
//     few record kinds. tokopt writes, once per (reader profile, path, size,
//     mtime), a projected copy that keeps exactly what that reader looks at.
//     The Python reader then runs unchanged over the projection.
//
//     Exactness rule: a line is dropped or reduced only when the Python reader
//     would certainly treat the projected line (or its absence) the same way.
//     Anything uncertain (invalid UTF-8, a stray "\r", JSON that Go rejects
//     but Python may accept, such as NaN) is copied verbatim so the Python code
//     decides for itself. Raw JSON values are copied byte for byte and never
//     re-escaped, so a projected line is never longer than its source line.
//
//     Cache: the projections table of <cache>/compute-cache.db, one row per
//     (profile, path) with the size and mtime_ns it was built from
//     (compute_cache.go).
//
//  2. "tokopt compute": native ports of parse_session_turns and
//     _parse_session_jsonl over the projections (compute.go).
//
// 3. "tokopt procs": the Windows process table (procs_windows.go).
//
// The package builds for GOOS=windows only: there are no stubs for other
// targets, so `go vet` and gopls need GOOS=windows on a non-Windows host.
package main

import (
	"fmt"
	"os"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/advice"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/desktop"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/fleet"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/report"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dashboard"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// ---- profile "turns": sessions.parse_session_turns -------------------------

// ---- profile "product": transcript_product.scan ----------------------------

// ---- profile "nudge": nudge_followthrough._rows ----------------------------

// ---- profile "session": sessions._parse_session_jsonl ----------------------
//
// Every dict record counts (timestamps, version, slug, per-day metrics), so
// none is dropped; each is reduced to the fields the parser and its helpers
// (_osrc_prompt_text, _task_user_text, _leading_user_text) read.

// ---- driver -----------------------------------------------------------------

func main() {
	if len(os.Args) > 1 {
		os.Args = advice.GlobalArgs(os.Args)
	}
	if len(os.Args) > 1 {
		done := func(code int) { advice.Exit(os.Args[1], code) }
		if os.Args[1] != "hook" {
			platform.PluginRoot = platform.ExFindPluginRoot() // a hook takes its plan's root (fd_front.go)
		}
		switch os.Args[1] {
		case "hook":
			done(runHook(os.Args[2:]))
		case "codemap": // codemap.py (cm_cmd.go)
			os.Exit(codemap.CmMain(os.Args[2:], platform.TextStdout(os.Stdout), platform.TextStdout(os.Stderr)))
		case "expand": // recover an archived tool result (ex_run.go)
			done(cmdmisc.RunExpand(os.Args[2:]))
		case "tool-original": // open a compressed result's archived original (mc_toolorig_windows.go)
			done(cmdmisc.RunToolOriginal(os.Args[2:]))
		case "serve": // the dashboard daemon (dm_serve.go)
			done(dashboard.RunServe(os.Args[2:]))
		case "collect": // sessions.collect_sessions (col_main.go)
			done(collect.RunCollect(os.Args[2:]))
		case "upgrade-drain": // the detached full collect (col_upgrade.go)
			done(collect.RunColUpgradeDrain(os.Args[2:]))
		case "flush-worker": // the detached session-end flush worker (fl_main_windows.go)
			done(hookmisc.RunFlushWorker(os.Args[2:]))
		case "v5": // feature toggles (dm_v5_windows.go)
			done(dashboard.RunV5(os.Args[2:]))
		case "api-manage": // the daemon's Manage tab (dm_manage_windows.go)
			done(dashboard.RunAPIManage(os.Args[2:]))
		case "conversation": // per-turn breakdown (dm_conversation_windows.go)
			done(dashboard.RunConversation(os.Args[2:]))
		case "setup-daemon": // install / uninstall the daemon (dm_cli_windows.go)
			done(dashboard.RunSetupDaemon(os.Args[2:]))
		case "daemon-revive": // the detached reviver of the pulses
			done(dashboard.RunDaemonRevive(os.Args[2:]))
		case "daemon-status":
			done(dashboard.RunDaemonStatus(os.Args[2:]))
		case "compact-capture": // the checkpoint commands (mc_checkpoint_windows.go)
			done(cmdmisc.RunCompactCaptureCmd(os.Args[2:]))
		case "resume-lean":
			done(cmdmisc.RunResumeLean(os.Args[2:]))
		case "list-checkpoints":
			done(cmdmisc.RunListCheckpoints(os.Args[2:]))
		case "checkpoint-stats":
			done(cmdmisc.RunCheckpointStats(os.Args[2:]))
		case "compact-restore": // mc_restore_windows.go
			done(cmdmisc.RunCompactRestoreCmd(os.Args[2:]))
		case "continue-last":
			done(cmdmisc.RunContinueLast(os.Args[2:]))
		case "checkpoint-trigger":
			done(cmdmisc.RunCheckpointTriggerCmd(os.Args[2:]))
		case "compact-instructions":
			done(cmdmisc.RunCompactInstructions(os.Args[2:]))
		case "quality": // mc_quality_windows.go
			done(cmdmisc.RunQuality(os.Args[2:]))
		case "daemon-consent": // mc_setup_windows.go
			done(cmdmisc.RunDaemonConsent(os.Args[2:]))
		case "setup-quality-bar":
			done(cmdmisc.RunSetupQualityBar(os.Args[2:]))
		case "check-hook": // mc_hooksetup_windows.go
			done(cmdmisc.RunCheckHook(os.Args[2:]))
		case "setup-hook":
			done(cmdmisc.RunSetupHook(os.Args[2:]))
		case "setup-smart-compact":
			done(cmdmisc.RunSetupSmartCompact(os.Args[2:]))
		case "plugin-cleanup": // mc_cleanup_windows.go
			done(cmdmisc.RunPluginCleanup(os.Args[2:]))
		case "purge": // data removal (pg_*_windows.go)
			done(cmdmisc.RunPurge(os.Args[2:]))
		case "cleanup":
			done(cmdmisc.RunCleanup(os.Args[2:]))
		case "archive-cleanup":
			done(cmdmisc.RunArchiveCleanup(os.Args[2:]))
		case "consent":
			done(cmdmisc.RunConsent(os.Args[2:]))
		case "keepwarm-scheduler":
			done(cmdmisc.RunKeepwarmScheduler(os.Args[2:]))
		case "inject-routing": // --uninstall only; the rest hands off
			done(cmdmisc.RunInjectRouting(os.Args[2:]))
		case "inject-coach": // av_inject_windows.go
			done(cmdmisc.AvInject("inject-coach", os.Args[2:]))
		case "quick": // advice commands (av_*_windows.go)
			done(advice.RunQuick(os.Args[2:]))
		case "coach":
			done(advice.RunCoach(os.Args[2:]))
		case "apply-safe":
			done(advice.RunApplySafe(os.Args[2:]))
		case "next":
			done(advice.RunNext(os.Args[2:]))
		case "pilot-report":
			done(advice.RunPilotReport(os.Args[2:]))
		case "counted-total": // av_counted_windows.go
			done(advice.RunCountedTotal(os.Args[2:]))
		case "cold-guard": // av_lanes_cli_windows.go
			done(advice.RunColdGuard(os.Args[2:]))
		case "autocompact-advice": // av_lanes_cli_windows.go
			done(advice.RunAutocompactAdvice(os.Args[2:]))
		case "deterministic-candidates": // av_detc_*_windows.go
			done(advice.RunDeterministicCandidates(os.Args[2:]))
		case "setup-coach-injection":
			done(cmdmisc.RunSetupCoachInjection(os.Args[2:]))
		case "pull-checkpoint": // the resume-checkpoint skill (mc_pull_windows.go)
			done(cmdmisc.RunPullCheckpoint(os.Args[2:]))
		case "fleet": // the fleet-auditor skill (fa_*_windows.go)
			done(fleet.RunFleet(os.Args[2:]))
		case "subagent-cache": // mc_sc_*_windows.go
			done(cmdmisc.McLogged("subagent-cache", ledger.RunSubagentCache(os.Args[2:])))
		case "recommendations": // mc_recs_windows.go
			done(cmdmisc.McLogged("recommendations", cmdmisc.RunRecommendations(os.Args[2:])))
		case "keepwarm-tick": // mc_kwtick_windows.go
			done(keepwarm.RunKeepwarmTick(os.Args[2:]))
		case "compact-advice": // mc_advice_windows.go
			done(cmdmisc.RunCompactAdvice(os.Args[2:]))
		case "git-context": // maintenance commands (mt_*_windows.go)
			done(maint.RunGitContext(os.Args[2:]))
		case "health-selfcheck":
			done(maint.RunHealthSelfcheck(os.Args[2:]))
		case "jsonl-inspect":
			done(maint.RunJsonlInspect(os.Args[2:]))
		case "jsonl-trim":
			done(maint.RunJsonlTrim(os.Args[2:]))
		case "jsonl-dedup":
			done(maint.RunJsonlDedup(os.Args[2:]))
		case "attention-score":
			done(maint.RunAttentionScore(os.Args[2:]))
		case "attention-optimize":
			done(maint.RunAttentionOptimize(os.Args[2:]))
		case "memory-review":
			done(maint.RunMemoryReview(os.Args[2:]))
		case "read-cache-clear":
			done(maint.RunReadCacheClear(os.Args[2:]))
		case "read-cache-stats":
			done(maint.RunReadCacheStats(os.Args[2:]))
		case "mod-action": // the desktop mod's booking (dk_mod_windows.go)
			done(desktop.RunModAction(os.Args[2:]))
		case "keepwarm-decide": // desktop auto keep-warm (dk_kw_windows.go)
			done(keepwarm.RunKeepwarmDecide(os.Args[2:]))
		case "keepwarm-enable", "keepwarm-disable", "keepwarm-consent-status", "keepwarm-consent-asked":
			done(keepwarm.RunKeepwarmConsent(os.Args[1], os.Args[2:]))
		case "health": // session health (mc_health_windows.go)
			done(cmdmisc.RunHealth(os.Args[2:]))
		case "kill-stale":
			done(cmdmisc.RunKillStale(os.Args[2:]))
		case "dashboard-build": // generate_standalone_dashboard (db_cli.go)
			done(analytics.RunDashboardBuild(os.Args[2:]))
		case "dashboard": // measure.py dashboard: build, open or serve (dsh_*_windows.go)
			code := dashboard.RunDashboard(os.Args[2:])
			transcript.CloseComputeCache()
			os.Exit(code)
		case "report": // report commands (rp_*_windows.go)
			done(report.RunReport(os.Args[2:]))
		case "snapshot":
			done(report.RunSnapshot(os.Args[2:]))
		case "compare":
			done(report.RunCompare(os.Args[2:]))
		case "keepwarm-arm":
			done(report.RunKeepwarmArm(os.Args[2:]))
		case "trends":
			done(report.RunTrendsCmd(os.Args[2:]))
		case "savings":
			done(report.RunSavingsCmd(os.Args[2:]))
		case "compression-stats":
			done(report.RunCompressionStats(os.Args[2:]))
		case "cache-report":
			done(report.RunCacheReport(os.Args[2:]))
		case "session-cost":
			done(report.RunSessionCost(os.Args[2:]))
		case "keepwarm-quota-value":
			done(report.RunKeepwarmQuotaValue(os.Args[2:]))
		case "keepwarm-report":
			done(report.RunKeepwarmReport(os.Args[2:]))
		case "keepwarm-forecast":
			done(report.RunKeepwarmForecast(os.Args[2:]))
		case "keepwarm-backfill":
			done(report.RunKeepwarmBackfill(os.Args[2:]))
		case "status-bar": // db_statusbar_compute*.go
			done(analytics.RunStatusBar(os.Args[2:]))
		case "route": // user commands (uc_*_windows.go)
			done(cmdmisc.RunRoute(os.Args[2:]))
		case "doctor":
			done(cmdmisc.RunDoctor(os.Args[2:]))
		case "drift":
			done(cmdmisc.RunDrift(os.Args[2:]))
		case "cohorts":
			done(cmdmisc.RunCohorts(os.Args[2:]))
		case "pricing-tier":
			done(cmdmisc.RunPricingTier(os.Args[2:]))
		case "set-baseline":
			done(cmdmisc.RunSetBaseline(os.Args[2:]))
		case "skill":
			done(cmdmisc.RunSkill(os.Args[2:]))
		case "mcp":
			done(cmdmisc.RunMCPCommand(os.Args[2:]))
		case "security-report":
			done(cmdmisc.RunSecurityReport(os.Args[2:]))
		case "source-digest": // tokopt source-digest <tokopt dir>
			if len(os.Args) == 3 {
				if d, ok := platform.SourceDigest(os.Args[2]); ok {
					fmt.Println(d)
					os.Exit(0)
				}
			}
			os.Exit(1)
		}
	}
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(transcript.FormatVersion)
		return
	}
	if len(os.Args) == 1 && bareRunIsHook(os.Getenv, os.Stdin) {
		return // exit 0, nothing printed
	}
	fmt.Fprintln(os.Stderr, "usage: tokopt <command> [args]   (tokopt version prints the cache format)")
	os.Exit(2)
}

// bareRunIsHook reports whether a run with no arguments is a hook. A Claude
// Code older than v2.1.139 ignores "args" and runs an exec-form hooks.json
// entry as the bare binary; exit 2 there is a blocking answer (every Read,
// MCP call and prompt refused), so such a run exits 0 and does nothing. A hook
// has CLAUDE_PLUGIN_ROOT (plugin hooks) or CLAUDE_PROJECT_DIR set and its
// JSON on stdin (a pipe, or a file); a person at a console has neither and
// still gets the usage text with exit 2. A stdin that cannot be probed (a
// GUI-subsystem start with no handles) is not a hook's.
func bareRunIsHook(getenv func(string) string, stdin *os.File) bool {
	if getenv("CLAUDE_PLUGIN_ROOT") != "" || getenv("CLAUDE_PROJECT_DIR") != "" {
		return true
	}
	if stdin == nil {
		return false
	}
	st, err := stdin.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeNamedPipe != 0 || st.Mode().IsRegular()
}
