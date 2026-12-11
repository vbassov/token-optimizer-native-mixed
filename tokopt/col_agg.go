package main

// col_agg.go: aggregates, one-time migrations and the session-copy dedupe.
// Port of skills/token-optimizer/scripts/_measure/sessions.py:
// _safe_json_dict (1276), _rebuild_aggregate_tables (1285),
// _needs_model_daily_rebuild (1374), _needs_streaming_dedup_rebuild (1384),
// _migrate_model_daily (1397), _migrate_streaming_dedup (1419),
// _session_rank (1910), _dedupe_session_rows (2007).

import (
	"os"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colSafeJSONDict is _safe_json_dict(raw) for a column value.
func colSafeJSONDict(raw any) pyx.JsonObj {
	if !colTruthy(raw) {
		return pyx.JsonObj{}
	}
	s, ok := raw.(string)
	if !ok {
		if _, isBlob := raw.([]byte); isBlob {
			colFail("json_dict_of_blob")
		}
		return pyx.JsonObj{} // json.loads(int/float) raises TypeError: caught
	}
	v, err := pyx.JsonLoads(s)
	if err != nil {
		if err == pyx.ErrPyJSONDecode {
			return pyx.JsonObj{}
		}
		colFail("json_dict_unsure")
	}
	if o, ok := v.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}

// colRebuildAggregateTables is _rebuild_aggregate_tables(conn). It never
// commits (the caller's next commit is the only one: atomicity invariant).
func colRebuildAggregateTables(db *platform.SqlDB) {
	colDepEnsureActivitySchema(db)
	for _, t := range []string{"daily_stats", "model_daily", "skill_daily", "subagent_daily"} {
		_, err := db.Exec("DELETE FROM " + t)
		colMust(err)
	}
	_, err := db.Exec(`INSERT INTO daily_stats
               (date, session_count, total_input, total_output,
                total_duration, avg_cache_hit, avg_quality_score, worst_grade)
           SELECT date,
                  COUNT(*),
                  COALESCE(SUM(input_tokens), 0),
                  COALESCE(SUM(output_tokens), 0),
                  COALESCE(SUM(duration_minutes), 0),
                  COALESCE(AVG(cache_hit_rate), 0),
                  AVG(CASE WHEN quality_grade = '?' THEN NULL ELSE quality_score END),
                  SUBSTR('FDCBAS', MIN(NULLIF(INSTR('FDCBAS', quality_grade),0)),1)
           FROM session_activity
           GROUP BY date`)
	colMust(err)

	rows, err := db.Query(`SELECT date, skills_json, subagents_json,
                  model_usage_json, all_model_usage_json
           FROM session_activity`)
	colMust(err)
	var skills, models, subagents [][]any
	for _, r := range rows {
		date := r[0]
		for _, kv := range colSafeJSONDict(r[1]) {
			skills = append(skills, []any{date, kv.K, int64(1), colPyInt(kv.V)})
		}
		usage := colSafeJSONDict(r[4])
		if len(usage) == 0 {
			usage = colSafeJSONDict(r[3])
		}
		for _, kv := range usage {
			norm := ptQNormalizeModelName(kv.K)
			if norm == "" {
				continue
			}
			models = append(models, []any{date, norm, colPyInt(kv.V)})
		}
		for _, kv := range colSafeJSONDict(r[2]) {
			subagents = append(subagents, []any{date, kv.K, colPyInt(kv.V)})
		}
	}
	colMust(colClaimExecMany(db, `INSERT INTO skill_daily (date, skill, session_count, invocations)
               VALUES (?, ?, ?, ?)
               ON CONFLICT(date, skill) DO UPDATE SET
                 session_count = session_count + excluded.session_count,
                 invocations = invocations + excluded.invocations`, skills))
	colMust(colClaimExecMany(db, `INSERT INTO model_daily (date, model, total_tokens)
               VALUES (?, ?, ?)
               ON CONFLICT(date, model) DO UPDATE SET
                 total_tokens = total_tokens + excluded.total_tokens`, models))
	colMust(colClaimExecMany(db, `INSERT INTO subagent_daily (date, agent_type, spawn_count)
               VALUES (?, ?, ?)
               ON CONFLICT(date, agent_type) DO UPDATE SET
                 spawn_count = spawn_count + excluded.spawn_count`, subagents))
}

// colUserVersionBelow is _needs_model_daily_rebuild (v=2) /
// _needs_streaming_dedup_rebuild (v=3).
func colUserVersionBelow(db *platform.SqlDB, v int64) bool {
	row, err := db.QueryRow("PRAGMA user_version")
	if err != nil {
		if colDBErr(err) != nil {
			return false
		}
		panic(err)
	}
	n, _ := platform.SqlColInt(row[0])
	return n < v
}

// colMigrateModelDaily is _migrate_model_daily(conn, quiet). The non-quiet
// message prints _hint(...) (a resolved command line, not ported): the caller
// hands off before anything is written in that case.
func colMigrateModelDaily(e *colEnv, db *platform.SqlDB) {
	err := func() error {
		if _, err := db.Exec("PRAGMA user_version = 3"); err != nil {
			return err
		}
		if err := db.Commit(); err != nil {
			return err
		}
		if _, err := db.Exec("DELETE FROM model_daily"); err != nil {
			return err
		}
		return db.Commit()
	}()
	if err != nil {
		pe := colDBErr(err)
		if pe == nil {
			panic(err)
		}
		e.warn("  [Token Optimizer] model_daily migration failed: " + pe.Msg + "\n")
		return
	}
	if !e.Quiet {
		colEnvPrint(e, "[Token Optimizer] Migrated model_daily for corrected model attribution.")
		colEnvPrint(e, "  New sessions will have correct model mix. For full historical accuracy:")
		colEnvPrint(e, colMeasureHint("  python3 measure.py collect --rebuild"))
	}
}

// colMeasureHint is dashboard._hint(text) on Windows for a bare
// `python3 measure.py <subcommand>` hint: the prefix becomes _measure_cli(),
// `python "<resolved measure.py>"` (the tokopt binary once measure.py is gone).
// When measure.py cannot be located (no plugin root) or resolved the way
// Python resolves measure.__file__, the hint names this binary, which runs the
// same subcommand.
func colMeasureHint(text string) string {
	cli, ok := "", false
	if platform.PtPluginRoot != "" {
		cli, ok = rpMeasureCLI(platform.PtPluginRoot)
	}
	if !ok {
		cli = ptShellPath(rpBinPath(platform.PtPluginRoot))
	}
	return strings.ReplaceAll(text, "python3 measure.py", cli)
}

// colMigrateStreamingDedup is _migrate_streaming_dedup(conn, quiet): the
// one-time recount of a pre-5.4.9 database (user_version < 3).
//
// It clears what the transcripts re-derive (colRederivedTables) and keeps the
// hook-recorded savings: savings_events, compression_events, counted_reread.
// Python also deleted those (aa4567d1, "orphaned references inflate
// savings"); upstream R14 (98e1b125) dropped that for the rebuild but not
// here. The 5.4.9 streaming bug (cac1ddd8) was in transcript parsing: it kept
// the first streamed chunk of a request's output instead of the last, and left
// subagent output out of session_log. The event tables are kept, but their
// exact duplicates (equal in every column but the id) go: one row per event
// stays, the lowest id (colDedupeExactRows). counted_reread is keyed by
// event_key and cannot hold an exact duplicate; its rows for a removed event
// go with it.
func colMigrateStreamingDedup(e *colEnv, db *platform.SqlDB) {
	err := func() error {
		if _, err := db.Exec("PRAGMA user_version = 3"); err != nil {
			return err
		}
		if err := db.Commit(); err != nil {
			return err
		}
		if _, err := colSLExec(db, "DELETE FROM session_log", []any{}, nil); err != nil {
			return err
		}
		for _, t := range colRederivedTables {
			if _, err := db.Exec("DELETE FROM " + t); err != nil {
				return err
			}
		}
		for _, t := range []struct{ table, key string }{{"savings_events", "se:"}, {"compression_events", "ce:"}} {
			if err := colDedupeExactRows(db, t.table, t.key); err != nil {
				return err
			}
		}
		if err := db.Commit(); err != nil {
			return err
		}
		if !e.Quiet {
			colEnvPrint(e, "[Token Optimizer] Migrated to v5.4.9 streaming-aware token counting.")
			colEnvPrint(e, "  Old session data cleared; recorded savings kept, duplicates removed. Your next session will rebuild automatically.")
		}
		return nil
	}()
	if err != nil {
		pe := colDBErr(err)
		if pe == nil {
			panic(err)
		}
		e.warn("  [Token Optimizer] migration failed: " + pe.Msg + "\n")
	}
}

// colDedupeExactRows deletes the rows of table equal to an older row in every
// column but the primary key (NULLs equal, as GROUP BY has it), keeping the
// lowest rowid, and the counted_reread rows keyed keyPrefix+<removed id>.
// Idempotent: a second run finds nothing to delete. No commit.
func colDedupeExactRows(db *platform.SqlDB, table, keyPrefix string) error {
	info, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	var cols []string
	for _, r := range info {
		name, ok := r[1].(string)
		if !ok {
			continue
		}
		if pk, _ := platform.SqlColInt(r[5]); pk != 0 {
			continue // id: the rowid every row differs in
		}
		cols = append(cols, `"`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	}
	if len(cols) == 0 {
		return nil
	}
	sort.Strings(cols)
	dupes := "SELECT rowid AS rid FROM " + table + " WHERE rowid NOT IN (SELECT MIN(rowid) FROM " + table +
		" GROUP BY " + strings.Join(cols, ", ") + ")"
	if have, err := colTableColumns(db, "counted_reread"); err != nil {
		return err
	} else if have["event_key"] {
		if _, err := db.Exec("DELETE FROM counted_reread WHERE event_key IN (SELECT ? || rid FROM ("+dupes+"))", keyPrefix); err != nil {
			return err
		}
	}
	_, err = db.Exec("DELETE FROM " + table + " WHERE rowid IN (" + dupes + ")")
	return err
}

// colRank is _session_rank(message_count, input_tokens, output_tokens).
type colRank [3]int64

func colSessionRank(msgs, inp, out any) colRank {
	return colRank{colPyInt(msgs), colPyInt(inp), colPyInt(out)}
}

// cmp compares two ranks as Python tuples.
func (a colRank) cmp(b colRank) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// colDedupeSessionRows is _dedupe_session_rows(conn): the number of rows
// retired; 0 when a sqlite3.Error stops it.
func colDedupeSessionRows(db *platform.SqlDB) int {
	rows, err := db.Query(`SELECT id, session_uuid, message_count, input_tokens, output_tokens, jsonl_path, collected_at
               FROM session_log
               WHERE session_uuid IN (
                   SELECT session_uuid FROM session_log
                   WHERE session_uuid IS NOT NULL AND session_uuid != ''
                   GROUP BY session_uuid HAVING COUNT(*) > 1)`)
	if err != nil {
		if colDBErr(err) != nil {
			return 0
		}
		panic(err)
	}
	type best struct {
		rank   colRank
		onDisk bool
		rid    int64
	}
	bestBy := map[string]*best{}
	var order []string
	uuidOf := func(v any) (string, bool) {
		s, ok := v.(string)
		return s, ok
	}
	for _, r := range rows {
		uuid, ok := uuidOf(r[1])
		if !ok {
			colFail("session_uuid_not_str")
		}
		if pyx.PtExtractSessionUUID(uuid) == "" {
			continue
		}
		rid, ok := r[0].(int64)
		if !ok {
			colFail("session_log_id_not_int")
		}
		onDisk := false
		if colTruthy(r[5]) {
			p, ok := r[5].(string)
			if !ok {
				colFail("jsonl_path_not_str")
			}
			_, serr := os.Stat(p)
			onDisk = serr == nil
		}
		rank := colSessionRank(r[2], r[3], r[4])
		b := bestBy[uuid]
		better := b == nil
		if b != nil {
			c := rank.cmp(b.rank)
			switch {
			case c != 0:
				better = c > 0
			case onDisk != b.onDisk:
				better = onDisk
			default:
				better = rid > b.rid
			}
		}
		if better {
			if b == nil {
				order = append(order, uuid)
			}
			bestBy[uuid] = &best{rank, onDisk, rid}
		}
	}
	var losers, aliases [][]any
	loserIDs := map[int64]bool{}
	for _, r := range rows {
		uuid, _ := uuidOf(r[1])
		b := bestBy[uuid]
		if b == nil || r[0].(int64) == b.rid {
			continue
		}
		losers = append(losers, []any{r[0]})
		loserIDs[r[0].(int64)] = true
	}
	if len(losers) == 0 {
		return 0
	}
	var winners [][]any
	for _, u := range order {
		if b := bestBy[u]; b.onDisk {
			winners = append(winners, []any{b.rid})
		}
	}
	for _, r := range rows {
		if loserIDs[r[0].(int64)] {
			aliases = append(aliases, []any{r[5], r[1], r[6]})
		}
	}
	err = func() error {
		if err := colClaimExecMany(db, "INSERT OR REPLACE INTO session_log_aliases (jsonl_path, session_uuid, collected_at) VALUES (?, ?, ?)", aliases); err != nil {
			return err
		}
		if _, err := colSLExec(db, "DELETE FROM session_log WHERE id = ?", nil, losers); err != nil {
			return err
		}
		if len(winners) > 0 {
			if _, err := colSLExec(db, "UPDATE session_log SET daily_usage_json = NULL WHERE id = ?", nil, winners); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		if colDBErr(err) != nil {
			return 0
		}
		panic(err)
	}
	return len(losers)
}
