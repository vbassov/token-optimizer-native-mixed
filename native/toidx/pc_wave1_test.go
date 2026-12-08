package main

import "testing"

// str.lower() with the final sigma and U+0130, and UNC anchor paths.
func TestPcLowerAndNormpath(t *testing.T) {
	if got, want := pcLower("ΟΔΟΣ Σ İ"), "οδος σ i̇"; got != want {
		t.Fatalf("lower: %q, want %q", got, want)
	}
	if got, want := pcNormpath(`\\srv\share\a\..\b`), pcNormpath("//srv/share/b"); got != want {
		t.Fatalf("normpath: %q, want %q", got, want)
	}
}
