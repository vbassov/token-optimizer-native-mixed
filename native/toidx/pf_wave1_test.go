package main

import "testing"

// A payload over 64 KiB counts as {}, as in Python.
func TestPfPayloadOverCapIsEmpty(t *testing.T) {
	if got := string(pfPayload(make([]byte, pfStdinCap+1))); got != "{}" {
		t.Fatalf("got %.20q", got)
	}
	if got := string(pfPayload([]byte(`{"a":1}`))); got != `{"a":1}` {
		t.Fatalf("got %q", got)
	}
}
