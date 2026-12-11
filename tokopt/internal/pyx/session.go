package pyx

import (
	"math"
)

// Sum is CPython 3.12+ sum() of floats from start 0 (Neumaier compensation).
func Sum(xs []float64) float64 {
	f, c := 0.0, 0.0
	for _, x := range xs {
		t := float64(f + x)
		if math.Abs(f) >= math.Abs(x) {
			c = float64(c + float64(float64(f-t)+x))
		} else {
			c = float64(c + float64(float64(x-t)+f))
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f = float64(f + c)
	}
	return f
}
