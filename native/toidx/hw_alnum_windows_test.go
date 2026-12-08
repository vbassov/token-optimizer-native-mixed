package main

import "testing"

// Expected values are CPython's: lower() of each character that is isalnum().
func TestHwAlnumLowerUnicode(t *testing.T) {
	for in, want := range map[string]string{
		"My-Server_2": "myserver2",
		"Café ½ Σ":    "café½σ",
		"İstanbul":    "i̇stanbul",
		"日本 mcp":      "日本mcp",
	} {
		if got := avAlnumLower(in); got != want {
			t.Errorf("avAlnumLower(%q) = %q, want %q", in, got, want)
		}
	}
}
