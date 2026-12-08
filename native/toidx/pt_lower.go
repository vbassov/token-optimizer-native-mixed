package main

import "strings"

// ptLowerRisky reports the text the tool hooks may case-map unlike CPython:
// U+0130 (str.lower() makes two characters of it) and U+03A3 (final sigma).
// pyCaseRisky is wider than these callers need: their re.I patterns hold ASCII
// letters, which pyre translates exactly for any subject, or Cyrillic ones whose
// only extra variants pyUnicodeRisky already reports. So a µ, å or π in a
// command or its output changes nothing.
func ptLowerRisky(s string) bool {
	return strings.ContainsRune(s, 0x130) || strings.ContainsRune(s, 0x3A3)
}
