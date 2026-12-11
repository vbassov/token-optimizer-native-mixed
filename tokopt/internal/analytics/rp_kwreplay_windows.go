//go:build windows

package analytics

import (
	"sort"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// RpKWGapHistory is keepwarm_economics.GapHistory (sessions sorted once).
type RpKWGapHistory struct {
	sessions [][]float64
	index    map[[2]float64][2][]float64
}

func RpKWNewGapHistory(sessions [][]float64) *RpKWGapHistory {
	h := &RpKWGapHistory{index: map[[2]float64][2][]float64{}}
	for _, s := range sessions {
		t := append([]float64(nil), s...)
		sort.Float64s(t)
		h.sessions = append(h.sessions, t)
	}
	return h
}

func (h *RpKWGapHistory) Counts(now, elapsed, horizon float64) (int, int) {
	key := [2]float64{elapsed, horizon}
	idx, ok := h.index[key]
	if !ok {
		var atRisk, returned []float64
		for _, times := range h.sessions {
			for i, start := range times {
				hasEnd := i+1 < len(times)
				var end float64
				if hasEnd {
					end = times[i+1]
					if end <= start+elapsed {
						continue
					}
				}
				cut := start + elapsed + horizon
				atRisk = append(atRisk, cut)
				if hasEnd && end <= cut {
					returned = append(returned, cut)
				}
			}
		}
		sort.Float64s(atRisk)
		sort.Float64s(returned)
		idx = [2][]float64{atRisk, returned}
		h.index[key] = idx
	}
	right := func(a []float64) int { return sort.Search(len(a), func(i int) bool { return a[i] > now }) }
	return right(idx[0]), right(idx[1])
}

// RpKWTurns is parse_session_turns(path) as dicts.
func RpKWTurns(e *store.ColEnv, path string) []pyx.JsonObj {
	raw, ok := keepwarm.ColTurns(e, path)
	if !ok {
		pyx.PtQFail("turns the native compute cannot answer")
	}
	if !pyx.PtQTruthy(raw) {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		pyx.PtQFail("turns that are not a list")
	}
	turns := make([]pyx.JsonObj, len(list))
	for i, t := range list {
		d, ok := t.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("turn that is not a dict")
		}
		turns[i] = d
	}
	return turns
}
