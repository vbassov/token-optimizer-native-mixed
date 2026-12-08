package main

import "testing"

// Expected values are CPython's str.lower().
func TestHwDetcLowerFinalSigma(t *testing.T) {
	for in, want := range map[string]string{
		"Σ":       "σ",
		"ΑΣ":      "ας",
		"ΑΣΑ":     "ασα",
		"ΑΣ.B":    "ασ.b",
		"ΑΣ B":    "ας b",
		"A'Σ":     "a'ς",
		"ΟΔΟΣ.PY": "οδοσ.py",
		"İΣ":      "i̇ς",
	} {
		if got := detcLowerOut(in); got != want {
			t.Errorf("detcLowerOut(%q) = %q, want %q", in, got, want)
		}
	}
}
