package main

// col_tail_study.go (P5b): output_reread.refresh_study(conn, deadline) on
// inline / full drains (sessions.py:2674-2680). Native when the stored
// verbosity-study.json is fresh (load_study 532-543, under 20 h old); a due
// study walks recent transcripts and hands off.

import (
	"path/filepath"
	"time"
)

func init() {
	colStepStudy = colTailStudy
}

const (
	colTailStudyMaxAgeUS = 20 * 3600 * 1_000_000     // STUDY_MAX_AGE_HOURS
	colTailStudyStaleUS  = 7 * 86400 * 1_000_000     // STUDY_STALE_DAYS
)

func colTailStudy(e *colEnv) {
	now := time.Now().UnixMicro() // datetime.now(timezone.utc), naive
	if made, ok := colTailLoadStudy(e, now); ok && now-made < colTailStudyMaxAgeUS {
		return
	}
	colFail("output_reread_study_due")
}

// colTailLoadStudy is load_study(): the computed_at_utc of a usable study.
func colTailLoadStudy(e *colEnv, now int64) (int64, bool) {
	v, ok := colTailReadJSON(filepath.Join(e.SnapDir, "verbosity-study.json"), "output_reread_study_json")
	if !ok {
		return 0, false
	}
	data, isDict := v.(pyObj)
	if !isDict || !colCtdJSONEqInt(colGet(data, "version"), 1) {
		return 0, false
	}
	cv, has := pyObjGet(data, "computed_at_utc")
	if !has {
		return 0, false // KeyError
	}
	s, isStr := cv.(string)
	if !isStr {
		return 0, false // TypeError
	}
	d, ok := colTailISO(s)
	if !ok || d.aware {
		return 0, false // ValueError, or naive minus aware TypeError
	}
	if now-d.wallUS > colTailStudyStaleUS {
		return 0, false
	}
	return d.wallUS, true
}
