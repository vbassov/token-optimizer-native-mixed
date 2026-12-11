package dbcore

import (
	"strings"
)

// ColReasonSlug turns a fallback reason into a hand-off reason suffix.
func ColReasonSlug(s string) string {
	b := []byte(strings.ToLower(s))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			b[i] = '_'
		}
	}
	if len(b) > 60 {
		b = b[:60]
	}
	return string(b)
}
