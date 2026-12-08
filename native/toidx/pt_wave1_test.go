package main

import "testing"

// An odd transcript path names the same throttle marker as Path(...).stem.
func TestPtPathStem(t *testing.T) {
	for in, want := range map[string]string{
		`C:\p\abc.jsonl`: "abc",
		`C:\p\abc/`:      "abc",
		`C:\p\abc\.`:     "abc",
		`C:\p\x.`:        "x.",
		`C:\`:            "",
		`/`:              "",
	} {
		if got := ptPathStem(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
