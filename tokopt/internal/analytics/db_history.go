package analytics

// db_history.go: the persisted history window of the dashboard.
// Mirrors skills/token-optimizer/scripts/_measure/dashboard_history.py.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbDefaultDays = 30
	DbMaxDays     = 365000
)

// DbLoadDays is resolve_days(load(runtime_dir), db_path): the window of a build.
func DbLoadDays(c *dbcore.DbCtx) int {
	path := filepath.Join(c.RuntimeDir, "token-optimizer", "dashboard-history.json")
	if st, err := os.Lstat(path); err != nil || st.Mode()&os.ModeSymlink != 0 || st.Size() > 1024 {
		return dbDefaultDays
	}
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return dbDefaultDays
	}
	v, _ := dbcore.DbGet(f.V, "days")
	switch x := v.(type) {
	case string:
		if x == "all" {
			return DbAllDays(c)
		}
	case json.Number: // type(value) is int: a float or bool is not valid
		if n, err := strconv.Atoi(string(x)); err == nil && n >= 1 && n <= DbMaxDays {
			return n
		}
	}
	return dbDefaultDays
}

// DbAllDays is the "all" window: from the earliest activity day in trends.db
// (1900-01-01 without one).
func DbAllDays(c *dbcore.DbCtx) int {
	var earliest time.Time
	note := func(s string) bool { // date.fromisoformat; false = ValueError
		for _, layout := range []string{"2006-01-02", "20060102"} {
			if d, err := time.Parse(layout, s); err == nil {
				if earliest.IsZero() || d.Before(earliest) {
					earliest = d
				}
				return true
			}
		}
		if len(s) >= 7 && (s[4] == 'W' || s[4] == '-' && s[5] == 'W') {
			pyx.PtQFail("db_history_iso_week_date")
		}
		return false
	}
	if db, ok := platform.SqlConnectRO(c.TrendsDB, 5*time.Second); ok {
		defer db.Close()
		dbScanActivityDays(db, note)
	}
	if earliest.IsZero() {
		earliest = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	days := int((dbcore.DbDate(c.Now(), c.Loc).Unix()-earliest.Unix())/86400) + 1
	return max(dbDefaultDays, days)
}

// dbScanActivityDays stops at the first error Python's outer except would catch.
func dbScanActivityDays(db *platform.SqlDB, note func(string) bool) {
	info, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		return
	}
	columns := map[string]bool{}
	for _, row := range info {
		if name, ok := row[1].(string); ok {
			columns[name] = true
		}
	}
	for _, column := range []string{"date", "first_activity_day"} {
		if !columns[column] {
			continue
		}
		row, err := db.QueryRow("SELECT MIN(" + column + ") FROM session_log")
		if err != nil || row == nil {
			return
		}
		if !dbTruthyCell(row[0]) {
			continue
		}
		s, ok := row[0].(string)
		if !ok || !note(pyx.RuneHead(s, 10)) {
			return
		}
	}
	for _, column := range []string{"daily_usage_json", "parent_daily_usage_json", "daily_calls_json"} {
		if !columns[column] {
			continue
		}
		condition := ""
		if columns["first_activity_day"] {
			condition = " WHERE first_activity_day IS NULL"
		}
		rows, err := db.Query("SELECT " + column + " FROM session_log" + condition)
		if err != nil {
			return
		}
		for _, row := range rows {
			raw, ok := row[0].(string)
			if !ok {
				if dbTruthyCell(row[0]) {
					pyx.PtQFail("db_history_non_text_day_map")
				}
				continue
			}
			if raw == "" {
				continue
			}
			v, err := pyx.JsonLoads(raw)
			if err != nil {
				continue
			}
			switch m := v.(type) {
			case pyx.JsonObj:
				for _, kv := range m {
					if !note(kv.K) {
						break
					}
				}
			case []any:
				for _, e := range m {
					if s, ok := e.(string); !ok || !note(s) {
						break
					}
				}
			}
		}
	}
}

// dbTruthyCell is bool() of a SQLite column value.
func dbTruthyCell(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []byte:
		return len(x) > 0
	}
	return true
}
