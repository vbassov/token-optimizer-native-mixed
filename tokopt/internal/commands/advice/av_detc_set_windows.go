//go:build windows

package advice

import "math/bits"

// av_detc_set_windows.go: CPython's set of (trace, turn) tuples, as far as its
// iteration order. Python sums turn prices in that order, which decides the
// last printed digit of cost_usd. The order is fixed for int tuples (no hash
// randomisation). Only add and union are needed, so there are no dummies.

type detcSet struct {
	slot []detcTurnRef // len is 0 or a power of two
	full []bool
	used int
}

// hash is tuplehash of two small non-negative ints (xxHash, CPython 3.8+).
func (r detcTurnRef) hash() uint64 {
	const p1, p2, p5 uint64 = 11400714785074694791, 14029467366897019727, 2870177450012600261
	acc := p5
	for _, lane := range [2]uint64{uint64(r.si), uint64(r.ti)} {
		acc = bits.RotateLeft64(acc+lane*p2, 31) * p1
	}
	acc += 2 ^ (p5 ^ 3527539)
	if acc == ^uint64(0) {
		return 1546275796
	}
	return acc
}

// find is set_lookkey: the slot holding r, or the free one it goes into.
func (s *detcSet) find(r detcTurnRef) uint64 {
	mask := uint64(len(s.slot) - 1)
	h := r.hash()
	i, perturb := h&mask, h
	for {
		probes := uint64(0)
		if i+9 <= mask {
			probes = 9
		}
		for j := i; j <= i+probes; j++ {
			if !s.full[j] || s.slot[j] == r {
				return j
			}
		}
		perturb >>= 5
		i = (i*5 + 1 + perturb) & mask
	}
}

func (s *detcSet) put(r detcTurnRef) bool {
	i := s.find(r)
	if s.full[i] {
		return false
	}
	s.slot[i], s.full[i] = r, true
	s.used++
	return true
}

func (s *detcSet) resize(minused int) {
	size := 8
	for size <= minused {
		size <<= 1
	}
	old := s.refs()
	s.slot, s.full, s.used = make([]detcTurnRef, size), make([]bool, size), 0
	for _, r := range old {
		s.put(r)
	}
}

// add is set.add.
func (s *detcSet) add(r detcTurnRef) {
	if s.slot == nil {
		s.resize(0)
	}
	if s.put(r) && s.used*5 >= (len(s.slot)-1)*3 {
		if s.used > 50000 {
			s.resize(s.used * 2)
		} else {
			s.resize(s.used * 4)
		}
	}
}

// union is `s |= other` (set_merge).
func (s *detcSet) union(other *detcSet) {
	if other.used == 0 {
		return
	}
	if s.slot == nil {
		s.resize(0)
	}
	if (s.used+other.used)*5 >= (len(s.slot)-1)*3 {
		s.resize((s.used + other.used) * 2)
	}
	if s.used == 0 && len(s.slot) == len(other.slot) {
		copy(s.slot, other.slot)
		copy(s.full, other.full)
		s.used = other.used
		return
	}
	for _, r := range other.refs() {
		s.put(r) // the resize above already made room
	}
}

// refs lists the members in iteration order.
func (s *detcSet) refs() []detcTurnRef {
	out := make([]detcTurnRef, 0, s.used)
	for i, full := range s.full {
		if full {
			out = append(out, s.slot[i])
		}
	}
	return out
}
