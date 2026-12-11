//go:build windows

package cmdmisc

import (
	"path/filepath"
	"sort"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// RpCohortTripwireState is trends._cohort_tripwire_state().
func RpCohortTripwireState(snapDir string) pyx.JsonObj {
	path := filepath.Join(snapDir, "cohort_tripwire.json")
	var demoted []any
	f := platform.PtQReadJSON(path, false)
	if f.State == platform.JsonFileOK {
		if d, ok := f.V.(pyx.JsonObj); ok && rpValidTripwire(d) {
			seen := map[[2]string]bool{}
			var pairs [][2]string
			for _, p := range RpGet(d, "demoted", []any{}).([]any) {
				l := p.([]any)
				k := [2]string{l[0].(string), l[1].(string)}
				if !seen[k] {
					seen[k] = true
					pairs = append(pairs, k)
				}
			}
			sort.Slice(pairs, func(i, j int) bool {
				if pairs[i][0] != pairs[j][0] {
					return pairs[i][0] < pairs[j][0]
				}
				return pairs[i][1] < pairs[j][1]
			})
			for _, p := range pairs {
				demoted = append(demoted, []any{p[0], p[1]})
			}
		}
	} else if f.State == platform.JsonFileNotRegular {
		pyx.PtQFail("tripwire sidecar that is not a regular file")
	}
	if demoted == nil {
		demoted = []any{}
	}
	return pyx.JsonObj{{K: "cohorts", V: []any{}}, {K: "demoted", V: demoted}}
}

// rpValidTripwire is trends._valid_tripwire_payload(data) for a dict.
func rpValidTripwire(d pyx.JsonObj) bool {
	dem, ok := RpGet(d, "demoted", []any{}).([]any)
	if !ok {
		return false
	}
	for _, p := range dem {
		l, ok := p.([]any)
		if !ok || len(l) != 2 {
			return false
		}
		for _, x := range l {
			if _, ok := x.(string); !ok {
				return false
			}
		}
	}
	if _, ok := RpGet(d, "edit_rates", pyx.JsonObj{}).(pyx.JsonObj); !ok {
		return false
	}
	if _, ok := RpGet(d, "promoted_at", pyx.JsonObj{}).(pyx.JsonObj); !ok {
		return false
	}
	return true
}
