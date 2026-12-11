//go:build windows

package dbcore

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ssStructISODateRe = pyx.LazyRe(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// ssStructIsDay is date.fromisoformat(day).isoformat() == day.
func ssStructIsDay(day string) bool {
	if !ssStructISODateRe().MatchString(day) {
		return false
	}
	t, err := time.Parse("2006-01-02", day)
	return err == nil && t.Year() >= 1
}

// SsStructActivityCoverage is session_activity.activity_coverage(conn).
func SsStructActivityCoverage(db *platform.SqlDB) (pyx.JsonObj, error) {
	info, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for _, r := range info {
		if n, ok := r[1].(string); ok {
			cols[n] = true
		}
	}
	if !cols["daily_usage_json"] {
		return pyx.JsonObj{{K: "complete", V: false}, {K: "undated_sessions", V: int64(0)}}, nil
	}
	parent := "NULL"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	rows, err := db.Query("SELECT daily_usage_json," + parent + " FROM session_log")
	if err != nil {
		return nil, err
	}
	var incomplete int64
	for _, r := range rows {
		var usage pyx.JsonObj
		isDict := false
		switch raw := r[0].(type) {
		case string:
			v, err := pyx.JsonLoads(raw)
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("daily_usage_json this port cannot judge")
			}
			if err == nil {
				usage, isDict = v.(pyx.JsonObj)
			}
		case []byte:
			pyx.PtQFail("daily_usage_json stored as a blob")
		}
		if !isDict || (len(usage) == 0 && r[1] == nil) {
			incomplete++
			continue
		}
		days := 0
		for _, kv := range usage {
			if _, ok := kv.V.(pyx.JsonObj); ok && ssStructIsDay(kv.K) {
				days++
			}
		}
		if days != len(usage) {
			incomplete++
		}
	}
	return pyx.JsonObj{{K: "complete", V: incomplete == 0}, {K: "undated_sessions", V: incomplete}}, nil
}
