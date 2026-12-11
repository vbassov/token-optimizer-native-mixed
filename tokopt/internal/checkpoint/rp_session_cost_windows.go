//go:build windows

package checkpoint

import (
	"unicode"
)

// RpDigitValue is the decimal value of an Nd digit: Unicode encodes every
// decimal digit set as a contiguous run from zero to nine (runs may abut, as
// the mathematical digits do, always in whole sets of ten).
func RpDigitValue(r rune) int {
	if r <= '9' {
		return int(r - '0')
	}
	start := r
	for unicode.IsDigit(start - 1) {
		start--
	}
	return int(r-start) % 10
}
