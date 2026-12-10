package main

// pt_quality_tripwire.go: measure.evaluate_cohort_tripwire(), the piggyback
// quality_cache_gate runs after every due quality tick (slice B4a,
// posttool-spec.md section 13), ported from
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
)

const (
	ptQTripwireSidecar = "cohort_tripwire.json"
	ptQTripwireLock    = ".cohort_tripwire.lock.lease"
	ptQTripwireTTL     = 300
)

// ptQTripwireSidecarRead is _read_tripwire_sidecar(return_corrupt=True):
// (data, corrupt). ok=false: the file holds JSON this port cannot judge.
func ptQTripwireSidecarRead(snap string) (data jsonObj, corrupt, ok bool) {
	path := filepath.Join(snap, ptQTripwireSidecar)
	if _, err := os.Stat(path); err != nil {
		return jsonObj{}, false, true
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return nil, true, true
	}
	v, err := jsonLoads(string(raw))
	if err != nil {
		if err == errPyJSONUnsure {
			return nil, false, false
		}
		return nil, true, true
	}
	d, isDict := v.(jsonObj)
	if !isDict {
		return nil, true, true
	}
	if dem, has := jsonObjGet(d, "demoted"); has {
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
		if v, has := jsonObjGet(d, k); has {
			if _, isDict := v.(jsonObj); !isDict {
				return nil, true, true
			}
		}
	}
	return d, false, true
}

// ptQTripwireFresh is the TTL fast path: a non-empty sidecar whose
// _cached_ts is under 5 minutes old (a non-numeric _cached_ts is not fresh).
func ptQTripwireFresh(d jsonObj, now float64) bool {
	if len(d) == 0 {
		return false
	}
	ts := ptQGet(d, "_cached_ts", int64(0))
	var f float64
	switch x := ts.(type) {
	case string:
		v, valid, sure := pyParseFloatStr(x)
		if !sure || !valid {
			return false
		}
		f = v
	case nil, []any, jsonObj:
		return false
	default:
		v, st := pyFloatAny(ts)
		if st != pyFloatOK {
			return false
		}
		f = v
	}
	return now-f < ptQTripwireTTL
}

// planCohortTripwire: whether evaluate_cohort_tripwire would rewrite the
// sidecar (ok=false: hand off).
func ptQPlanCohortTripwire(snap string, now float64) (write, ok bool) {
	d, corrupt, ok := ptQTripwireSidecarRead(snap)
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
	ptQEvaluateTripwire(snap, remaining, false)
}

// ptQEvaluateTripwire is runCohortTripwire; force skips the TTL fast path.
func ptQEvaluateTripwire(snap string, remaining func() float64, force bool) {
	l := newPtLeaseOS(filepath.Join(snap, ptQTripwireLock), 0.075, true)
	l.deadline = ptLeaseDeadline(remaining)
	if !l.acquire() {
		return
	}
	defer l.release()
	d, corrupt, ok := ptQTripwireSidecarRead(snap)
	if !ok || corrupt {
		d = jsonObj{}
	} else if !force && ptQTripwireFresh(d, ptNow()) {
		return
	}
	promoted, isDict := ptQGet(d, "promoted_at", jsonObj{}).(jsonObj)
	if !isDict {
		promoted = jsonObj{}
	}
	ptQWriteTripwire(snap, ptQDemoted(d), promoted)
}

// ptQDemoted is the sidecar's demoted cohorts, once each, sorted.
func ptQDemoted(d jsonObj) [][2]string {
	var demoted [][2]string
	seen := map[[2]string]bool{}
	if l, isList := ptQGet(d, "demoted", []any{}).([]any); isList {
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

// ptQWriteTripwire is _write_tripwire_sidecar(demoted, {}, promoted_at).
func ptQWriteTripwire(snap string, demoted [][2]string, promoted jsonObj) {
	dem := make([]any, len(demoted))
	for i, p := range demoted {
		dem[i] = []any{p[0], p[1]}
	}
	record := jsonObj{{"demoted", dem}, {"edit_rates", jsonObj{}}, {"promoted_at", promoted},
		{"basis", jsonObj{}}, {"_cached_ts", ptNow()}}
	if err := os.MkdirAll(snap, 0o777); err != nil {
		return
	}
	_ = writeStringAtomic(filepath.Join(snap, ptQTripwireSidecar), jsonDumps(record, true, false), 0o600)
}
