package redact

// redact_probe.go: the custom-pattern safety probe of credential_patterns
// (_PROBE_STRINGS, _probe_pass, _probe_candidates, _cached_probe_verdicts,
// _cache_probe_verdicts) without a Python subprocess.
//
// Python runs every candidate against the probe strings in a child
// interpreter it kills after 2 s, at most 3 passes: the pattern in flight when
// the budget runs out is rejected ("timed out"), the ones after it get the
// next pass, and whatever is left after the last pass "did not complete".
// Here each candidate runs on a private regexp2 copy whose MatchTimeout is the
// time left in the pass, so a catastrophic pattern costs at most the pass
// budget (plus regexp2's ~100 ms timeout clock) and cannot hang a hook: the
// whole probe is bounded by about 3 x 2 s. The shared compiled pattern that
// redaction uses never carries a timeout.
//
// The probe keeps regexp2 v1 while matching runs on v2. v2's optimizer
// removes some catastrophic backtracking outright: \w*\w*\w*\w*\w*\w*Q, which
// CPython and v1 reject as timed out, runs in microseconds on v2 and would be
// accepted, changing which custom patterns redact. v1 has no such rewrite, so
// its verdicts stay those of a plain backtracking engine like CPython's.
//
// The verdicts are a measurement, as in Python: a pattern near the budget may
// pass on one machine and time out on a slower one. They are kept per file
// hash for the rest of the process (planning loads the state several times)
// and written to redact-probe-cache.json, in Python's format, by
// WriteStatus: the first point of a run where it can no longer hand
// off. Planning only reads.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	regexp2v1 "github.com/dlclark/regexp2"
)

const (
	ProbePassBudget   = 2 * time.Second // _CUSTOM_PROBE_TIMEOUT_SECONDS
	RdProbeMaxPasses  = 3               // _CUSTOM_PROBE_MAX_PASSES
	rdProbeCacheMax   = 8               // "retain the newest few file hashes"
	RdProbeTimedOut   = "safety probe timed out; pattern may backtrack catastrophically"
	rdProbeIncomplete = "safety probe did not complete"
)

// rdProbeRunes is _PROBE_STRINGS.
var rdProbeRunes = func() [][]rune {
	ss := []string{
		strings.Repeat("a", 512),
		strings.Repeat("x", 512),
		strings.Repeat("0", 512),
		strings.Repeat("_", 512),
		strings.Repeat("=", 512),
		strings.Repeat("Aa", 256),
		strings.Repeat("ab1_", 128),
		"https://example.com/" + strings.Repeat("a", 512),
		strings.Repeat("x", 256) + "y",
		rdBenignSample,
	}
	out := make([][]rune, len(ss))
	for i, s := range ss {
		out[i] = []rune(s)
	}
	return out
}()

// rdVerdict is one probe verdict: err "" is None (passed).
type rdVerdict struct {
	index int
	err   string
}

// rdProbeMemo keeps the verdicts this process measured, per file hash.
var rdProbeMemo struct {
	mu     sync.Mutex
	byHash map[string][]rdVerdict
}

// rdSafetyVerdicts is the verdict lookup of _run_safety_probe: the cached
// record for this file hash, else a native probe of the candidates. verdicts
// maps candidate index to the JSON value Python would read (nil = passed);
// probed is non-nil when this process measured them (they still have to be
// cached). ok=false: the probe hit an internal error.
func rdSafetyVerdicts(dir, hash string, cands []rdCandidate) (verdicts map[int]any, probed []rdVerdict, ok bool) {
	if v, ok := rdCachedProbeVerdicts(dir, hash); ok {
		return v, nil, true
	}
	m := &rdProbeMemo
	m.mu.Lock()
	defer m.mu.Unlock()
	measured, have := m.byHash[hash]
	if !have {
		var err error
		if measured, err = rdProbeCandidates(cands); err != nil {
			return nil, nil, false
		}
		if m.byHash == nil {
			m.byHash = map[string][]rdVerdict{}
		}
		m.byHash[hash] = measured
	}
	verdicts = make(map[int]any, len(measured))
	for _, v := range measured {
		if v.err == "" {
			verdicts[v.index] = nil
		} else {
			verdicts[v.index] = v.err
		}
	}
	return verdicts, measured, true
}

// rdVerdictText is `err = verdicts.get(index); if err: reject(f"entry {index}: {err}")`:
// the text after "entry N: " and whether the candidate is rejected.
func rdVerdictText(v any, present bool) (string, bool) {
	if !present || !pyx.TruthyAny(v) {
		return "", false
	}
	if s, ok := pyx.StrScalar(v); ok {
		return s, true
	}
	// str() of a list, dict or non-finite float in a hand-edited cache: the
	// rejection is certain, only the text may differ from Python's repr.
	return pyx.Dumps(v, true, false), true
}

// rdCachedProbeVerdicts is _cached_probe_verdicts: ok=false when Python
// finds no complete record for this hash (it then probes).
func rdCachedProbeVerdicts(dir, hash string) (map[int]any, bool) {
	data, err := os.ReadFile(filepath.Join(dir, rdProbeCacheFile))
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	v, err := pyx.Loads(string(data))
	if err != nil {
		return nil, false // a document this port does not follow is probed again
	}
	top, ok := v.(pyx.Dict)
	if !ok {
		return nil, false
	}
	rv, _ := pyx.DictGet(top, hash)
	rec, ok := rv.(pyx.Dict)
	if !ok {
		return nil, false
	}
	if c, _ := pyx.DictGet(rec, "complete"); !pyx.TruthyAny(c) {
		return nil, false
	}
	vv, _ := pyx.DictGet(rec, "verdicts")
	vm, ok := vv.(pyx.Dict)
	if !ok {
		return nil, false
	}
	out := make(map[int]any, len(vm))
	for _, kv := range vm {
		n, ok := rdPyIntKey(kv.K)
		if !ok {
			return nil, false // int(k) raises: the whole record is ignored
		}
		out[n] = kv.V
	}
	return out, true
}

// rdPyIntKey is int(k) for the keys this port follows (ASCII digits, an
// optional sign, single underscores between digits, surrounding whitespace).
// Values past any candidate index are clamped: they can never match one.
func rdPyIntKey(k string) (int, bool) {
	s := pyx.StripSpace(k)
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg, s = s[0] == '-', s[1:]
	}
	n, digits, prevDigit := 0, 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digits++
			if n < 1_000_000_000 {
				n = n*10 + int(c-'0')
			}
			prevDigit = true
		case c == '_' && prevDigit:
			prevDigit = false
		default:
			return 0, false
		}
	}
	if !prevDigit || digits > 4300 { // empty, a trailing "_", or past int()'s digit limit
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// rdProbeCandidates is _probe_candidates: one verdict per candidate, in
// Python's insertion order. err != nil only for an internal error.
func rdProbeCandidates(cands []rdCandidate) ([]rdVerdict, error) {
	out := make([]rdVerdict, 0, len(cands))
	pending := cands
	for pass := 0; pass < RdProbeMaxPasses && len(pending) > 0; pass++ {
		deadline := time.Now().Add(ProbePassBudget)
		var rest []rdCandidate
		for k, c := range pending {
			timedOut, err := rdProbeOne(c.pat.Re.String(), deadline)
			if err != nil {
				return nil, err
			}
			if timedOut {
				// The in-flight pattern of a killed pass; the rest get another pass.
				out = append(out, rdVerdict{c.index, RdProbeTimedOut})
				rest = pending[k+1:]
				break
			}
			out = append(out, rdVerdict{index: c.index})
		}
		pending = rest
	}
	for _, c := range pending {
		out = append(out, rdVerdict{c.index, rdProbeIncomplete})
	}
	return out, nil
}

// rdProbeOne is one pattern of the probe snippet (pat.search(s) for every
// probe string) on a private copy of the translated regex, stopped at the
// pass deadline. timedOut: the pass budget ran out while it was in flight.
func rdProbeOne(src string, deadline time.Time) (timedOut bool, err error) {
	re, err := regexp2v1.Compile(src, regexp2v1.None) // v1 on purpose: see the file comment
	if err != nil {
		return false, err
	}
	for _, rs := range rdProbeRunes {
		left := time.Until(deadline)
		if left <= 0 {
			return true, nil
		}
		re.MatchTimeout = left
		if _, err := re.FindRunesMatchStartingAt(rs, 0); err != nil {
			return true, nil // regexp2's only match error is its timeout
		}
	}
	return !time.Now().Before(deadline), nil
}

// rdCacheProbeVerdicts is _cache_probe_verdicts (best effort): the record for
// this hash replaces or joins the existing ones, the oldest beyond eight are
// dropped, and the file is replaced atomically.
func rdCacheProbeVerdicts(dir, hash string, probed []rdVerdict, now time.Time) {
	if hash == "" {
		return
	}
	path := filepath.Join(dir, rdProbeCacheFile)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	var data pyx.Dict
	fi, err := os.Stat(path)
	switch {
	case err == nil && fi.Mode().IsRegular():
		// Any read or parse problem starts from an empty dict, as in Python.
		if raw, err := os.ReadFile(path); err == nil && utf8.Valid(raw) {
			if v, err := pyx.Loads(string(raw)); err == nil {
				if obj, ok := v.(pyx.Dict); ok {
					data = obj
				}
			}
		}
	case err != nil && !os.IsNotExist(err):
		return // is_file() raises inside Python's try: nothing is written
	}
	verdicts := make(pyx.Dict, 0, len(probed))
	for _, v := range probed {
		var val any
		if v.err != "" {
			val = v.err
		}
		verdicts = append(verdicts, pyx.DictItem{K: strconv.Itoa(v.index), V: val})
	}
	rec := pyx.Dict{{K: "verdicts", V: verdicts}, {K: "complete", V: true}, {K: "probed_at", V: PyISOUTC(now)}}
	replaced := false
	for i := range data {
		if data[i].K == hash {
			data[i].V, replaced = rec, true
			break
		}
	}
	if !replaced {
		data = append(data, pyx.DictItem{K: hash, V: rec})
	}
	for len(data) > rdProbeCacheMax {
		data = data[1:]
	}
	body := pyx.Dumps(data, true, false)
	_ = platform.WriteStringAtomic(path, body, 0o600)
}
