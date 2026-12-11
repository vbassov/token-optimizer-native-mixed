package analytics

// db_detect_sessions_windows.go: the session-detector block of audit.generate_coach_data
// (audit.py:4250-4295): the 10 newest transcripts of the last 7 days, each parsed
// (_parse_session_jsonl: col_parse.go) with its turns (parse_session_turns: the native "turns"
// compute through col_parse.go's keepwarm.ColTurns), run through dbDetectRunAll, then the best
// finding per name and triage. The noise gate, the overpowered enrichment and the patterns_bad
// rows that follow (audit.py:4297-4342) are coach-core's.

import (
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbDetectSessionsResult is what the block leaves for the rest of generate_coach_data.
type dbDetectSessionsResult struct {
	Triaged       []pyx.JsonObj // triage(list(best_by_name.values()))
	TotalMessages pyx.Num       // total_messages_scanned
	RecentFiles   []string      // recent_files paths ([:10], newest first): recent_files[0][0] feeds the overpowered enrichment
}

// dbDetectColEnv is the collect environment the reused parsers run in (one per build, so the
// compute context is built once): this build's environment, clock and snapshot dir.
func dbDetectColEnv(c *dbcore.DbCtx) *store.ColEnv {
	return c.Memo("db_detect.colenv", func() any {
		env := *c.Env
		env.Lookup = func(k string) (string, bool) {
			v := c.Getenv(k)
			return v, v != ""
		}
		env.Now = c.Now()
		e := &store.ColEnv{Env: &env, Home: c.Home, SnapDir: c.SnapshotDir, TrendsPath: c.TrendsDB,
			Days: 90, Warn: c.Warn, T0: c.Now()}
		e.CacheRoot = store.ColCacheRoot(e)
		if e.CacheRoot != "" {
			transcript.ColComputeCacheOnce.Do(func() { transcript.InitComputeCache(e.CacheRoot) })
		}
		return e
	}).(*store.ColEnv)
}

// dbDetectRecentSessions mirrors audit.py:4252-4295 of generate_coach_data(components, trends) for
// the Claude runtime: components is measure_components()'s dict (the snapshot unit's
// "components"). It returns the triaged findings (each a run_all_detectors dict), the number of
// messages scanned and the transcripts it read.
func dbDetectRecentSessions(c *dbcore.DbCtx, components any) (res dbDetectSessionsResult) {
	defer dbcore.DbGuard(dbcore.DbDetectGuard)
	e := dbDetectColEnv(c)
	files := collect.ColFindAllJSONLDays(e, 7)
	if len(files) > 10 {
		files = files[:10]
	}
	for _, f := range files {
		res.RecentFiles = append(res.RecentFiles, f.Path)
	}
	md := dbDetectClaudeMDContent(c, components)
	res.TotalMessages = pyx.I(0)
	var all []pyx.JsonObj
	for _, path := range res.RecentFiles {
		parsed := ledger.ColParseSession(e, path)
		if parsed == nil {
			continue
		}
		tin, ok := pyx.PtQNumOf(pyx.PtQGet(parsed, "total_input_tokens", int64(0)))
		if !ok {
			pyx.PtQFail("db_detect_total_input_not_number")
		}
		if !pyx.GT(tin, pyx.I(0)) {
			continue
		}
		parsed = quality.JsonObjSet(parsed, "jsonl_path", path)
		parsed = quality.JsonObjSet(parsed, "claude_md_content", md)
		turns, ok := keepwarm.ColTurns(e, path)
		if !ok {
			pyx.PtQFail("db_detect_turns_unavailable") // Python parses the transcript itself
		}
		if turns == nil {
			turns = []any{}
		}
		parsed = quality.JsonObjSet(parsed, "turns", turns)
		mc, ok := pyx.PtQNumOf(pyx.PtQGet(parsed, "message_count", int64(0)))
		if !ok {
			pyx.PtQFail("db_detect_message_count_not_number")
		}
		res.TotalMessages = pyx.AddN(res.TotalMessages, mc)
		all = append(all, dbDetectRunAll(c, parsed)...)
	}
	res.Triaged = dbDetectTriage(dbDetectBestByName(all))
	return res
}

// dbDetectClaudeMDContent is the CLAUDE.md text generate_coach_data hands cache_instability
// (audit.py:4256-4273): the first existing component with content, else the first readable
// CLAUDE.md of CLAUDE_DIR, home and cwd; at most 50,000 characters.
func dbDetectClaudeMDContent(c *dbcore.DbCtx, components any) string {
	if components == nil {
		pyx.PtQFail("db_detect_no_components")
	}
	content := ""
	for _, key := range []string{"claude_md_global", "claude_md_home", "claude_md_project", "claude_md_dotclaude"} {
		comp, present := dbcore.DbGet(components, key)
		if !present {
			continue
		}
		if _, isDict := comp.(pyx.JsonObj); !isDict {
			pyx.PtQFail("db_detect_md_component_not_dict")
		}
		ex, _ := dbcore.DbGet(comp, "exists")
		ct, _ := dbcore.DbGet(comp, "content")
		if pyx.PtQTruthy(ex) && pyx.PtQTruthy(ct) {
			s, ok := ct.(string)
			if !ok {
				pyx.PtQFail("db_detect_md_content_not_str")
			}
			content = s
			break
		}
	}
	if content == "" {
		cwd := c.Env.Cwd
		if cwd == "" {
			pyx.PtQFail("db_detect_no_cwd") // Path.cwd() raises out of the coach
		}
		for _, p := range []string{filepath.Join(c.ClaudeDir, "CLAUDE.md"), filepath.Join(c.Home, "CLAUDE.md"), filepath.Join(cwd, "CLAUDE.md")} {
			if _, err := os.Stat(p); err != nil {
				continue
			}
			if data, err := os.ReadFile(p); err == nil {
				content = pyx.RuneHead(dbDetectText(data), 50_000)
			}
			if content != "" {
				break
			}
		}
	}
	return pyx.RuneHead(content, 50_000)
}
