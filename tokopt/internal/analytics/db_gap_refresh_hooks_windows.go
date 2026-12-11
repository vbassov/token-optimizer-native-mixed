//go:build windows

package analytics

// db_gap_refresh_hooks_windows.go: the last two hooks of poc_commands.on_savings_refresh, which
// _dashboard_savings_data runs after counted_closes and cold_guard (the savings-closes unit,
// dbSvCloseBuild, runs those two and then calls dbGapRfWriters). Each hook runs inside its own
// `try: ... except Exception: pass`: a Python exception (dbGapRfExc here) ends that hook and
// the next one still runs; a hand-off (pyx.PtQFail) goes on up and fails the unit.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	poc_commands.on_savings_refresh (REFRESH_MODULES[2:])      dbGapRfWriters
//	keepwarm_auto.on_savings_refresh                           db_gap_refresh_keepwarm_windows.go
//	next_actions.on_savings_refresh                            db_gap_refresh_next_windows.go
//	datetime.fromisoformat (aware results only)                dbGapRfAware
//
// Neither hook changes the summary dict: keepwarm_auto does not read it, next_actions reads
// period_days, skill_listing_budget, output_waste, stale_reads_reclaimable and model_routing,
// which counted_closes and cold_guard leave as the merged view built them.

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbGapRfExc is a Python exception raised inside one refresh hook.
type dbGapRfExc struct{ name string }

func dbGapRfRaise(name string) { panic(dbGapRfExc{name}) }

// dbGapRfWriters runs keepwarm_auto's and next_actions' on_savings_refresh in that order, with
// the summary as it stands after cold_guard's refresh.
func dbGapRfWriters(c *dbcore.DbCtx, summary pyx.JsonObj) {
	dbGapRfHook(func() { dbGapRfKeepwarm(c) })
	dbGapRfHook(func() { dbGapRfNext(c, summary) })
}

// dbGapRfHook runs fn as `try: hook(facade, summary) except Exception: pass`.
func dbGapRfHook(fn func()) {
	_, _ = platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbGapRfExc, AvExc: // AvExc: a Python exception raised by a reused apply-safe port
			return true
		}
		return false
	})
}

// dbGapRfReplace writes text through a temp sibling and replaces path with it
// (keepwarm_auto.refresh_history: mkstemp(prefix=prefix) + os.replace; the prefix is Python's, the
// temp name is platform.WriteFileAtomic's now); the temporary file is gone afterwards either way. The error
// is the OSError Python raises (parent mkdir, write, close or replace).
func dbGapRfReplace(path, prefix, text string) error {
	_ = prefix
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	return platform.WriteStringAtomic(path, text, 0o600)
}

// dbGapRfMustReplace is dbGapRfReplace where the OSError escapes the hook.
func dbGapRfMustReplace(path, prefix, text string) {
	if dbGapRfReplace(path, prefix, text) != nil {
		dbGapRfRaise("OSError")
	}
}

// ---- datetime.fromisoformat ------------------------------------------------------------------

var (
	dbGapRfAwareRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?([+-]\d{2}:\d{2}|Z)$`)
	dbGapRfNaiveRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}([T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?)?$`)
)

// dbGapRfAware is datetime.fromisoformat(v) where only an aware result is usable: ok=false for
// the TypeError (not a str, or a naive value later subtracted from an aware now) and the
// ValueError, which both callers catch alike. Other spellings CPython 3.11 accepts hand off.
func dbGapRfAware(c *dbcore.DbCtx, v any) (time.Time, bool) {
	s, isStr := v.(string)
	if !isStr {
		return time.Time{}, false
	}
	switch {
	case dbGapRfAwareRe().MatchString(s):
		if _, st := quality.IsoEpoch(c.Env, s, true); st != quality.PtQISOOK {
			if st == quality.PtQISOInvalid {
				return time.Time{}, false
			}
			pyx.PtQFail("db_gap_refresh_iso_unsure")
		}
		t, err := time.Parse("2006-01-02T15:04:05.999999999Z07:00", strings.Replace(s, " ", "T", 1))
		if err != nil {
			pyx.PtQFail("db_gap_refresh_iso_parse")
		}
		return t, true
	case dbGapRfNaiveRe().MatchString(s):
		return time.Time{}, false // naive (TypeError) or a bad field (ValueError): caught alike
	}
	if _, st := quality.IsoEpoch(c.Env, s, true); st == quality.PtQISOInvalid {
		return time.Time{}, false
	}
	pyx.PtQFail("db_gap_refresh_iso_unsure")
	return time.Time{}, false
}

// DbGapRfISO is datetime.isoformat() of an aware UTC datetime.
func DbGapRfISO(t time.Time) string { return dbcore.DbISOFormat(t, time.UTC) + "+00:00" }
