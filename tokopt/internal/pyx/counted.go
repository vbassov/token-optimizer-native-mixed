package pyx

import (
	"bytes"
)

// hasLoneSurrogateEscape: a \uD800-\uDFFF escape that is not half of a
// high+low pair. Go and Python decode a pair to the same character, but a
// lone surrogate differently.
func hasLoneSurrogateEscape(b []byte) bool {
	i := bytes.Index(b, []byte(`\u`))
	if i < 0 {
		return false
	}
	for ; i+5 < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		if b[i+1] == '\\' {
			i++
			continue
		}
		switch surrogateHalf(b[i:]) {
		case 'L':
			return true
		case 'H':
			if surrogateHalf(b[i+6:]) != 'L' {
				return true
			}
			i += 11
		}
	}
	return false
}

// surrogateHalf says whether b starts with a high ('H', \uD800-\uDBFF) or a
// low ('L', \uDC00-\uDFFF) surrogate escape; 0 otherwise.
func surrogateHalf(b []byte) byte {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' || (b[2] != 'd' && b[2] != 'D') {
		return 0
	}
	switch b[3] {
	case '8', '9', 'a', 'b', 'A', 'B':
		return 'H'
	case 'c', 'd', 'e', 'f', 'C', 'D', 'E', 'F':
		return 'L'
	}
	return 0
}
