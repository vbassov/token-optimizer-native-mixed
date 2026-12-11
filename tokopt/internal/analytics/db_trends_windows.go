package analytics

// db_trends_windows.go: the trends unit (dashboard-contract.md, unit "trends"): the
// dashboard's usage-trends dict (key "trends").
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	dashboard._collect_trends_data          DbTrendsCollectData
//	dashboard._collect_trends_from_db       dbTrendsFromDB
//	sessions._read_path_upkeep              dbTrendsUpkeep
//	dashboard._collect_trends_from_jsonl    dbTrendsFromJSONL
//	dashboard._collect_git_commits          dbTrendsGitCommits
//	ttl_period.base_trends                  dbTrendsBase (the small-ttl unit's input)
//	_query_trends_db and its helpers        db_trends_query_windows.go
//	first_call_context.collect              db_trends_fcc_windows.go
//	setup_step.collect                      db_trends_setup_windows.go
//
// generate_standalone_dashboard wraps _collect_trends_data in `except Exception: trends = None`.
// Python exceptions are modelled as dbcore.DbTrendsRaise panics (plus the dbcore.SsStructRaise and store.ColDBError
// the reused helpers raise); dbTrendsTry catches them and names the class, so each except clause
// is a class test. A hand-off (pyx.PtQFail, or the collect helpers' store.ColHandoff / pyx.FallbackErr turned
// into one) is never caught there: the native build then falls back to Python.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	ledgerpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "trends", Keys: []string{"trends"}, Deps: []string{"snapshot"}, Build: dbTrendsBuild})
}

func dbTrendsBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbTrendsGuard)
	if c.Days <= 0 {
		pyx.PtQFail("db_trends_days_unresolved")
	}
	var res any
	if cls := dbTrendsTry(func() { res = DbTrendsCollectData(c, c.Days) }); cls != "" {
		res = nil // except Exception: trends = None
	}
	return pyx.JsonObj{{K: "trends", V: res}}, nil
}

// ---- Python exceptions ----------------------------------------------------------------------

func dbTrendsThrow(class string) { panic(dbcore.DbTrendsRaise{Class: class}) }

// dbTrendsTry runs fn and returns the class of the Python exception that escaped it ("" when
// none did). sqlite3 errors the collect helpers raise (store.ColDBError) are "sqlite3.Error".
func dbTrendsTry(fn func()) string {
	exc, _ := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbcore.DbTrendsRaise, dbcore.SsStructRaise, store.ColDBError:
			return true
		}
		return false
	})
	return dbTrendsClass(exc)
}

// dbTrendsClass is the Python class of panic payload p, "" when p is not an
// exception the trends code catches.
func dbTrendsClass(p any) string {
	switch r := p.(type) {
	case dbcore.DbTrendsRaise:
		return r.Class
	case dbcore.SsStructRaise:
		class, _, _ := strings.Cut(r.What, ":")
		return class
	case store.ColDBError:
		return "sqlite3.Error"
	}
	return ""
}

// dbTrendsIsA is isinstance(exc, bases) for the classes this unit raises.
func dbTrendsIsA(class string, bases ...string) bool {
	for _, b := range bases {
		switch {
		case b == "Exception", b == class:
			return true
		case b == "ValueError" && (class == "UnicodeDecodeError" || class == "JSONDecodeError"):
			return true
		case b == "OSError" && (class == "PermissionError" || class == "FileNotFoundError"):
			return true
		}
	}
	return false
}

// ---- _collect_trends_data ----------------------------------------------------------------------

// DbTrendsCollectData is _collect_trends_data(days): the dict, or nil (None).
func DbTrendsCollectData(c *dbcore.DbCtx, days int) any {
	if res := dbTrendsFromDB(c, days); res != nil {
		fcc := dbTrendsFirstCallContext(c)
		res = quality.JsonObjSet(res, "first_call_context", fcc)
		res = quality.JsonObjSet(res, "git_commits", dbTrendsGitCommits(c, days))
		var steps pyx.JsonObj
		if dbTrendsTry(func() { steps = dbTrendsSetupSteps(c) }) == "" {
			merged := append(pyx.JsonObj{}, fcc...)
			merged = quality.JsonObjSet(merged, "setup_steps", steps)
			res = quality.JsonObjSet(res, "first_call_context", merged)
		} // except Exception: pass (the card renders without the measured steps)
		return res
	}
	if res := dbTrendsFromJSONL(c, days); res != nil {
		return quality.JsonObjSet(res, "git_commits", dbTrendsGitCommits(c, days))
	}
	return nil
}

// dbTrendsBase is ttl_period.base_trends(facade, days): the DB query, else the JSONL fallback.
func dbTrendsBase(c *dbcore.DbCtx, days int) pyx.JsonObj {
	if res := dbTrendsFromDB(c, days); res != nil {
		return res
	}
	return dbTrendsFromJSONL(c, days)
}

// dbTrendsFromDB is _collect_trends_from_db(days): nil when trends.db is missing, unusable or has
// nothing for the window. It writes what Python writes: _init_trends_db's migrations and the
// read-path upkeep (dedupe, metric and daily-usage backfills).
func dbTrendsFromDB(c *dbcore.DbCtx, days int) pyx.JsonObj {
	if !settings.SsStructExists(c.TrendsDB) {
		return nil
	}
	e := *dbDetectColEnv(c)
	e.DB = nil
	var db *platform.SqlDB
	switch cls := dbTrendsTry(func() { db = store.ColInitTrendsDB(&e) }); cls {
	case "":
	case "sqlite3.Error":
		return nil // conn.close() then raises NameError, swallowed: None
	default:
		dbTrendsThrow(cls)
	}
	defer func() {
		db.Close()
		e.DB = nil
	}()
	if _, err := db.Query("SELECT 1 FROM session_log LIMIT 1"); err != nil {
		return nil
	}
	var res pyx.JsonObj
	switch cls := dbTrendsTry(func() {
		dbTrendsUpkeep(c, &e, db, days)
		res = dbTrendsQuery(c, db, days)
	}); cls {
	case "":
		return res
	case "sqlite3.Error":
		return nil
	default:
		dbTrendsThrow(cls)
	}
	return nil
}

// dbTrendsUpkeep is sessions._read_path_upkeep(conn, days). The backfills read datetime.now()
// through collect.ColBfWallNow, pointed at this build's clock while they run.
func dbTrendsUpkeep(c *dbcore.DbCtx, e *store.ColEnv, db *platform.SqlDB, days int) {
	if _, err := db.Query("PRAGMA busy_timeout=200"); err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	saved := collect.ColBfWallNow
	collect.ColBfWallNow = func() time.Time { return c.Now().In(c.Loc) }
	defer func() { collect.ColBfWallNow = saved }()
	e.DB = db
	exc, _ := platform.CatchWhere(func() {
		if collect.ColDedupeSessionRows(db) > 0 {
			collect.ColRebuildAggregateTables(db)
		}
		if err := db.Commit(); err != nil {
			store.ColDBFail(err)
		}
		collect.ColBackfillSessionMetrics(e, days, 50)
		collect.ColBackfillDailyUsage(e, days, 3.0)
	}, func(p any) bool {
		switch p.(type) {
		case store.ColDBError, store.ColHandoff:
			return true
		}
		return false
	})
	switch x := exc.(type) {
	case store.ColDBError: // except sqlite3.Error: the upkeep is skipped
		_ = db.Rollback()
	case store.ColHandoff:
		pyx.PtQFail("db_trends_upkeep_" + dbcore.ColReasonSlug(x.Why))
	}
	_, _ = db.Query("PRAGMA busy_timeout=5000")
}

// dbTrendsFromJSONL is _collect_trends_from_jsonl(days), the fallback when trends.db has nothing:
// every transcript parsed into an in-memory session_log (one row per session, the most complete
// copy of each, request usage netted across sessions through an in-memory ledger), then the
// same _query_trends_db. Nothing is written to disk. A sqlite3.Error propagates (as in Python).
func dbTrendsFromJSONL(c *dbcore.DbCtx, days int) pyx.JsonObj {
	e := *dbDetectColEnv(c)
	e.DB = nil
	db, err := platform.SqlConnect(":memory:", 5*time.Second, false)
	if err != nil {
		store.ColDBFail(err)
	}
	defer db.Close()
	if err := db.Script(store.ColSchemaSQL); err != nil {
		store.ColDBFail(err)
	}
	if err := store.ColEnsureActivitySchema(db); err != nil {
		store.ColDBFail(err)
	}
	type best struct {
		rank   collect.ColRank
		f      collect.ColFile
		parsed pyx.JsonObj
	}
	var order []string
	bests := map[string]*best{}
	for _, f := range collect.ColFindAllJSONL(&e) {
		parsed := collect.ColParse(&e, f.Path)
		if !store.ColTruthy(parsed) {
			continue
		}
		key := collect.ColCanonicalUUID(f.Path)
		if key == "" {
			key = f.Path
		}
		rank := collect.ColSessionRank(collect.ColGet(parsed, "message_count"), collect.ColGet(parsed, "total_input_tokens"), collect.ColGet(parsed, "total_output_tokens"))
		prev, seen := bests[key]
		if !seen {
			order = append(order, key)
		}
		if !seen || rank.Cmp(prev.rank) > 0 {
			bests[key] = &best{rank, f, parsed}
		}
	}
	ledger := map[string]*collect.ColShare{}
	for _, key := range order {
		b := bests[key]
		path, original := b.f.Path, b.parsed
		subs := collect.ColDepSessionSubagentFiles(&e, path)
		parsed := original
		var daily, calls pyx.JsonObj
		if merged := collect.ColSessionMergedRequests(&e, path, original, subs); merged != nil {
			net, counted := collect.ColNetAndRecord(merged, ledger)
			parsed = collect.ColParsedNetOfCounted(original, counted, nil)
			daily = collect.ColClaimDailyUsage(net)
			calls = collect.ColDailyCalls(parsed, net)
		} else {
			daily = collect.ColSessionDailyUsage(&e, path, original, subs, true, nil, nil)
			calls = collect.ColDailyCalls(original, nil)
		}
		metrics := collect.ColSessionDailyMetrics(&e, parsed, subs)
		parentDaily := collect.ColGet(parsed, "daily_usage")
		bounds := collect.ColActivityBounds(daily, parentDaily, metrics)
		var date, first, last any = "", nil, nil
		if len(bounds) > 0 {
			date, first, last = bounds[len(bounds)-1], bounds[0], bounds[len(bounds)-1]
		}
		score, grade := collect.ColScoreSessionQuality(&e, parsed)
		sidechain := int64(0)
		if store.ColTruthy(collect.ColGet(parsed, "is_sidechain")) {
			sidechain = 1
		}
		values := []pyx.JsonKV{
			{K: "jsonl_path", V: path}, {K: "date", V: date},
			{K: "first_activity_day", V: first},
			{K: "last_activity_day", V: last},
			{K: "project", V: b.f.Project},
			{K: "duration_minutes", V: collect.ColGet(parsed, "duration_minutes")}, {K: "input_tokens", V: collect.ColGet(parsed, "total_input_tokens")},
			{K: "output_tokens", V: collect.ColGet(parsed, "total_output_tokens")}, {K: "message_count", V: collect.ColGet(parsed, "message_count")},
			{K: "api_calls", V: collect.ColGet(parsed, "api_calls")}, {K: "cache_hit_rate", V: collect.ColGet(parsed, "cache_hit_rate")},
			{K: "cache_create_1h_tokens", V: collect.ColGetDef(parsed, "total_cache_create_1h", int64(0))},
			{K: "cache_create_5m_tokens", V: collect.ColGetDef(parsed, "total_cache_create_5m", int64(0))},
			{K: "avg_call_gap_seconds", V: collect.ColGet(parsed, "avg_call_gap_seconds")},
			{K: "max_call_gap_seconds", V: collect.ColGet(parsed, "max_call_gap_seconds")},
			{K: "p95_call_gap_seconds", V: collect.ColGet(parsed, "p95_call_gap_seconds")},
			{K: "model_usage_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(collect.ColGet(parsed, "model_usage"), pyx.JsonObj{}))},
			{K: "model_usage_breakdown_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(collect.ColGet(parsed, "model_usage_breakdown"), pyx.JsonObj{}))},
			{K: "daily_usage_json", V: ledgerpkg.ColDumps(daily)}, {K: "parent_daily_usage_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(parentDaily, pyx.JsonObj{}))},
			{K: "daily_calls_json", V: ledgerpkg.ColDumps(calls)}, {K: "daily_metrics_json", V: ledgerpkg.ColDumps(metrics)},
			{K: "skills_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(collect.ColGet(parsed, "skills_used"), pyx.JsonObj{}))},
			{K: "subagents_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(collect.ColGet(parsed, "subagents_used"), pyx.JsonObj{}))},
			{K: "tool_calls_json", V: ledgerpkg.ColDumps(ledgerpkg.ColOr(collect.ColGet(parsed, "tool_calls"), pyx.JsonObj{}))},
			{K: "slug", V: collect.ColGet(parsed, "slug")}, {K: "topic", V: collect.ColGet(parsed, "topic")},
			{K: "quality_score", V: score},
			{K: "quality_grade", V: grade},
			{K: "is_sidechain", V: sidechain}, {K: "transcript_mtime", V: b.f.Mtime},
		}
		cols := make([]string, len(values))
		args := make([]any, len(values))
		for i, kv := range values {
			cols[i], args[i] = kv.K, kv.V
		}
		if _, err := db.Exec("INSERT INTO session_log ("+strings.Join(cols, ",")+") VALUES ("+
			strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")+")", collect.ColBindAll(args)...); err != nil {
			store.ColDBFail(err)
		}
	}
	collect.ColRebuildAggregateTables(db)
	return dbTrendsQuery(c, db, days)
}

// ---- _collect_git_commits --------------------------------------------------------------------------

// dbTrendsGitCommits is _collect_git_commits(days): {date: [{"repo", "commits"}]} from the git
// repos behind the project directories and the skill folders.
func dbTrendsGitCommits(c *dbcore.DbCtx, days int) pyx.JsonObj {
	cutoff := DbSmallNaive(c).AddDate(0, 0, -days).Format("2006-01-02")
	type repo struct{ path, name string }
	var repos []repo
	add := func(path, name string) {
		for i := range repos {
			if repos[i].path == path {
				repos[i].name = name
				return
			}
		}
		repos = append(repos, repo{path, name})
	}
	projects := filepath.Join(c.ClaudeDir, "projects")
	if settings.SsStructExists(projects) {
		names, ok := settings.SsStructListDir(projects)
		if !ok {
			dbTrendsThrow("OSError")
		}
		for _, name := range names {
			if !settings.SsStructIsDir(filepath.Join(projects, name)) {
				continue
			}
			rp := dbTrendsPathStr("/" + strings.ReplaceAll(strings.TrimLeft(name, "-"), "-", "/"))
			if settings.SsStructIsDir(rp) && settings.SsStructExists(filepath.Join(rp, ".git")) {
				add(rp, collect.ColCleanProjectName(name))
			}
		}
	}
	skills := filepath.Join(c.ClaudeDir, "skills")
	if settings.SsStructExists(skills) {
		names, ok := settings.SsStructListDir(skills)
		if !ok {
			dbTrendsThrow("OSError")
		}
		for _, name := range names {
			p := filepath.Join(skills, name)
			if settings.SsStructIsDir(p) && settings.SsStructExists(filepath.Join(p, ".git")) {
				add(p, name)
			}
		}
	}
	result := pyx.JsonObj{}
	for _, r := range repos {
		stdout, ok := dbTrendsGitLog(r.path, cutoff)
		if !ok || pyx.StripSpace(stdout) == "" {
			continue
		}
		for _, line := range strings.Split(pyx.StripSpace(stdout), "\n") {
			datePart, msg, found := strings.Cut(line, "|")
			if !found {
				continue
			}
			date := pyx.RuneHead(pyx.StripSpace(datePart), 10)
			entries, _ := pyx.JsonObjGet(result, date)
			list, _ := entries.([]any)
			var entry pyx.JsonObj
			idx := -1
			for i, it := range list {
				if o := it.(pyx.JsonObj); settings.SsStructObjVal(o, "repo") == r.name {
					entry, idx = o, i
					break
				}
			}
			if entry == nil {
				entry = pyx.JsonObj{{K: "repo", V: r.name}, {K: "commits", V: []any{}}}
			}
			commits, _ := settings.SsStructObjVal(entry, "commits").([]any)
			entry = quality.JsonObjSet(entry, "commits", append(commits, pyx.StripSpace(msg)))
			if idx >= 0 {
				list[idx] = entry
			} else {
				list = append(list, entry)
			}
			result = quality.JsonObjSet(result, date, list)
		}
	}
	return result
}

// dbTrendsGitRun runs git; a seam for the scenarios that have no repo.
var dbTrendsGitRun = func(dir, cutoff string) (stdout, stderr []byte, code int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "log", "--oneline", "--since="+cutoff, "--format=%ai|%s")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	if ctx.Err() != nil {
		return nil, nil, 0, ctx.Err() // TimeoutExpired
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), errb.Bytes(), ee.ExitCode(), nil
	}
	return out.Bytes(), errb.Bytes(), 0, err
}

// dbTrendsGitLog is the subprocess.run(..., text=True, timeout=10) of _collect_git_commits:
// stdout with universal newlines, ok=false where Python continues (OSError, TimeoutExpired, a
// non-zero exit). The dashboard runs in Python's UTF-8 mode (utf8_io.reexec_in_utf8_mode), so
// text=True decodes both streams as strict UTF-8, which is also git's default log encoding:
// non-ASCII commit messages are read as they are. Bytes that are not UTF-8 raise
// UnicodeDecodeError, which only generate_standalone_dashboard's `except Exception` catches.
func dbTrendsGitLog(dir, cutoff string) (string, bool) {
	stdout, stderr, code, err := dbTrendsGitRun(dir, cutoff)
	if err != nil {
		return "", false
	}
	for _, b := range [][]byte{stdout, stderr} {
		if !utf8.Valid(b) {
			dbTrendsThrow("UnicodeDecodeError")
		}
	}
	if code != 0 {
		return "", false
	}
	s := strings.ReplaceAll(string(stdout), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), true
}

// ---- shared value helpers ------------------------------------------------------------------------

// dbTrendsPathStr is str(Path(name)) on Windows: separators made backslashes, repeated ones and
// "." parts dropped, no trailing separator. A UNC path \\server\share\... keeps its drive as
// written and is always rooted (str(Path("//server/share")) is "\\server\share\"); a device
// path (\\?\..., \\.\...) or a UNC path without a server or share hands off.
func dbTrendsPathStr(name string) string {
	s := strings.ReplaceAll(name, "/", `\`)
	drive := ""
	root := false
	if strings.HasPrefix(s, `\\`) {
		server, rest, ok1 := strings.Cut(s[2:], `\`)
		share, tail, _ := strings.Cut(rest, `\`)
		if !ok1 || server == "" || share == "" || server == "?" || server == "." {
			pyx.PtQFail("db_trends_unc_path")
		}
		drive, s, root = `\\`+server+`\`+share, tail, true
	} else if len(s) >= 2 && s[1] == ':' && (s[0]|0x20) >= 'a' && (s[0]|0x20) <= 'z' {
		drive, s = s[:2], s[2:]
	}
	root = root || strings.HasPrefix(s, `\`)
	var parts []string
	for _, p := range strings.Split(s, `\`) {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	out := drive
	if root {
		out += `\`
	}
	out += strings.Join(parts, `\`)
	if out == "" {
		return "."
	}
	return out
}

// dbTrendsSessionKey is trends._make_session_key(jsonl_path).
func dbTrendsSessionKey(p any) any {
	if !dbTrendsSQLTruthy(p) {
		return nil
	}
	s, ok := p.(string)
	if !ok {
		pyx.PtQFail("db_trends_session_key_not_str")
	}
	sum := sha1.Sum([]byte(platform.ResolveLoose(s)))
	return hex.EncodeToString(sum[:])[:16]
}

// dbTrendsSQLTruthy is bool(v) for a value sqlite3 returned.
func dbTrendsSQLTruthy(v any) bool {
	if b, ok := v.([]byte); ok {
		return len(b) > 0
	}
	return pyx.PtQTruthy(v)
}

// dbTrendsRaw is a column value passed through (a blob would come out as bytes: handed off).
func dbTrendsRaw(v any) any {
	if _, ok := v.([]byte); ok {
		pyx.PtQFail("db_trends_blob_value")
	}
	return v
}

// DbTrendsOr0 is `v or 0` for a column value.
func DbTrendsOr0(v any) any {
	switch x := dbTrendsRaw(v).(type) {
	case nil:
		return int64(0)
	case int64:
		if x == 0 {
			return int64(0)
		}
	case float64:
		if x == 0 {
			return int64(0)
		}
	case string:
		if x == "" {
			return int64(0)
		}
	}
	return v
}

// DbTrendsN is a column value Python does arithmetic on (text would raise or repeat: handed off).
func DbTrendsN(v any) pyx.Num {
	switch x := v.(type) {
	case int64:
		return pyx.I(x)
	case float64:
		return pyx.Fl(x)
	}
	pyx.PtQFail("db_trends_arithmetic_on_non_number")
	return pyx.Num{}
}

// dbTrendsInt is int(v or 0) for a JSON or column value; TypeError / ValueError raise.
func dbTrendsInt(v any) int64 {
	n, ok := dbcore.DbPricingIntOrSkip(v)
	if !ok {
		dbTrendsThrow("TypeError")
	}
	return n
}

// dbTrendsLoadsOrEmpty is `json.loads(v) if v else {}` with JSONDecodeError / TypeError -> {}.
func dbTrendsLoadsOrEmpty(v any) any {
	if b, ok := v.([]byte); ok {
		if len(b) == 0 {
			return pyx.JsonObj{}
		}
		pyx.PtQFail("db_trends_json_blob")
	}
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	s, ok := v.(string)
	if !ok {
		return pyx.JsonObj{}
	}
	r, err := pyx.JsonLoads(s)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_trends_json_unsure")
	}
	if err != nil {
		return pyx.JsonObj{}
	}
	return r
}

// dbTrendsDict is v as a dict for .items() / .keys() (AttributeError otherwise).
func dbTrendsDict(v any) pyx.JsonObj {
	d, ok := v.(pyx.JsonObj)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	return d
}
