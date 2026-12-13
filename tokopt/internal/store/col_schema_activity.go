package store

// col_schema_activity.go: the activity-dating schema and its one-time
// migration.
//
//   - session_activity.ensure_activity_schema / ensure_activity_view
//     (session_activity.py:40-126): the six activity columns, schema_migrations,
//     the drop of a persistent session_activity view, and the per-connection
//     TEMP view session_activity.
//   - session_activity.repair_activity_dates / activity_days / activity_bounds
//     (session_activity.py:7-21, 129-169).
//   - trends._snapshot_activity_dating_prestate (trends.py:653) and
//     trends._archive_pre_activity_state_files (trends.py:675).

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const colActivityDatingJournal = "activity_dating_v1_journal" // measure._ACTIVITY_DATING_JOURNAL

// colActivityAggregateTables is measure._ACTIVITY_AGGREGATE_TABLES.
var colActivityAggregateTables = []string{"daily_stats", "model_daily", "skill_daily", "subagent_daily"}

// ColEnsureActivitySchema is ensure_activity_schema(conn). Python lets every
// error propagate (no try around the call in _init_trends_db).
func ColEnsureActivitySchema(db *platform.SQLDB) error {
	cols, err := ColTableColumns(db, "session_log")
	if err != nil {
		return err
	}
	for _, c := range [][2]string{{"first_activity_day", "TEXT"}, {"last_activity_day", "TEXT"},
		{"transcript_mtime", "REAL"}, {"parent_daily_usage_json", "TEXT"},
		{"daily_calls_json", "TEXT"}, {"daily_metrics_json", "TEXT"}, {"messages_version", "INTEGER"}} {
		if cols[c[0]] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE session_log ADD COLUMN " + c[0] + " " + c[1]); err != nil {
			if !platform.IsOperational(err) {
				return err
			}
			now, err2 := ColTableColumns(db, "session_log")
			if err2 != nil {
				return err2
			}
			if !now[c[0]] {
				return err
			}
		}
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY)"); err != nil {
		return err
	}
	row, err := db.QueryRow("SELECT 1 FROM main.sqlite_master WHERE type='view' AND name='session_activity'")
	if err != nil {
		return err
	}
	if row != nil {
		if _, err := db.Exec("DROP VIEW main.session_activity"); err != nil {
			return err
		}
	}
	return ColEnsureActivityView(db)
}

// ColEnsureActivityView is ensure_activity_view(conn): the connection-local
// session_activity projection.
//
// A connection with db.Activity.Materialize set (the dashboard build's) gets
// a TEMP table of the view's rows instead: every query of the view expands
// json_each over all of session_log, and the build runs dozens. The table is
// filled in the view's own row order and has no index, so a query scans it in
// the order the view gave. It is rebuilt here when this connection wrote rows
// (total_changes) or another one committed (data_version) since; an owner
// opts in only where no write runs between this call and its queries. When
// the copy cannot be made, the connection goes back to the view.
func ColEnsureActivityView(db *platform.SQLDB) error {
	if db.Activity.Materialize {
		if colEnsureActivityTable(db) == nil {
			return nil
		}
		db.Activity = platform.SQLActivity{}
		// What is there may be the table copy or a view: DROP TABLE refuses a
		// view, so each is dropped by its own kind.
		row, err := db.QueryRow("SELECT type FROM sqlite_temp_master WHERE name='session_activity' AND type IN ('table', 'view')")
		if err != nil {
			return err
		}
		if row != nil {
			stmt := "DROP TABLE temp.session_activity"
			if t, _ := row[0].(string); t == "view" {
				stmt = "DROP VIEW temp.session_activity"
			}
			if _, err := db.Exec(stmt); err != nil {
				return err
			}
		}
	}
	row, err := db.QueryRow("SELECT 1 FROM sqlite_temp_master WHERE type='view' AND name='session_activity'")
	if err != nil {
		return err
	}
	if row != nil {
		return nil
	}
	columns, err := ColTableColumns(db, "session_log")
	if err != nil {
		return err
	}
	return colExecView(db, colActivityViewSQL(columns))
}

// colActivitySource is the view a materialized session_activity is copied from.
const colActivitySource = "session_activity_src"

// colEnsureActivityTable makes temp.session_activity a current table copy of
// the view (ColEnsureActivityView).
func colEnsureActivityTable(db *platform.SQLDB) error {
	a := &db.Activity
	row, err := db.QueryRow("PRAGMA data_version")
	if err != nil {
		return err
	}
	if row == nil {
		return errors.New("PRAGMA data_version: no row")
	}
	version, ok := row[0].(int64)
	if !ok {
		return errors.New("PRAGMA data_version: not an integer")
	}
	if a.Built && version == a.DataVersion && db.TotalChanges() == a.Changes {
		return nil
	}
	if a.Built {
		if _, err := db.Exec("DROP TABLE temp.session_activity"); err != nil {
			return err
		}
		a.Built = false
	} else {
		src, err := db.QueryRow("SELECT 1 FROM sqlite_temp_master WHERE type='view' AND name='" + colActivitySource + "'")
		if err != nil {
			return err
		}
		if src == nil {
			columns, err := ColTableColumns(db, "session_log")
			if err != nil {
				return err
			}
			if err := colExecView(db, colActivityViewSQLNamed(columns, colActivitySource)); err != nil {
				return err
			}
		}
		if _, err := db.Exec("DROP VIEW IF EXISTS temp.session_activity"); err != nil {
			return err
		}
	}
	if _, err := db.Exec("CREATE TEMP TABLE session_activity AS SELECT * FROM temp." + colActivitySource); err != nil {
		return err
	}
	*a = platform.SQLActivity{Materialize: true, Built: true, DataVersion: version, Changes: db.TotalChanges()}
	return nil
}

func colExecView(db *platform.SQLDB, sql string) error {
	_, err := db.Exec(sql)
	return err
}

// colActivityViewSQL builds the CREATE TEMP VIEW statement of
// ensure_activity_view for a session_log with these columns.
func colActivityViewSQL(columns map[string]bool) string {
	return colActivityViewSQLNamed(columns, "session_activity")
}

// colActivityViewSQLNamed is colActivityViewSQL for a view of another name.
func colActivityViewSQLNamed(columns map[string]bool, name string) string {
	source := func(name, def string) string {
		if columns[name] {
			return "s." + name
		}
		return def
	}
	total := func(field string) string {
		return "COALESCE((SELECT SUM(COALESCE(json_extract(value, '$." + field + "'),0)) FROM json_each(d.value)),0)"
	}
	fresh, read, write, output := total("fresh_input"), total("cache_read"), total("cache_create"), total("output")
	inp := "(" + fresh + "+" + read + "+" + write + ")"
	modelMix := "(SELECT json_group_object(key, COALESCE(json_extract(value,'$.fresh_input'),0)+COALESCE(json_extract(value,'$.cache_create'),0)+COALESCE(json_extract(value,'$.output'),0)+COALESCE(json_extract(value,'$.unsplit'),0)) FROM json_each(d.value))"

	var names []string
	exprs := map[string]string{}
	set := func(name, expr string) {
		if _, ok := exprs[name]; !ok {
			names = append(names, name)
		}
		exprs[name] = expr
	}
	calls := source("daily_calls_json", "NULL")
	set("date", "d.key")
	set("input_tokens", inp)
	set("output_tokens", output)
	set("cache_hit_rate", "CASE WHEN "+inp+">0 THEN 1.0*"+read+"/"+inp+" ELSE 0 END")
	set("cache_create_1h_tokens", total("cache_create_1h"))
	set("cache_create_5m_tokens", "("+write+"-"+total("cache_create_1h")+")")
	set("model_usage_json", modelMix)
	set("all_model_usage_json", modelMix)
	set("model_usage_breakdown_json", "d.value")
	set("daily_usage_json", "json_object(d.key, json(d.value))")
	set("api_calls", "json_extract("+calls+", '$.\"' || d.key || '\"')")
	set("api_calls_known", "CASE WHEN "+calls+" IS NOT NULL AND json_valid("+calls+") THEN 1 ELSE 0 END")
	for _, cd := range [][2]string{{"message_count", "0"}, {"duration_minutes", "0"}, {"skills_json", "'{}'"},
		{"subagents_json", "'{}'"}, {"tool_calls_json", "'{}'"}, {"stale_waste_tokens", "0"},
		{"quality_score", "NULL"}, {"quality_grade", "NULL"}, {"avg_call_gap_seconds", "NULL"},
		{"max_call_gap_seconds", "NULL"}, {"p95_call_gap_seconds", "NULL"}} {
		set(cd[0], "CASE WHEN d.key="+source("date", "NULL")+" THEN "+source(cd[0], cd[1])+" ELSE "+cd[1]+" END")
	}
	metricsCol := source("daily_metrics_json", "NULL")
	for _, name := range []string{"message_count", "duration_minutes", "skills_json", "subagents_json", "tool_calls_json"} {
		key := strings.TrimSuffix(name, "_json")
		set(name, "COALESCE(json_extract("+metricsCol+", '$.\"' || d.key || '\"."+key+"'), "+exprs[name]+")")
	}
	for _, name := range []string{"id", "jsonl_path", "project", "is_sidechain", "session_uuid", "slug", "topic",
		"collected_at", "version", "usage_parser_version", "messages_version"} {
		def := "NULL"
		if name == "id" {
			def = "s.rowid"
		}
		set(name, source(name, def))
	}
	metric := map[string]string{}
	for k, v := range exprs {
		metric[k] = v
	}
	for _, kv := range [][2]string{{"input_tokens", "0"}, {"output_tokens", "0"}, {"cache_hit_rate", "0"},
		{"cache_create_1h_tokens", "0"}, {"cache_create_5m_tokens", "0"}, {"model_usage_json", "'{}'"},
		{"all_model_usage_json", "'{}'"}, {"model_usage_breakdown_json", "'{}'"}, {"daily_usage_json", "'{}'"}} {
		metric[kv[0]] = kv[1]
	}
	proj := func(m map[string]string) string {
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = m[n] + ` AS "` + n + `"`
		}
		return strings.Join(parts, ", ")
	}
	usage := "COALESCE(" + source("daily_usage_json", "NULL") + "," + source("parent_daily_usage_json", "NULL") + ")"
	metrics := metricsCol
	dayOK := "length(d.key)=10 AND d.key GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]' " +
		"AND date(d.key)=d.key AND d.type='object'"
	return "CREATE TEMP VIEW " + name + " AS\n" +
		"        SELECT " + proj(exprs) + "\n" +
		"        FROM main.session_log s, json_each(CASE WHEN json_valid(" + usage + ")\n" +
		"             THEN " + usage + " ELSE '{}' END) d\n" +
		"        WHERE " + dayOK + "\n" +
		"        UNION ALL\n" +
		"        SELECT " + proj(metric) + "\n" +
		"        FROM main.session_log s, json_each(CASE WHEN json_valid(" + metrics + ")\n" +
		"             THEN " + metrics + " ELSE '{}' END) d\n" +
		"        WHERE " + dayOK + "\n" +
		"          AND CASE WHEN json_valid(" + usage + ")\n" +
		"               THEN json_extract(" + usage + ", '$.\"' || d.key || '\"') END IS NULL"
}

// ColActivityDay: date.fromisoformat(day).isoformat() == day (a canonical
// YYYY-MM-DD date of years 1-9999).
func ColActivityDay(day string) bool {
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return false
	}
	for i, c := range []byte(day) {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	y, _ := strconv.Atoi(day[:4])
	m, _ := strconv.Atoi(day[5:7])
	d, _ := strconv.Atoi(day[8:])
	if y < 1 || m < 1 || m > 12 || d < 1 {
		return false
	}
	dim := []int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[m-1]
	if m == 2 && (y%4 == 0 && (y%100 != 0 || y%400 == 0)) {
		dim = 29
	}
	return d <= dim
}

// ColActivityDays is activity_days(usage) for a dict: its valid day keys
// holding a dict, sorted.
func ColActivityDays(usage pyx.Dict) []string {
	var days []string
	for _, kv := range usage {
		if _, isDict := kv.V.(pyx.Dict); isDict && ColActivityDay(kv.K) {
			days = append(days, kv.K)
		}
	}
	sort.Strings(days)
	return days
}

// colRepairActivityDates is repair_activity_dates(conn). It opens BEGIN
// IMMEDIATE and leaves the transaction open when it returns true.
func colRepairActivityDates(db *platform.SQLDB) (bool, error) {
	row, err := db.QueryRow("SELECT 1 FROM schema_migrations WHERE name='activity_dating_v1'")
	if err != nil {
		return false, err
	}
	if row != nil {
		return false, nil
	}
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		return false, err
	}
	row, err = db.QueryRow("SELECT 1 FROM schema_migrations WHERE name='activity_dating_v1'")
	if err != nil {
		return false, err
	}
	if row != nil {
		return false, db.Commit()
	}
	columns, err := ColTableColumns(db, "session_log")
	if err != nil {
		return false, err
	}
	col := func(name string) string {
		if columns[name] {
			return name
		}
		return "NULL"
	}
	rows, err := db.Query("SELECT id,daily_usage_json," + col("parent_daily_usage_json") + "," +
		col("daily_metrics_json") + "," + col("api_calls") + "," + col("daily_calls_json") + " FROM session_log")
	if err != nil {
		return false, err
	}
	updates := [][]any{}
	var callUpdates [][]any
	for _, r := range rows {
		sid := r[0]
		var maps []pyx.Dict
		fullyDated := true
		for _, src := range r[1:4] {
			text := "{}"
			switch v := src.(type) {
			case nil:
			case string:
				if v != "" {
					text = v
				}
			case []byte:
				ColFail("schema_activity_blob_json") // json.loads(bytes) detects UTF-16/32
			default:
				// json.loads(int/float) raises TypeError: usage None.
				fullyDated = false
				maps = append(maps, nil)
				continue
			}
			parsed, perr := pyx.Loads(text)
			if perr == pyx.ErrPyJSONUnsure {
				ColFail("schema_activity_json_unsure")
			}
			obj, isDict := parsed.(pyx.Dict)
			if perr != nil || !isDict {
				fullyDated = false
				maps = append(maps, nil)
				continue
			}
			if len(ColActivityDays(obj)) != len(obj) {
				fullyDated = false
			}
			maps = append(maps, obj)
		}
		set := map[string]bool{}
		for _, m := range maps {
			for _, d := range ColActivityDays(m) {
				set[d] = true
			}
		}
		days := make([]string, 0, len(set))
		for d := range set {
			days = append(days, d)
		}
		sort.Strings(days)
		var first, last any
		lastDate := ""
		if len(days) > 0 {
			first, last, lastDate = days[0], days[len(days)-1], days[len(days)-1]
		}
		updates = append(updates, []any{first, last, lastDate, sid})
		if r[5] == nil && len(days) == 1 && fullyDated {
			var calls int64
			switch v := r[4].(type) {
			case int64:
				calls = v
			case float64:
				if math.IsInf(v, 0) || math.IsNaN(v) {
					return false, errors.New("cannot convert float infinity to integer")
				}
				calls = int64(math.Trunc(v))
			default:
				continue
			}
			callUpdates = append(callUpdates, []any{`{"` + days[0] + `": ` + strconv.FormatInt(calls, 10) + `}`, sid})
		}
	}
	if _, err := ColExecMany(db, "UPDATE session_log SET first_activity_day=?,last_activity_day=?,date=? WHERE id=?", updates); err != nil {
		return false, err
	}
	if len(callUpdates) > 0 {
		if _, err := ColExecMany(db, "UPDATE session_log SET daily_calls_json=? WHERE id=?", callUpdates); err != nil {
			return false, err
		}
	}
	return true, nil
}

// colSnapshotActivityDatingPrestate is _snapshot_activity_dating_prestate(conn, old_rows).
func colSnapshotActivityDatingPrestate(db *platform.SQLDB, oldRows [][]any) error {
	if _, err := db.Exec("DROP TABLE IF EXISTS " + colActivityDatingJournal); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE " + colActivityDatingJournal + " (" +
		"jsonl_path TEXT PRIMARY KEY, old_date TEXT, " +
		"old_first_activity_day TEXT, old_last_activity_day TEXT, old_daily_calls_json TEXT)"); err != nil {
		return err
	}
	if oldRows == nil {
		oldRows = [][]any{}
	}
	if _, err := ColExecMany(db, "INSERT INTO "+colActivityDatingJournal+" "+
		"(jsonl_path, old_date, old_first_activity_day, old_last_activity_day, old_daily_calls_json) "+
		"VALUES (?, ?, ?, ?, ?)", oldRows); err != nil {
		return err
	}
	for _, table := range colActivityAggregateTables {
		backup := table + "_pre_activity_v1"
		if _, err := db.Exec("DROP TABLE IF EXISTS " + backup); err != nil {
			return err
		}
		if _, err := db.Exec("CREATE TABLE " + backup + " AS SELECT * FROM " + table); err != nil {
			return err
		}
	}
	return nil
}

// colArchivePreActivityStateFiles is _archive_pre_activity_state_files().
func colArchivePreActivityStateFiles(e *ColEnv) error {
	for _, name := range []string{"baseline_state.json", "workload_anchor.json", "workload_anchor_pretool.json",
		"weekly_full_value.json", "subagent_pool.json", "compact_advice_cache.json"} {
		path := filepath.Join(e.SnapDir, name)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if colActivityBasisCurrent(path) {
			continue
		}
		retained := path + ".pre-activity-v1"
		for suffix := 2; ; suffix++ {
			if _, err := os.Stat(retained); err != nil {
				break
			}
			retained = path + ".pre-activity-v1." + strconv.Itoa(suffix)
		}
		if err := os.Rename(path, retained); err != nil {
			return err
		}
	}
	return nil
}

// colActivityBasisCurrent: json.loads(path.read_text()).get("activity_basis") == 1,
// False on OSError / ValueError / AttributeError. read_text() decodes with the
// locale codec: only ASCII files are judged here.
func colActivityBasisCurrent(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, b := range data {
		if b >= 0x80 {
			ColFail("schema_activity_archive_nonascii_state_file")
		}
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	v, err := pyx.Loads(text)
	if err == pyx.ErrPyJSONUnsure {
		ColFail("schema_activity_archive_json_unsure")
	}
	obj, ok := v.(pyx.Dict)
	if err != nil || !ok {
		return false
	}
	switch b := pyx.DictGetOr(obj, "activity_basis", nil).(type) {
	case bool:
		return b
	case float64: // NaN/Infinity literals
		return b == 1
	case json.Number:
		lit := b.String()
		if !strings.ContainsAny(lit, ".eE") {
			return lit == "1" // int: JSON has no leading zeros
		}
		f, _ := strconv.ParseFloat(lit, 64)
		return f == 1
	}
	return false
}
