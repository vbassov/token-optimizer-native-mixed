package collect

// col_tail_study.go: output_reread.refresh_study(conn, deadline) on inline /
// full drains (sessions.py:2674-2680; output_reread.py:532-571). A fresh
// verbosity-study.json (under 20 h old) is kept; a due study is recomputed
// (col_tail_verbosity.go) and written with json.dumps(indent=1) through
// verbosity-study.tmp. Any exception of the study writes nothing.

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	colStepStudy = colTailStudy
}

const (
	colTailStudyMaxAgeUS = 20 * 3600 * 1_000_000 // STUDY_MAX_AGE_HOURS
	ColTailStudyStaleUS  = 7 * 86400 * 1_000_000 // STUDY_STALE_DAYS
)

func colTailStudy(e *store.ColEnv) {
	now := time.Now().UnixMicro() // datetime.now(timezone.utc), naive
	if made, ok := colTailLoadStudy(e, now); ok && now-made < colTailStudyMaxAgeUS {
		return
	}
	deadline := -1.0 // drain "full": None
	if e.Drain != "full" {
		deadline = ledger.Monotonic(e) + budgets(e).CountedSeconds
	}
	tables := ledger.ColCtdTables(e)
	defer platform.SwallowAs[colStudyAbort]()
	study := colVSStudy(e, e.DB, now-30*86400*1_000_000, now, tables, deadline,
		filepath.Join(e.SnapDir, "verbosity-walk-cache"))
	study = append(study, pyx.JsonKV{K: "version", V: int64(1)}, pyx.JsonKV{K: "computed_at_utc", V: ledger.ColCtdISO(now)}, pyx.JsonKV{K: "days", V: int64(30)})
	path := filepath.Join(e.SnapDir, "verbosity-study.json")
	text := strings.ReplaceAll(colVSDumpsIndent1(study), "\n", "\r\n") // write_text: text mode
	_ = platform.WriteStringAtomic(path, text, 0o666)
}

// colTailLoadStudy is load_study(): the computed_at_utc of a usable study.
func colTailLoadStudy(e *store.ColEnv, now int64) (int64, bool) {
	v, ok := ColTailReadJSON(filepath.Join(e.SnapDir, "verbosity-study.json"), "output_reread_study_json")
	if !ok {
		return 0, false
	}
	data, isDict := v.(pyx.JsonObj)
	if !isDict || !ledger.ColCtdJSONEqInt(ColGet(data, "version"), 1) {
		return 0, false
	}
	cv, has := pyx.JsonObjGet(data, "computed_at_utc")
	if !has {
		return 0, false // KeyError
	}
	s, isStr := cv.(string)
	if !isStr {
		return 0, false // TypeError
	}
	d, ok := ledger.ColTailISO(s)
	if !ok || d.Aware {
		return 0, false // ValueError, or naive minus aware TypeError
	}
	if now-d.WallUS > ColTailStudyStaleUS {
		return 0, false
	}
	return d.WallUS, true
}
