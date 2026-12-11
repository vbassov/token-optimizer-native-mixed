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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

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
		os.Args = avGlobalArgs(os.Args)
	}
	if len(os.Args) > 1 {
		done := func(code int) { avExit(os.Args[1], code) }
		if os.Args[1] != "hook" {
			platform.PtPluginRoot = dbcore.ExFindPluginRoot() // a hook takes its plan's root (fd_front.go)
		}
		switch os.Args[1] {
		case "hook":
			done(runHook(os.Args[2:]))
		case "codemap": // codemap.py (cm_cmd.go)
			os.Exit(codemap.CmMain(os.Args[2:], checkpoint.PtTextStdout(os.Stdout), checkpoint.PtTextStdout(os.Stderr)))
		case "expand": // recover an archived tool result (ex_run.go)
			done(runExpand(os.Args[2:]))
		case "serve": // the dashboard daemon (dm_serve.go)
			done(runServe(os.Args[2:]))
		case "collect": // sessions.collect_sessions (col_main.go)
			done(runCollect(os.Args[2:]))
		case "upgrade-drain": // the detached full collect (col_upgrade.go)
			done(runColUpgradeDrain(os.Args[2:]))
		case "flush-worker": // the detached session-end flush worker (fl_main_windows.go)
			done(runFlushWorker(os.Args[2:]))
		case "v5": // feature toggles (dm_v5_windows.go)
			done(runV5(os.Args[2:]))
		case "api-manage": // the daemon's Manage tab (dm_manage_windows.go)
			done(runAPIManage(os.Args[2:]))
		case "conversation": // per-turn breakdown (dm_conversation_windows.go)
			done(runConversation(os.Args[2:]))
		case "setup-daemon": // install / uninstall the daemon (dm_cli_windows.go)
			done(runSetupDaemon(os.Args[2:]))
		case "daemon-revive": // the detached reviver of the pulses
			done(runDaemonRevive(os.Args[2:]))
		case "daemon-status":
			done(runDaemonStatus(os.Args[2:]))
		case "compact-capture": // the checkpoint commands (mc_checkpoint_windows.go)
			done(runCompactCaptureCmd(os.Args[2:]))
		case "resume-lean":
			done(runResumeLean(os.Args[2:]))
		case "list-checkpoints":
			done(runListCheckpoints(os.Args[2:]))
		case "checkpoint-stats":
			done(runCheckpointStats(os.Args[2:]))
		case "compact-restore": // mc_restore_windows.go
			done(runCompactRestoreCmd(os.Args[2:]))
		case "continue-last":
			done(runContinueLast(os.Args[2:]))
		case "checkpoint-trigger":
			done(runCheckpointTriggerCmd(os.Args[2:]))
		case "compact-instructions":
			done(runCompactInstructions(os.Args[2:]))
		case "quality": // mc_quality_windows.go
			done(runQuality(os.Args[2:]))
		case "daemon-consent": // mc_setup_windows.go
			done(runDaemonConsent(os.Args[2:]))
		case "setup-quality-bar":
			done(runSetupQualityBar(os.Args[2:]))
		case "check-hook": // mc_hooksetup_windows.go
			done(runCheckHook(os.Args[2:]))
		case "setup-hook":
			done(runSetupHook(os.Args[2:]))
		case "setup-smart-compact":
			done(runSetupSmartCompact(os.Args[2:]))
		case "plugin-cleanup": // mc_cleanup_windows.go
			done(runPluginCleanup(os.Args[2:]))
		case "purge": // data removal (pg_*_windows.go)
			done(runPurge(os.Args[2:]))
		case "cleanup":
			done(runCleanup(os.Args[2:]))
		case "archive-cleanup":
			done(runArchiveCleanup(os.Args[2:]))
		case "consent":
			done(runConsent(os.Args[2:]))
		case "keepwarm-scheduler":
			done(runKeepwarmScheduler(os.Args[2:]))
		case "inject-routing": // --uninstall only; the rest hands off
			done(runInjectRouting(os.Args[2:]))
		case "inject-coach": // av_inject_windows.go
			done(avInject("inject-coach", os.Args[2:]))
		case "quick": // advice commands (av_*_windows.go)
			done(runQuick(os.Args[2:]))
		case "coach":
			done(runCoach(os.Args[2:]))
		case "apply-safe":
			done(runApplySafe(os.Args[2:]))
		case "next":
			done(runNext(os.Args[2:]))
		case "pilot-report":
			done(runPilotReport(os.Args[2:]))
		case "counted-total": // av_counted_windows.go
			done(runCountedTotal(os.Args[2:]))
		case "cold-guard": // av_lanes_cli_windows.go
			done(runColdGuard(os.Args[2:]))
		case "autocompact-advice": // av_lanes_cli_windows.go
			done(runAutocompactAdvice(os.Args[2:]))
		case "deterministic-candidates": // av_detc_*_windows.go
			done(runDeterministicCandidates(os.Args[2:]))
		case "setup-coach-injection":
			done(runSetupCoachInjection(os.Args[2:]))
		case "pull-checkpoint": // the resume-checkpoint skill (mc_pull_windows.go)
			done(runPullCheckpoint(os.Args[2:]))
		case "fleet": // the fleet-auditor skill (fa_*_windows.go)
			done(runFleet(os.Args[2:]))
		case "subagent-cache": // mc_sc_*_windows.go
			done(mcLogged("subagent-cache", ledger.RunSubagentCache(os.Args[2:])))
		case "recommendations": // mc_recs_windows.go
			done(mcLogged("recommendations", runRecommendations(os.Args[2:])))
		case "keepwarm-tick": // mc_kwtick_windows.go
			done(keepwarm.RunKeepwarmTick(os.Args[2:]))
		case "compact-advice": // mc_advice_windows.go
			done(runCompactAdvice(os.Args[2:]))
		case "git-context": // maintenance commands (mt_*_windows.go)
			done(runGitContext(os.Args[2:]))
		case "health-selfcheck":
			done(runHealthSelfcheck(os.Args[2:]))
		case "jsonl-inspect":
			done(runJsonlInspect(os.Args[2:]))
		case "jsonl-trim":
			done(runJsonlTrim(os.Args[2:]))
		case "jsonl-dedup":
			done(runJsonlDedup(os.Args[2:]))
		case "attention-score":
			done(runAttentionScore(os.Args[2:]))
		case "attention-optimize":
			done(runAttentionOptimize(os.Args[2:]))
		case "memory-review":
			done(runMemoryReview(os.Args[2:]))
		case "read-cache-clear":
			done(runReadCacheClear(os.Args[2:]))
		case "read-cache-stats":
			done(runReadCacheStats(os.Args[2:]))
		case "mod-action": // the desktop mod's booking (dk_mod_windows.go)
			done(runModAction(os.Args[2:]))
		case "keepwarm-decide": // desktop auto keep-warm (dk_kw_windows.go)
			done(keepwarm.RunKeepwarmDecide(os.Args[2:]))
		case "keepwarm-enable", "keepwarm-disable", "keepwarm-consent-status", "keepwarm-consent-asked":
			done(keepwarm.RunKeepwarmConsent(os.Args[1], os.Args[2:]))
		case "health": // session health (mc_health_windows.go)
			done(runHealth(os.Args[2:]))
		case "kill-stale":
			done(runKillStale(os.Args[2:]))
		case "dashboard-build": // generate_standalone_dashboard (db_cli.go)
			done(runDashboardBuild(os.Args[2:]))
		case "dashboard": // measure.py dashboard: build, open or serve (dsh_*_windows.go)
			code := runDashboard(os.Args[2:])
			transcript.CloseComputeCache()
			os.Exit(code)
		case "report": // report commands (rp_*_windows.go)
			done(runReport(os.Args[2:]))
		case "snapshot":
			done(runSnapshot(os.Args[2:]))
		case "compare":
			done(runCompare(os.Args[2:]))
		case "keepwarm-arm":
			done(runKeepwarmArm(os.Args[2:]))
		case "trends":
			done(runTrendsCmd(os.Args[2:]))
		case "savings":
			done(runSavingsCmd(os.Args[2:]))
		case "compression-stats":
			done(runCompressionStats(os.Args[2:]))
		case "cache-report":
			done(runCacheReport(os.Args[2:]))
		case "session-cost":
			done(runSessionCost(os.Args[2:]))
		case "keepwarm-quota-value":
			done(runKeepwarmQuotaValue(os.Args[2:]))
		case "keepwarm-report":
			done(runKeepwarmReport(os.Args[2:]))
		case "keepwarm-forecast":
			done(runKeepwarmForecast(os.Args[2:]))
		case "keepwarm-backfill":
			done(runKeepwarmBackfill(os.Args[2:]))
		case "status-bar": // db_statusbar_compute*.go
			done(runStatusBar(os.Args[2:]))
		case "route": // user commands (uc_*_windows.go)
			done(runRoute(os.Args[2:]))
		case "doctor":
			done(runDoctor(os.Args[2:]))
		case "drift":
			done(runDrift(os.Args[2:]))
		case "cohorts":
			done(runCohorts(os.Args[2:]))
		case "pricing-tier":
			done(runPricingTier(os.Args[2:]))
		case "set-baseline":
			done(runSetBaseline(os.Args[2:]))
		case "skill":
			done(runSkill(os.Args[2:]))
		case "mcp":
			done(runMCPCommand(os.Args[2:]))
		case "security-report":
			done(runSecurityReport(os.Args[2:]))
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
	fmt.Fprintln(os.Stderr, "usage: tokopt <command> [args]   (tokopt version prints the cache format)")
	os.Exit(2)
}
