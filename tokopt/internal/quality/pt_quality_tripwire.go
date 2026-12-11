package quality

// pt_quality_tripwire.go: measure.evaluate_cohort_tripwire(), the piggyback
// quality_cache_gate runs after every due quality tick, ported from
// skills/token-optimizer/scripts/_measure/trends.py: evaluate_cohort_tripwire
// (2149-2206), _read_tripwire_sidecar / _valid_tripwire_payload (2051-2096),
// _write_tripwire_sidecar (2099-2134) and _tripwire_lock (2137-2146).
//
// Edits are no longer evidence of harm, so the recompute only keeps the
// sticky demotions: the sidecar is rewritten with the previous demoted
// cohorts (sorted), empty edit_rates/basis, the previous promoted_at and a
// fresh _cached_ts, at most every 5 minutes, under a lease.

import (
	"os"
	"path/filepath"
	"sort"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQTripwireSidecar = "cohort_tripwire.json"
	ptQTripwireLock    = ".cohort_tripwire.lock.lease"
	ptQTripwireTTL     = 300
)

// PtQTripwireSidecarRead is _read_tripwire_sidecar(return_corrupt=True):
// (data, corrupt). ok=false: the file holds JSON this port cannot judge.
func PtQTripwireSidecarRead(snap string) (data pyx.JsonObj, corrupt, ok bool) {
	path := filepath.Join(snap, ptQTripwireSidecar)
	if _, err := os.Stat(path); err != nil {
		return pyx.JsonObj{}, false, true
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return nil, true, true
	}
	v, err := pyx.JsonLoads(string(raw))
	if err != nil {
		if err == pyx.ErrPyJSONUnsure {
			return nil, false, false
		}
		return nil, true, true
	}
	d, isDict := v.(pyx.JsonObj)
	if !isDict {
		return nil, true, true
	}
	if dem, has := pyx.JsonObjGet(d, "demoted"); has {
		l, isList := dem.([]any)
		if !isList {
			return nil, true, true
		}
		for _, p := range l {
			pair, isPair := p.([]any)
			if !isPair || len(pair) != 2 {
				return nil, true, true
			}
			for _, x := range pair {
				if _, isStr := x.(string); !isStr {
					return nil, true, true
				}
			}
		}
	}
	for _, k := range []string{"edit_rates", "promoted_at"} {
		if v, has := pyx.JsonObjGet(d, k); has {
			if _, isDict := v.(pyx.JsonObj); !isDict {
				return nil, true, true
			}
		}
	}
	return d, false, true
}

// ptQTripwireFresh is the TTL fast path: a non-empty sidecar whose
// _cached_ts is under 5 minutes old (a non-numeric _cached_ts is not fresh).
func ptQTripwireFresh(d pyx.JsonObj, now float64) bool {
	if len(d) == 0 {
		return false
	}
	ts := pyx.PtQGet(d, "_cached_ts", int64(0))
	var f float64
	switch x := ts.(type) {
	case string:
		v, valid, sure := pyx.ParseFloatStr(x)
		if !sure || !valid {
			return false
		}
		f = v
	case nil, []any, pyx.JsonObj:
		return false
	default:
		v, st := pyx.FloatAny(ts)
		if st != pyx.FloatOK {
			return false
		}
		f = v
	}
	return now-f < ptQTripwireTTL
}

// planCohortTripwire: whether evaluate_cohort_tripwire would rewrite the
// sidecar (ok=false: hand off).
func ptQPlanCohortTripwire(snap string, now float64) (write, ok bool) {
	d, corrupt, ok := PtQTripwireSidecarRead(snap)
	if !ok {
		return false, false
	}
	if !corrupt && ptQTripwireFresh(d, now) {
		return false, true
	}
	return true, true
}

// runCohortTripwire is the recompute branch: lease, re-read, rewrite.
func ptQRunCohortTripwire(snap string, remaining func() float64) {
	PtQEvaluateTripwire(snap, remaining, false)
}

// PtQEvaluateTripwire is runCohortTripwire; force skips the TTL fast path.
func PtQEvaluateTripwire(snap string, remaining func() float64, force bool) {
	l := platform.NewPtLeaseOS(filepath.Join(snap, ptQTripwireLock), 0.075, true)
	l.Deadline = platform.PtLeaseDeadline(remaining)
	if !l.Acquire() {
		return
	}
	defer l.Release()
	d, corrupt, ok := PtQTripwireSidecarRead(snap)
	if !ok || corrupt {
		d = pyx.JsonObj{}
	} else if !force && ptQTripwireFresh(d, platform.PtNow()) {
		return
	}
	promoted, isDict := pyx.PtQGet(d, "promoted_at", pyx.JsonObj{}).(pyx.JsonObj)
	if !isDict {
		promoted = pyx.JsonObj{}
	}
	PtQWriteTripwire(snap, PtQDemoted(d), promoted)
}

// PtQDemoted is the sidecar's demoted cohorts, once each, sorted.
func PtQDemoted(d pyx.JsonObj) [][2]string {
	var demoted [][2]string
	seen := map[[2]string]bool{}
	if l, isList := pyx.PtQGet(d, "demoted", []any{}).([]any); isList {
		for _, p := range l {
			if pair, isPair := p.([]any); isPair && len(pair) == 2 {
				a, okA := pair[0].(string)
				b, okB := pair[1].(string)
				if okA && okB && !seen[[2]string{a, b}] {
					seen[[2]string{a, b}] = true
					demoted = append(demoted, [2]string{a, b})
				}
			}
		}
	}
	sort.Slice(demoted, func(i, j int) bool {
		if demoted[i][0] != demoted[j][0] {
			return demoted[i][0] < demoted[j][0]
		}
		return demoted[i][1] < demoted[j][1]
	})
	return demoted
}

// PtQWriteTripwire is _write_tripwire_sidecar(demoted, {}, promoted_at).
func PtQWriteTripwire(snap string, demoted [][2]string, promoted pyx.JsonObj) {
	dem := make([]any, len(demoted))
	for i, p := range demoted {
		dem[i] = []any{p[0], p[1]}
	}
	record := pyx.JsonObj{{K: "demoted", V: dem}, {K: "edit_rates", V: pyx.JsonObj{}}, {K: "promoted_at", V: promoted},
		{K: "basis", V: pyx.JsonObj{}}, {K: "_cached_ts", V: platform.PtNow()}}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	_ = platform.WriteStringAtomic(filepath.Join(snap, ptQTripwireSidecar), pyx.JsonDumps(record, true, false), 0o600)
}
